package git

import (
	"bytes"
	"compress/zlib"
	"path"
	"strings"
	"testing"
	"time"
)

// Fuzz tests for everything in this package that reads input ForgeOps doesn't control:
// webhook bodies and headers (from the internet, before and after the signature), and
// tree paths, symlink targets and packfiles (from the tenant's repository).
// SECURITY_TESTING.md check 8. `go test` runs the seeds; `go test -fuzz FuzzX` explores.

func FuzzParsePush(f *testing.F) {
	f.Add([]byte(`{"ref":"refs/heads/main","after":"0123456789abcdef0123456789abcdef01234567","deleted":false}`))
	f.Add([]byte(`{"ref":"refs/heads/main","after":"0000000000000000000000000000000000000000"}`))
	f.Add([]byte(`{"ref":"","after":"x"}`))
	f.Add([]byte(`{"ref":"refs/heads/a","after":"0123456789ABCDEF0123456789abcdef01234567"}`))
	f.Add([]byte(`[]`))
	f.Fuzz(func(t *testing.T, body []byte) {
		e, err := ParsePush(body)
		if err != nil {
			return
		}
		if e.Ref == "" {
			t.Fatalf("accepted an empty ref from %q", body)
		}
		// A push that builds must name one exact commit: 40 lowercase hex characters.
		if !e.Deleted && !shaPattern.MatchString(e.After) {
			t.Fatalf("accepted after=%q from %q", e.After, body)
		}
	})
}

// Only the exact HMAC of the body under the secret passes; Sign's own output always does.
func FuzzVerifySignature(f *testing.F) {
	f.Add([]byte("secret"), []byte(`{"ref":"x"}`), "sha256=00")
	f.Add([]byte(""), []byte(""), "")
	f.Add([]byte("k"), []byte("b"), "sha1=abc")
	f.Fuzz(func(t *testing.T, secret, body []byte, header string) {
		want := Sign(secret, body)
		if err := VerifySignature(secret, body, want); err != nil {
			t.Fatalf("Sign's own signature was refused: %v", err)
		}
		// Upper-case hex decodes to the same bytes, so EqualFold is the right comparison;
		// any header that isn't the signature in some letter case must be refused.
		if VerifySignature(secret, body, header) == nil && !strings.EqualFold(header, want) {
			t.Fatalf("accepted %q, the real signature is %q", header, want)
		}
	})
}

// escapes walks target from link's directory the way a filesystem would, component by
// component, and reports whether it ever leaves the tree. It is written separately
// from checkSymlink on purpose: the fuzzer compares the two.
func escapes(link, target string) bool {
	depth := strings.Count(path.Dir(link), "/") + 1
	if path.Dir(link) == "." {
		depth = 0
	}
	for _, part := range strings.Split(target, "/") {
		switch part {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return true
			}
		default:
			depth++
		}
	}
	return false
}

func FuzzCheckPathAndSymlink(f *testing.F) {
	f.Add("a/b", "../c")
	f.Add("a", "..")
	f.Add("x/y/z", "../../..")
	f.Add("d/s", "./../..")
	f.Add(".git/config", "x")
	f.Add("a/.GIT. /b", "x")
	f.Add("a", "/etc/passwd")
	f.Add("a", "c:/x")
	f.Add("a/b", "b/../../c")
	f.Fuzz(func(t *testing.T, name, target string) {
		if checkPath(name) == nil {
			if path.IsAbs(name) || strings.ContainsAny(name, "\\\x00") {
				t.Fatalf("checkPath accepted %q", name)
			}
			for _, part := range strings.Split(name, "/") {
				if part == ".." || part == "." || part == "" ||
					strings.EqualFold(strings.TrimRight(part, ". "), ".git") {
					t.Fatalf("checkPath accepted %q (component %q)", name, part)
				}
			}
		}
		if checkPath(name) != nil {
			return
		}
		if checkSymlink(name, target) == nil {
			if escapes(name, target) {
				t.Fatalf("checkSymlink(%q, %q) accepted a target that leaves the tree", name, target)
			}
			if path.IsAbs(target) || strings.ContainsAny(target, "\\:\x00") {
				t.Fatalf("checkSymlink(%q, %q) accepted an absolute or odd target", name, target)
			}
		}
	})
}

// fuzzZlib compresses b (the seed packs need real zlib streams).
func fuzzZlib(b []byte) []byte {
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

// checkPack sees the pack before go-git does (the Phase 3 decompression-bomb fix), so
// any input must end quickly, without a panic, and within the limits.
func FuzzCheckPack(f *testing.F) {
	blob := func(content []byte) rawObject {
		return rawObject{typ: objBlob, size: uint64(len(content)), zdata: fuzzZlib(content)}
	}
	delta := func(base int, baseSize, target uint64) rawObject {
		d := append(varint(baseSize), varint(target)...)
		d = append(d, bytes.Repeat([]byte{0x80}, int(target/0x10000))...)
		return rawObject{typ: objOfsDelta, size: uint64(len(d)), base: base, zdata: fuzzZlib(d)}
	}
	f.Add(buildPack([]rawObject{blob([]byte("hello"))}))
	f.Add(buildPack([]rawObject{blob(bytes.Repeat([]byte("a"), 0x10000)), delta(0, 0x10000, 4<<20)}))
	f.Add(buildPack(nil))
	f.Add([]byte("PACK\x00\x00\x00\x02\xff\xff\xff\xff"))
	f.Add([]byte{})
	limits := Limits{MaxFiles: 10, MaxFileBytes: 1 << 20, MaxTotalBytes: 2 << 20}
	f.Fuzz(func(t *testing.T, pack []byte) {
		start := time.Now()
		_ = checkPack(bytes.NewReader(pack), limits)
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("checkPack took %s on %d bytes", took, len(pack))
		}
	})
}
