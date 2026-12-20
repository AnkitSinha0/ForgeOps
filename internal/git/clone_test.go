package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/go-git/go-git/v5/storage/memory"
)

// These tests build repositories object by object, as a fetch would leave them, so
// they can include trees no honest Git client produces. The fetch itself is go-git's;
// TestCloneFromGitHub covers it against the real network.

type entry struct {
	mode    filemode.FileMode
	content string
}

func file(s string) entry { return entry{filemode.Regular, s} }
func link(s string) entry { return entry{filemode.Symlink, s} }

// testRepo holds commits on refs/remotes/origin/main, where a clone of "main" puts them.
type testRepo struct {
	t     *testing.T
	store *memory.Storage
	repo  *gogit.Repository
}

func newTestRepo(t *testing.T) *testRepo {
	t.Helper()
	st := memory.NewStorage()
	repo, err := gogit.Init(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &testRepo{t: t, store: st, repo: repo}
}

// commit stores files as one commit, points origin/main at it, and returns its SHA.
// Paths use "/"; a path segment becomes a subtree. Entries named twice are kept twice.
func (r *testRepo) commit(files []namedEntry) string {
	r.t.Helper()
	tree := r.tree(files)
	c := &object.Commit{
		Author:    object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1, 0)},
		Committer: object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1, 0)},
		Message:   "test", TreeHash: tree,
	}
	obj := r.store.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		r.t.Fatal(err)
	}
	h, err := r.store.SetEncodedObject(obj)
	if err != nil {
		r.t.Fatal(err)
	}
	ref := plumbing.NewHashReference(plumbing.NewRemoteReferenceName("origin", "main"), h)
	if err := r.store.SetReference(ref); err != nil {
		r.t.Fatal(err)
	}
	return h.String()
}

type namedEntry struct {
	path string
	entry
}

func (r *testRepo) tree(files []namedEntry) plumbing.Hash {
	r.t.Helper()
	var entries []object.TreeEntry
	children := map[string][]namedEntry{}
	var order []string
	for _, f := range files {
		head, rest, nested := strings.Cut(f.path, "/")
		if !nested {
			entries = append(entries, object.TreeEntry{Name: head, Mode: f.mode, Hash: r.blob(f.content)})
			continue
		}
		if _, seen := children[head]; !seen {
			order = append(order, head)
		}
		children[head] = append(children[head], namedEntry{rest, f.entry})
	}
	for _, name := range order {
		entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: r.tree(children[name])})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	obj := r.store.NewEncodedObject()
	if err := (&object.Tree{Entries: entries}).Encode(obj); err != nil {
		r.t.Fatal(err)
	}
	h, err := r.store.SetEncodedObject(obj)
	if err != nil {
		r.t.Fatal(err)
	}
	return h
}

func (r *testRepo) blob(content string) plumbing.Hash {
	r.t.Helper()
	obj := r.store.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, err := obj.Writer()
	if err != nil {
		r.t.Fatal(err)
	}
	_, _ = w.Write([]byte(content))
	_ = w.Close()
	h, err := r.store.SetEncodedObject(obj)
	if err != nil {
		r.t.Fatal(err)
	}
	return h
}

// checkoutInto runs the checkout step into a fresh workspace/src and returns both.
func checkoutInto(t *testing.T, c *Cloner, r *testRepo, sha string) (workspace, src string, err error) {
	t.Helper()
	workspace = t.TempDir()
	src = filepath.Join(workspace, "src")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	return workspace, src, c.checkout(context.Background(), r.repo, "main", sha, src)
}

func symlinksWork(t *testing.T) bool {
	t.Helper()
	dir := t.TempDir()
	return os.Symlink("target", filepath.Join(dir, "probe")) == nil
}

func TestCheckoutWritesTheExactCommit(t *testing.T) {
	t.Parallel()
	r := newTestRepo(t)
	sha := r.commit([]namedEntry{
		{"README.md", file("hello\n")},
		{"src/app.js", file("console.log(1)\n")},
		{"bin/run.sh", entry{filemode.Executable, "#!/bin/sh\necho hi\n"}},
	})
	_, src, err := checkoutInto(t, &Cloner{limits: DefaultLimits}, r, sha)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"README.md": "hello\n", "src/app.js": "console.log(1)\n", "bin/run.sh": "#!/bin/sh\necho hi\n"} {
		got, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(name)))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(src, "bin", "run.sh"))
		if err != nil || fi.Mode().Perm()&0o100 == 0 {
			t.Errorf("bin/run.sh mode = %v, %v; want executable", fi.Mode(), err)
		}
	}
	if _, err := os.Stat(filepath.Join(src, ".git")); !os.IsNotExist(err) {
		t.Errorf("src/.git exists (err %v): the checkout must hold only the commit's files", err)
	}
}

func TestCheckoutRefusesAMovedBranch(t *testing.T) {
	t.Parallel()
	r := newTestRepo(t)
	old := r.commit([]namedEntry{{"a", file("1")}})
	r.commit([]namedEntry{{"a", file("2")}}) // a newer push moved main
	if _, _, err := checkoutInto(t, &Cloner{limits: DefaultLimits}, r, old); !errors.Is(err, ErrBranchMoved) {
		t.Fatalf("err = %v, want ErrBranchMoved", err)
	}
}

func TestCheckoutRefusesHostileTrees(t *testing.T) {
	t.Parallel()
	cases := map[string][]namedEntry{
		"dot-dot path":             {{"../escaped", file("x")}},
		"dot-dot deeper":           {{"a/../../escaped", file("x")}},
		".git directory":           {{".git/hooks/post-checkout", file("#!/bin/sh\n")}},
		".GIT in another case":     {{".GIT/config", file("x")}},
		".git with a trailing dot": {{".git./config", file("x")}},
		"backslash":                {{`a\..\..\escaped`, file("x")}},
		"symlink with ..":          {{"link", link("../../etc")}},
		"symlink absolute":         {{"link", link("/etc/passwd")}},
		"symlink windows drive":    {{"link", link(`C:\Windows`)}},
		"symlink nested ..":        {{"a/b/link", link("../../../outside")}},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRepo(t)
			sha := r.commit(files)
			workspace, _, err := checkoutInto(t, &Cloner{limits: DefaultLimits}, r, sha)
			if !errors.Is(err, ErrUnsafeRepo) {
				t.Fatalf("err = %v, want ErrUnsafeRepo", err)
			}
			// Nothing may appear next to src.
			entries, _ := os.ReadDir(workspace)
			if len(entries) != 1 || entries[0].Name() != "src" {
				t.Fatalf("workspace holds %v, want only src", entries)
			}
		})
	}
}

// go-git refuses most bad names itself while walking a tree (see materialize). These
// call ForgeOps' own checks directly, so they still hold if that ever changes.
func TestCheckPathAndCheckSymlink(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"", "/abs", "a/../b", "..", "a//b", "./a", `a\b`, "a\x00b", ".git/x", "x/.GIT", ".git ./x", "a/.Git."} {
		if err := checkPath(p); !errors.Is(err, ErrUnsafeRepo) {
			t.Errorf("checkPath(%q) = %v, want ErrUnsafeRepo", p, err)
		}
	}
	for _, p := range []string{"a", "a/b.txt", ".github/workflows/ci.yml", ".gitignore", "a/..b", "git"} {
		if err := checkPath(p); err != nil {
			t.Errorf("checkPath(%q) = %v, want nil", p, err)
		}
	}
	type pair struct{ link, target string }
	for _, p := range []pair{{"l", ""}, {"l", "/etc"}, {"l", ".."}, {"a/l", "../.."}, {"l", `..\x`}, {"l", "C:/x"}, {"a/b/l", "../../../x"}} {
		if err := checkSymlink(p.link, p.target); !errors.Is(err, ErrUnsafeRepo) {
			t.Errorf("checkSymlink(%q -> %q) = %v, want ErrUnsafeRepo", p.link, p.target, err)
		}
	}
	for _, p := range []pair{{"l", "src"}, {"a/l", "../b"}, {"a/b/l", "../../c"}, {"l", "."}} {
		if err := checkSymlink(p.link, p.target); err != nil {
			t.Errorf("checkSymlink(%q -> %q) = %v, want nil", p.link, p.target, err)
		}
	}
}

// A symlink that stays inside the tree is fine, and a later file written "through" a
// symlinked directory must stay inside too.
func TestCheckoutKeepsInTreeSymlinksInside(t *testing.T) {
	t.Parallel()
	if !symlinksWork(t) {
		t.Skip("this machine can't create symlinks (Windows without Developer Mode)")
	}
	r := newTestRepo(t)
	sha := r.commit([]namedEntry{
		{"lib", link("src")},
		{"src/index.js", file("x")},
	})
	_, src, err := checkoutInto(t, &Cloner{limits: DefaultLimits}, r, sha)
	if err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(src, "lib")); err != nil || target != "src" {
		t.Fatalf("lib -> %q, %v; want src", target, err)
	}
}

func TestCheckoutLimits(t *testing.T) {
	t.Parallel()
	three := []namedEntry{{"a", file("1")}, {"b", file("2")}, {"c", file("3")}}
	cases := map[string]struct {
		limits Limits
		files  []namedEntry
	}{
		"too many files": {Limits{MaxFiles: 2, MaxTotalBytes: 1 << 20, MaxFileBytes: 1 << 20}, three},
		"too many bytes": {Limits{MaxFiles: 10, MaxTotalBytes: 2, MaxFileBytes: 1 << 20}, three},
		"one big file":   {Limits{MaxFiles: 10, MaxTotalBytes: 1 << 20, MaxFileBytes: 10}, []namedEntry{{"big", file(strings.Repeat("x", 11))}}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRepo(t)
			sha := r.commit(tc.files)
			if _, _, err := checkoutInto(t, &Cloner{limits: tc.limits}, r, sha); !errors.Is(err, ErrTooLarge) {
				t.Fatalf("err = %v, want ErrTooLarge", err)
			}
		})
	}
}

func TestCloneRefusesBadInputBeforeTheNetwork(t *testing.T) {
	t.Parallel()
	c := NewCloner(DefaultLimits)
	sha := strings.Repeat("a", 40)
	cases := []struct{ url, branch, sha string }{
		{"http://github.com/a/b", "main", sha},
		{"file:///etc", "main", sha},
		{"ssh://git@github.com/a/b", "main", sha},
		{"https://user:token@github.com/a/b", "main", sha},
		{"https://github.com/a/b", "--upload-pack=touch /tmp/x", sha},
		{"https://github.com/a/b", "main", "HEAD"},
		{"https://github.com/a/b", "main", strings.Repeat("A", 40)},
	}
	for _, tc := range cases {
		_, err := c.Clone(context.Background(), tc.url, tc.branch, tc.sha, filepath.Join(t.TempDir(), "w"))
		if !errors.Is(err, ErrBadInput) {
			t.Errorf("Clone(%q, %q, %q) = %v, want ErrBadInput", tc.url, tc.branch, tc.sha, err)
		}
	}
}

func TestNewClonerLeavesOnlyGuardedTransports(t *testing.T) {
	t.Parallel()
	NewCloner(DefaultLimits)
	for _, scheme := range []string{"file", "ssh", "git"} {
		if _, ok := client.Protocols[scheme]; ok {
			t.Errorf("go-git still has a %s transport", scheme)
		}
	}
	if client.Protocols["http"] != client.Protocols["https"] {
		t.Error("http is not the guarded https client")
	}
}

// TestCloneFromGitHub uses the real network: set FORGEOPS_NETWORK_TESTS=1.
func TestCloneFromGitHub(t *testing.T) {
	if os.Getenv("FORGEOPS_NETWORK_TESTS") == "" {
		t.Skip("set FORGEOPS_NETWORK_TESTS=1 to clone from github.com")
	}
	c := NewCloner(DefaultLimits)
	const repo = "https://github.com/octocat/Hello-World"

	// Find the branch tip the way GitHub would report it in a push.
	remote := gogit.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{repo}})
	refs, err := remote.ListContext(withBudget(context.Background(), 1<<20), &gogit.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var tip string
	for _, ref := range refs {
		if ref.Name() == plumbing.NewBranchReferenceName("master") {
			tip = ref.Hash().String()
		}
	}
	if tip == "" {
		t.Fatal("octocat/Hello-World has no master branch")
	}

	src, err := c.Clone(context.Background(), repo, "master", tip, filepath.Join(t.TempDir(), "w"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(src, "README")); err != nil {
		t.Fatalf("README missing after clone: %v", err)
	}
	t.Logf("cloned %s at %s", repo, tip)

	_, err = c.Clone(context.Background(), repo, "master", strings.Repeat("0", 39)+"1", filepath.Join(t.TempDir(), "w"))
	if !errors.Is(err, ErrBranchMoved) {
		t.Errorf("an old commit: err = %v, want ErrBranchMoved", err)
	}

	// localtest.me is a public DNS name that resolves to 127.0.0.1: the guard must stop
	// it at connect time, because the URL itself looks public.
	_, err = c.Clone(context.Background(), "https://localtest.me/a/b", "main", tip, filepath.Join(t.TempDir(), "w"))
	if !errors.Is(err, ErrForbiddenAddress) {
		t.Errorf("a name resolving to loopback: err = %v, want ErrForbiddenAddress", err)
	}
}
