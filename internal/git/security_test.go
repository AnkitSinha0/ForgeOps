package git

// Regression tests from the Phase 3 security audit (2026-12-21). Each was seen red
// before its fix; see JIT/SecurityAudit-2026-12-21.md.

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	gitfile "github.com/go-git/go-git/v5/plumbing/transport/file"
)

// ── hand-built packfiles ─────────────────────────────────────────────────────
// Git's pack format: "PACK", version 2, object count, then per object a type+size
// header and a zlib stream, then a SHA-1 of everything before it. Building the bytes
// by hand lets a test declare sizes no honest server would send, without the test
// itself holding those sizes in memory.

const (
	objBlob     = 3
	objOfsDelta = 6
)

type rawObject struct {
	typ   int
	size  uint64 // the size the header declares (for a delta: the delta's own size)
	base  int    // for objOfsDelta: index of the base object in the pack
	zdata []byte // the zlib stream
}

func zlibOf(t *testing.T, write func(w *zlib.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	write(w)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func blobOf(t *testing.T, content []byte) rawObject {
	return rawObject{typ: objBlob, size: uint64(len(content)), zdata: zlibOf(t, func(w *zlib.Writer) { _, _ = w.Write(content) })}
}

// zeroBlob is a blob of n zero bytes, compressed while it is written.
func zeroBlob(t *testing.T, n int) rawObject {
	chunk := make([]byte, 1<<20)
	return rawObject{typ: objBlob, size: uint64(n), zdata: zlibOf(t, func(w *zlib.Writer) {
		for left := n; left > 0; left -= len(chunk) {
			_, _ = w.Write(chunk[:min(left, len(chunk))])
		}
	})}
}

func varint(n uint64) []byte {
	var out []byte
	for {
		b := byte(n & 0x7f)
		n >>= 7
		if n == 0 {
			return append(out, b)
		}
		out = append(out, b|0x80)
	}
}

// amplifyingDelta is a delta on a base of baseSize bytes whose result is target
// bytes: each 0x80 byte means "copy 0x10000 bytes from offset 0 of the base". One
// byte of delta, 64 KiB of output.
func amplifyingDelta(t *testing.T, base int, baseSize, target uint64) rawObject {
	delta := append(varint(baseSize), varint(target)...)
	delta = append(delta, bytes.Repeat([]byte{0x80}, int(target/0x10000))...)
	return rawObject{typ: objOfsDelta, size: uint64(len(delta)), base: base, zdata: zlibOf(t, func(w *zlib.Writer) { _, _ = w.Write(delta) })}
}

func objectHeader(typ int, size uint64) []byte {
	b := byte(typ<<4) | byte(size&0x0f)
	size >>= 4
	var out []byte
	for size != 0 {
		out = append(out, b|0x80)
		b = byte(size & 0x7f)
		size >>= 7
	}
	return append(out, b)
}

// ofsDistance is Git's encoding of how far back a delta's base starts.
func ofsDistance(n uint64) []byte {
	out := []byte{byte(n & 0x7f)}
	for n >>= 7; n != 0; n >>= 7 {
		n--
		out = append([]byte{0x80 | byte(n&0x7f)}, out...)
	}
	return out
}

func buildPack(objs []rawObject) []byte {
	var buf bytes.Buffer
	buf.WriteString("PACK")
	_ = binary.Write(&buf, binary.BigEndian, uint32(2))
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(objs)))
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = buf.Len()
		buf.Write(objectHeader(o.typ, o.size))
		if o.typ == objOfsDelta {
			buf.Write(ofsDistance(uint64(offsets[i] - offsets[o.base])))
		}
		buf.Write(o.zdata)
	}
	sum := sha1.Sum(buf.Bytes())
	buf.Write(sum[:])
	return buf.Bytes()
}

// storePack hands pack to the clone's object store the way a fetch does.
func storePack(t *testing.T, c *Cloner, pack []byte) error {
	t.Helper()
	return packfile.UpdateObjectStorage(c.newStore(t.TempDir()), bytes.NewReader(pack))
}

// A pack is only refused for its declared sizes before go-git inflates it. Measured
// before the fix: a 1.1 MB pack holding a 1 GiB blob of zeros took the executor to
// 1038 MiB of memory during the fetch, before checkout's size limits ran.
func TestPackOverTheLimitsIsRefusedBeforeIndexing(t *testing.T) {
	small := Limits{MaxFiles: 2, MaxTotalBytes: 2 << 20, MaxFileBytes: 1 << 20, MaxDownloadBytes: 1 << 30, Timeout: time.Minute}
	oneMiB := func(first byte) rawObject {
		b := make([]byte, 1<<20)
		b[0] = first
		return blobOf(t, b)
	}
	cases := map[string]struct {
		limits Limits
		objs   []rawObject
	}{
		// 128 MiB > MaxFileBytes (100 MiB). Compressed, it is about 128 KiB.
		"one object declared over the file limit": {DefaultLimits, []rawObject{zeroBlob(t, 128<<20)}},
		// 2 KiB of delta that expands a 64 KiB base to 128 MiB.
		"a delta whose result is over the file limit": {DefaultLimits, []rawObject{
			zeroBlob(t, 0x10000), amplifyingDelta(t, 0, 0x10000, 128<<20),
		}},
		// Each object costs parser memory however small it is.
		"more objects than the files limit allows": {small, []rawObject{
			blobOf(t, []byte("a")), blobOf(t, []byte("b")), blobOf(t, []byte("c")),
			blobOf(t, []byte("d")), blobOf(t, []byte("e")), blobOf(t, []byte("f")),
		}},
		"objects that together are over the total limit": {small, []rawObject{oneMiB(1), oneMiB(2), oneMiB(3)}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := storePack(t, &Cloner{limits: tc.limits}, buildPack(tc.objs))
			if !errors.Is(err, ErrTooLarge) {
				t.Fatalf("err = %v, want ErrTooLarge", err)
			}
		})
	}

	t.Run("an ordinary pack still stores", func(t *testing.T) {
		objs := []rawObject{blobOf(t, []byte("hello")), zeroBlob(t, 0x10000), amplifyingDelta(t, 1, 0x10000, 0x20000)}
		if err := storePack(t, &Cloner{limits: DefaultLimits}, buildPack(objs)); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
	})
}

// ── fetches from a local repository ─────────────────────────────────────────

// allowLocalTransport puts go-git's file transport back for one test. NewCloner
// removes it process-wide, so these tests must not be parallel: Go runs sequential
// top-level tests before any parallel one resumes, and Cleanup restores the table.
func allowLocalTransport(t *testing.T) {
	prev, had := client.Protocols["file"]
	client.InstallProtocol("file", gitfile.DefaultClient)
	t.Cleanup(func() {
		if had {
			client.InstallProtocol("file", prev)
		} else {
			client.InstallProtocol("file", nil)
		}
	})
}

// localRemote writes a bare repository whose main branch holds files, and returns
// its path and the commit SHA.
func localRemote(t *testing.T, files map[string][]byte) (string, string) {
	t.Helper()
	dir := t.TempDir()
	repo, err := gogit.PlainInit(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	st := repo.Storer
	put := func(o interface {
		Encode(plumbing.EncodedObject) error
	}) plumbing.Hash {
		obj := st.NewEncodedObject()
		if err := o.Encode(obj); err != nil {
			t.Fatal(err)
		}
		h, err := st.SetEncodedObject(obj)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	var entries []object.TreeEntry
	for name, content := range files {
		obj := st.NewEncodedObject()
		obj.SetType(plumbing.BlobObject)
		w, _ := obj.Writer()
		_, _ = w.Write(content)
		_ = w.Close()
		h, err := st.SetEncodedObject(obj)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: h})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	tree := put(&object.Tree{Entries: entries})
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1, 0)}
	commit := put(&object.Commit{Author: sig, Committer: sig, Message: "test", TreeHash: tree})
	if err := st.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("main"), commit)); err != nil {
		t.Fatal(err)
	}
	return dir, commit.String()
}

// packFiles lists what a fetch left in the object store.
func packFiles(t *testing.T, gitDir string) []string {
	t.Helper()
	var found []string
	_ = filepath.WalkDir(gitDir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(d.Name(), "pack") {
			found = append(found, d.Name())
		}
		return nil
	})
	return found
}

// A push whose commit is no longer the branch tip used to cost a full download before
// the checkout noticed. A tenant holding its own webhook secret could queue thousands
// of those, and the one executor serves every tenant in order.
func TestFetchChecksTheTipBeforeDownloading(t *testing.T) {
	allowLocalTransport(t)
	remote, tip := localRemote(t, map[string][]byte{"index.html": []byte("<h1>hi</h1>")})
	c := &Cloner{limits: DefaultLimits}

	gitDir := t.TempDir()
	_, err := c.fetch(context.Background(), remote, "main", strings.Repeat("a", 40), gitDir)
	if !errors.Is(err, ErrBranchMoved) {
		t.Fatalf("stale commit: err = %v, want ErrBranchMoved", err)
	}
	if got := packFiles(t, gitDir); len(got) != 0 {
		t.Fatalf("stale commit: the fetch downloaded %v anyway", got)
	}

	if _, err := c.fetch(context.Background(), remote, "main", tip, t.TempDir()); err != nil {
		t.Fatalf("current tip: err = %v, want nil", err)
	}
}

// Wiring check for the pack limits: a real fetch, not a hand-fed pack.
func TestFetchRefusesAnOversizedObjectBeforeStoringIt(t *testing.T) {
	allowLocalTransport(t)
	remote, tip := localRemote(t, map[string][]byte{"big.bin": make([]byte, 2<<20)})
	c := &Cloner{limits: Limits{MaxFiles: 10, MaxTotalBytes: 8 << 20, MaxFileBytes: 1 << 20, MaxDownloadBytes: 1 << 30, Timeout: time.Minute}}

	gitDir := t.TempDir()
	_, err := c.fetch(context.Background(), remote, "main", tip, gitDir)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	if got := packFiles(t, gitDir); len(got) != 0 {
		t.Fatalf("the refused pack was kept: %v", got)
	}
}

// ── symlink chains ──────────────────────────────────────────────────────────

// checkSymlink judges each link by its text alone. Two links that each pass can still
// combine into one that leaves the tree: d/s -> ".." is the tree root, so esc ->
// "d/s/.." reads as "d" but really is the workspace above src. The build in Phase 4
// would follow it.
func TestCheckoutRefusesSymlinkChainsThatLeaveTheTree(t *testing.T) {
	t.Parallel()
	if !symlinksWork(t) {
		t.Skip("this machine can't create symlinks (Windows without Developer Mode)")
	}
	cases := map[string][]namedEntry{
		"link through a link to the root": {
			{"d/s", link("..")},
			{"esc", link("d/s/..")},
		},
		"two levels up": {
			{"d/s", link("..")},
			{"esc", link("d/s/../d/s/..")},
		},
		// Added after the red run: the outside target doesn't exist, so a check that
		// only looked for an existing file would call it dangling and keep it.
		"escape to a missing path": {
			{"d/s", link("..")},
			{"esc", link("d/s/../not-there")},
		},
		"chain defined before its first link": {
			{"a", link("z/s/..")},
			{"z/s", link("..")},
		},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRepo(t)
			sha := r.commit(files)
			if _, _, err := checkoutInto(t, &Cloner{limits: DefaultLimits}, r, sha); !errors.Is(err, ErrUnsafeRepo) {
				t.Fatalf("err = %v, want ErrUnsafeRepo", err)
			}
		})
	}

	t.Run("chains that stay inside are kept", func(t *testing.T) {
		t.Parallel()
		r := newTestRepo(t)
		sha := r.commit([]namedEntry{
			{"a/up", link("..")},
			{"a/b", link("up/c")},
			{"c", file("x")},
			{"dangling", link("not-there")},
		})
		if _, _, err := checkoutInto(t, &Cloner{limits: DefaultLimits}, r, sha); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
	})
}
