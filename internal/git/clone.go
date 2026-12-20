// Package git is ForgeOps' Git integration: checking GitHub webhook signatures,
// cloning one exact commit into a workspace, and detecting how to build it.
//
// Clones use go-git, never the git binary, so no repository value is ever parsed as a
// command-line option, and no repository hook or config ever runs.
package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

var (
	// ErrBranchMoved: the branch no longer points at the pushed commit, because a newer
	// push (or a force push) came after it. The newer push has its own build.
	ErrBranchMoved = errors.New("the branch has moved past this commit; a newer push will build instead")
	// ErrUnreachable: the repository doesn't exist or needs credentials. GitHub
	// answers the same way for both, so they can't be told apart.
	ErrUnreachable = errors.New("the repository was not found, or it is private (private repositories are not supported yet)")
	// ErrUnsafeRepo: a path or symlink in the commit would land outside the workspace,
	// or uses a name the workspace refuses.
	ErrUnsafeRepo = errors.New("the repository contains a path or symlink that leaves the workspace")
	// ErrBadInput: the repo URL, branch or commit isn't in the form a clone needs.
	ErrBadInput = errors.New("invalid clone input")
)

// Limits bound what one clone may cost. They apply to every repository equally until
// Phase 9 makes them per plan.
type Limits struct {
	MaxDownloadBytes int64         // all HTTP response bytes for the clone
	MaxFiles         int           // files written to the workspace
	MaxTotalBytes    int64         // bytes written to the workspace
	MaxFileBytes     int64         // one file
	Timeout          time.Duration // the whole clone
}

// DefaultLimits are sized for web apps. MaxFileBytes matches GitHub's own 100 MB cap
// on a file in a repository.
var DefaultLimits = Limits{
	MaxDownloadBytes: 512 << 20,
	MaxFiles:         50_000,
	MaxTotalBytes:    1 << 30,
	MaxFileBytes:     100 << 20,
	Timeout:          5 * time.Minute,
}

// Cloner fetches commits. Make one with NewCloner.
type Cloner struct {
	limits Limits
}

var installTransports sync.Once

// NewCloner returns a Cloner. On first use it rewrites go-git's transport table, which
// is process-wide: https and http both get the guarded client from netguard.go, and
// file, ssh and git are removed. checkURL already allows only https, so this is the
// second layer: if a URL ever got past it, or go-git moved an endpoint to another
// scheme, there would be no unguarded way out of the process. The executor is the
// only process that clones.
func NewCloner(limits Limits) *Cloner {
	installTransports.Do(func() {
		guarded := githttp.NewClient(newHTTPClient())
		client.InstallProtocol("https", guarded)
		client.InstallProtocol("http", guarded)
		for _, scheme := range []string{"file", "ssh", "git"} {
			client.InstallProtocol(scheme, nil)
		}
	})
	return &Cloner{limits: limits}
}

var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Clone fetches branch from repoURL and writes the files of commit sha into
// workspace/src, which it returns. The object store goes in workspace/git.
// workspace must not exist yet or be empty; the caller deletes it afterwards.
//
// The commit must still be the branch's tip. Depth 1 fetches only the tip, and Git
// servers only promise to send commits a ref points at.
func (c *Cloner) Clone(ctx context.Context, repoURL, branch, sha, workspace string) (string, error) {
	if err := c.checkURL(repoURL); err != nil {
		return "", err
	}
	ref := plumbing.NewBranchReferenceName(branch)
	if err := ref.Validate(); err != nil || strings.HasPrefix(branch, "-") {
		return "", fmt.Errorf("%w: branch", ErrBadInput)
	}
	if !shaPattern.MatchString(sha) {
		return "", fmt.Errorf("%w: commit", ErrBadInput)
	}

	ctx, cancel := context.WithTimeout(ctx, c.limits.Timeout)
	defer cancel()
	ctx = withBudget(ctx, c.limits.MaxDownloadBytes)

	gitDir := filepath.Join(workspace, "git")
	srcDir := filepath.Join(workspace, "src")
	for _, d := range []string{gitDir, srcDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", fmt.Errorf("creating workspace: %w", err)
		}
	}

	store := filesystem.NewStorage(osfs.New(gitDir), cache.NewObjectLRUDefault())
	// A nil worktree makes this a bare clone: go-git checks nothing out. The files are
	// written by materialize below instead, where every path is checked first.
	repo, err := gogit.CloneContext(ctx, store, nil, &gogit.CloneOptions{
		URL:               repoURL,
		ReferenceName:     ref,
		SingleBranch:      true,
		Depth:             1,
		Tags:              gogit.NoTags,
		RecurseSubmodules: gogit.NoRecurseSubmodules,
	})
	if err != nil {
		return "", classify(ctx, err)
	}
	if err := c.checkout(ctx, repo, branch, sha, srcDir); err != nil {
		return "", err
	}
	return srcDir, nil
}

// checkout writes the fetched branch's tip into srcDir, after checking it is the
// commit that was pushed. It is separate from the fetch so tests can hand it a
// repository built in place, including trees no honest Git client would make.
func (c *Cloner) checkout(ctx context.Context, repo *gogit.Repository, branch, sha, srcDir string) error {
	tip, err := repo.Reference(plumbing.NewRemoteReferenceName(gogit.DefaultRemoteName, branch), true)
	if err != nil {
		return fmt.Errorf("reading the fetched branch: %w", err)
	}
	if tip.Hash().String() != sha {
		return ErrBranchMoved
	}
	commit, err := repo.CommitObject(tip.Hash())
	if err != nil {
		return fmt.Errorf("reading commit: %w", err)
	}
	tree, err := commit.Tree()
	if err != nil {
		return fmt.Errorf("reading tree: %w", err)
	}
	return c.materialize(ctx, tree, srcDir)
}

// checkURL repeats the project API's rules that matter here (https, no credentials).
// The API already checked them, but the row could have been written another way, and
// this is the point where the value is used.
func (c *Cloner) checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("%w: repository URL must be https with no credentials", ErrBadInput)
	}
	return nil
}

// classify turns go-git's errors into ones a tenant can act on.
func classify(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, ErrForbiddenAddress), errors.Is(err, ErrTooLarge):
		return err
	case errors.Is(err, transport.ErrRepositoryNotFound),
		errors.Is(err, transport.ErrAuthenticationRequired),
		errors.Is(err, transport.ErrAuthorizationFailed):
		return ErrUnreachable
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Errorf("the clone took longer than its time limit: %w", context.DeadlineExceeded)
	}
	// go-git doesn't always wrap the transport's error with %w, so the two sentinels
	// from netguard.go are also matched by text.
	for _, sentinel := range []error{ErrForbiddenAddress, ErrTooLarge} {
		if strings.Contains(err.Error(), sentinel.Error()) {
			return sentinel
		}
	}
	return fmt.Errorf("cloning: %w", err)
}

// materialize writes the tree's files under dir. Every write goes through os.Root,
// which refuses any path that resolves outside dir, including through a symlink
// written earlier in the same tree. checkPath and checkSymlink come first so a hostile
// tree gets a clear error instead of a partial write.
func (c *Cloner) materialize(ctx context.Context, tree *object.Tree, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	files, total := 0, int64(0)
	err = tree.Files().ForEach(func(f *object.File) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		files++
		total += f.Size
		if files > c.limits.MaxFiles || total > c.limits.MaxTotalBytes || f.Size > c.limits.MaxFileBytes {
			return ErrTooLarge
		}
		if err := checkPath(f.Name); err != nil {
			return err
		}
		if parent := path.Dir(f.Name); parent != "." {
			if err := root.MkdirAll(parent, 0o755); err != nil {
				return unsafeOr(err)
			}
		}
		switch f.Mode {
		case filemode.Regular, filemode.Deprecated:
			return writeFile(root, f, 0o644)
		case filemode.Executable:
			return writeFile(root, f, 0o755)
		case filemode.Symlink:
			return writeSymlink(root, f)
		}
		// Submodules never reach here (Files skips them). Anything else is a mode Git
		// itself doesn't write.
		return fmt.Errorf("%w: unsupported file mode %o", ErrUnsafeRepo, uint32(f.Mode))
	})
	// go-git (since v5.11, after CVE-2023-49568/49569) refuses ".." and ".git" names
	// itself while walking the tree, before checkPath sees them. Its error type is in
	// an internal package, so it is matched by its message.
	if err != nil && !errors.Is(err, ErrUnsafeRepo) && strings.HasPrefix(err.Error(), "invalid path") {
		return fmt.Errorf("%w: %v", ErrUnsafeRepo, err)
	}
	return err
}

func writeFile(root *os.Root, f *object.File, perm os.FileMode) error {
	r, err := f.Reader()
	if err != nil {
		return err
	}
	defer r.Close()
	// O_EXCL: a tree that names one path twice fails instead of overwriting.
	out, err := root.OpenFile(f.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return unsafeOr(err)
	}
	// f.Size comes from the object header. Copying at most that many bytes means a
	// blob can't write more than the size the limits were checked against.
	_, err = io.Copy(out, io.LimitReader(r, f.Size))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

const maxSymlinkTarget = 4096

func writeSymlink(root *os.Root, f *object.File) error {
	if f.Size > maxSymlinkTarget {
		return fmt.Errorf("%w: %s", ErrUnsafeRepo, f.Name)
	}
	target, err := f.Contents()
	if err != nil {
		return err
	}
	if err := checkSymlink(f.Name, target); err != nil {
		return err
	}
	return unsafeOr(root.Symlink(target, f.Name))
}

// checkPath refuses names that aren't plain relative paths. ".git" in any case and
// with Windows' ignored trailing dots and spaces is refused because tools that find a
// .git directory inside the build would treat the tenant's files as Git metadata.
func checkPath(name string) error {
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") {
		return fmt.Errorf("%w: %q", ErrUnsafeRepo, name)
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(strings.TrimRight(part, ". "), ".git") {
			return fmt.Errorf("%w: %q", ErrUnsafeRepo, name)
		}
	}
	return nil
}

// checkSymlink allows only relative targets that stay inside the tree. os.Root would
// stop a write through an escaping link anyway, but the link itself would still be
// there for the build to follow in Phase 4.
func checkSymlink(link, target string) error {
	if target == "" || strings.ContainsAny(target, "\\:\x00") || strings.HasPrefix(target, "/") {
		return fmt.Errorf("%w: %s", ErrUnsafeRepo, link)
	}
	resolved := path.Join(path.Dir(link), target)
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return fmt.Errorf("%w: %s", ErrUnsafeRepo, link)
	}
	return nil
}

// unsafeOr reports os.Root's "path escapes from parent" as ErrUnsafeRepo, so a hostile
// tree reads as that and not as a disk error.
func unsafeOr(err error) error {
	if err != nil && strings.Contains(err.Error(), "path escapes from parent") {
		return fmt.Errorf("%w: %v", ErrUnsafeRepo, err)
	}
	return err
}
