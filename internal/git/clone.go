// Package git is ForgeOps' Git integration: checking GitHub webhook signatures,
// cloning one exact commit into a workspace, and detecting how to build it.
//
// Clones use go-git, never the git binary, so no repository value is ever parsed as a
// command-line option, and no repository hook or config ever runs.
package git

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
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
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/go-git/go-git/v5/storage/memory"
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

	repo, err := c.fetch(ctx, repoURL, branch, sha, gitDir)
	if err != nil {
		return "", err
	}
	if err := c.checkout(ctx, repo, branch, sha, srcDir); err != nil {
		return "", err
	}
	return srcDir, nil
}

// fetch downloads the branch's tip into a bare repository in gitDir. It is separate
// from Clone so tests can point it at a local repository, which Clone's URL check and
// the guarded transports would refuse.
func (c *Cloner) fetch(ctx context.Context, repoURL, branch, sha, gitDir string) (*gogit.Repository, error) {
	// Ask for the branch tip first: one small request instead of a whole download for
	// a commit the checkout would refuse anyway. A queue of stale or invented commits
	// (a tenant holds its own webhook secret) then costs one round trip each. The
	// checkout repeats the check, because the branch can move between the two.
	if err := c.checkTip(ctx, repoURL, branch, sha); err != nil {
		return nil, err
	}
	// A nil worktree makes this a bare clone: go-git checks nothing out. The files are
	// written by materialize instead, where every path is checked first.
	repo, err := gogit.CloneContext(ctx, c.newStore(gitDir), nil, &gogit.CloneOptions{
		URL:               repoURL,
		ReferenceName:     plumbing.NewBranchReferenceName(branch),
		SingleBranch:      true,
		Depth:             1,
		Tags:              gogit.NoTags,
		RecurseSubmodules: gogit.NoRecurseSubmodules,
	})
	if err != nil {
		return nil, classify(ctx, err)
	}
	return repo, nil
}

// checkTip lists the remote's branches (Git's ref advertisement) and checks that
// branch points at sha. A branch that is gone counts as moved.
func (c *Cloner) checkTip(ctx context.Context, repoURL, branch, sha string) error {
	remote := gogit.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: gogit.DefaultRemoteName, URLs: []string{repoURL}})
	refs, err := remote.ListContext(ctx, &gogit.ListOptions{})
	if err != nil {
		return classify(ctx, err)
	}
	want := plumbing.NewBranchReferenceName(branch)
	for _, r := range refs {
		if r.Name() == want {
			if r.Hash().String() != sha {
				return ErrBranchMoved
			}
			return nil
		}
	}
	return ErrBranchMoved
}

// newStore is the object store a fetch writes into: go-git's filesystem storage, with
// the incoming pack checked against the limits before go-git indexes it.
func (c *Cloner) newStore(gitDir string) storage.Storer {
	return &limitedStore{
		Storage: filesystem.NewStorage(osfs.New(gitDir), cache.NewObjectLRUDefault()),
		limits:  c.limits,
		dir:     gitDir,
	}
}

// limitedStore exists because of how go-git indexes a fetched pack: it reads every
// object, inflated, into memory, one after another. A blob of zeros compresses about
// 1000:1, so the download budget doesn't bound that memory. Measured before this type
// existed: a 1.1 MB pack holding a 1 GiB blob took the executor to 1038 MiB. A delta is
// worse, at about 64 KiB of output per byte of delta.
//
// Every pack header and delta header states the inflated size in advance, and go-git
// refuses an object that inflates past it (ErrInflatedSizeMismatch, and the target-size
// check in its delta patching). So the declared sizes are a ceiling the parser can't
// exceed. limitedStore reads them first, with constant memory, and only a pack that
// fits reaches the parser.
type limitedStore struct {
	*filesystem.Storage
	limits Limits
	dir    string
}

// PackfileWriter is how go-git hands a fetched pack to storage. It gets a spool file
// in place of the real writer: the real one starts indexing (and allocating) as the
// bytes arrive, and its index runs to the end once it is closed.
func (s *limitedStore) PackfileWriter() (io.WriteCloser, error) {
	f, err := os.CreateTemp(s.dir, "incoming-*.pack")
	if err != nil {
		return nil, err
	}
	return &spooledPack{File: f, store: s}, nil
}

type spooledPack struct {
	*os.File
	store *limitedStore
}

// Close checks the spooled pack and only then copies it into go-git's own writer. A
// refused pack never reaches that writer, so nothing of it is parsed or kept.
func (p *spooledPack) Close() (err error) {
	defer func() {
		_ = p.File.Close()
		if rerr := os.Remove(p.Name()); err == nil && rerr != nil {
			err = rerr
		}
	}()
	size, err := p.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if size > 0 {
		if _, err := p.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := checkPack(bufio.NewReader(p.File), p.store.limits); err != nil {
			return err
		}
	}
	if _, err := p.Seek(0, io.SeekStart); err != nil {
		return err
	}
	w, err := p.store.Storage.PackfileWriter()
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, p.File); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

// checkPack reads every object's declared inflated size, refusing before inflating
// an object whose header is already over a limit. For a delta, the size that matters
// is the result's, which is the second number at the start of the delta itself.
//
// The limits come from the checkout's own: no single object may be larger than a file
// may be, and all of them together may be only a little more than the checkout may
// write (trees and the commit are the extra, MaxTotalBytes/8). A depth-1 fetch holds
// one commit's files, so an honest pack fits. Each object also costs go-git parser
// memory however small it is, so the count is capped at two per allowed file (a tree
// per directory, at most one directory per file, and the commit).
func checkPack(r io.Reader, l Limits) error {
	s := packfile.NewScanner(r)
	_, count, err := s.Header()
	if err != nil {
		return fmt.Errorf("reading the pack header: %w", err)
	}
	if int64(count) > 2*int64(l.MaxFiles)+1 {
		return ErrTooLarge
	}
	maxTotal := l.MaxTotalBytes + l.MaxTotalBytes/8
	// A delta that only inserts carries its whole result plus one opcode byte per 127
	// bytes, so a delta may be a little longer than the file it builds.
	maxDelta := l.MaxFileBytes + l.MaxFileBytes/64 + 64
	var total int64
	for range count {
		oh, err := s.NextObjectHeader()
		if err != nil {
			return fmt.Errorf("reading the pack: %w", err)
		}
		size := oh.Length
		if oh.Type.IsDelta() {
			if oh.Length > maxDelta {
				return ErrTooLarge
			}
			var head deltaHead
			if _, _, err := s.NextObject(&head); err != nil {
				return fmt.Errorf("reading the pack: %w", err)
			}
			if size, err = head.targetSize(); err != nil {
				return err
			}
		}
		total += size
		if size > l.MaxFileBytes || total > maxTotal {
			return ErrTooLarge
		}
		if !oh.Type.IsDelta() {
			// Inflated only to find where the next object starts, and discarded.
			if _, _, err := s.NextObject(io.Discard); err != nil {
				return fmt.Errorf("reading the pack: %w", err)
			}
		}
	}
	return nil
}

// deltaHead keeps the first bytes of an inflated delta and discards the rest. The
// delta starts with two varints: the base's size, then the result's.
type deltaHead struct{ buf []byte }

const deltaHeadBytes = 20 // two varints of at most 10 bytes each

func (d *deltaHead) Write(p []byte) (int, error) {
	if room := deltaHeadBytes - len(d.buf); room > 0 {
		d.buf = append(d.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (d *deltaHead) targetSize() (int64, error) {
	r := bytes.NewReader(d.buf)
	if _, err := binary.ReadUvarint(r); err != nil {
		return 0, fmt.Errorf("reading the pack: bad delta header: %w", err)
	}
	target, err := binary.ReadUvarint(r)
	if err != nil || target > math.MaxInt64 {
		return 0, fmt.Errorf("reading the pack: bad delta header")
	}
	return int64(target), nil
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
	var links []string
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
			// 0755, like the 0644/0755 files below, mirrors the modes Git records. They
			// travel into the image, and runtime users aren't the owner: the static
			// template copies the site as root and nginx serves it as uid 101, so 0750
			// directories would hide every subdirectory. On the executor host nothing
			// else can reach them: the workspace and each build's directory are 0700.
			// #nosec G301 -- reasoned above (SECURITY_TESTING.md 3, 2026-12-23)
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
			links = append(links, f.Name)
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
	if err != nil {
		return err
	}
	return checkLinksStayInside(root, links)
}

// checkLinksStayInside resolves every symlink for real, once the whole tree is on disk.
// checkSymlink judges one link by its text, and that can't see a chain: with d/s ->
// "..", the target "d/s/.." reads as "d" but is the directory above the tree. os.Root
// follows each link step by step and reports any step that leaves the tree, so this
// catches every chain, in whatever order the tree listed its links. A link to a path
// that doesn't exist inside the tree is allowed; it leads nowhere.
func checkLinksStayInside(root *os.Root, links []string) error {
	for _, name := range links {
		if _, err := root.Stat(name); err != nil {
			if err := unsafeOr(err); errors.Is(err, ErrUnsafeRepo) {
				return err
			}
		}
	}
	return nil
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
