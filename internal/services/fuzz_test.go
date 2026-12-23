package services

import (
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/AnkitSinha0/forgeops/internal/hostnames"
	"github.com/google/uuid"
)

// Fuzz tests for request values the services check before anything reaches SQL or a
// git client. SECURITY_TESTING.md check 8.

// A cursor reaches SQL as parameters, so whatever decodes must be a value Postgres
// accepts (a 500 otherwise), and a cursor ForgeOps made must come back unchanged.
func FuzzDecodeTimeCursor(f *testing.F) {
	f.Add(encodeTimeCursor(time.UnixMicro(1_700_000_000_000_000).UTC(), uuid.MustParse("383808e1-8d40-4b8c-9f3a-0a1b2c3d4e5f")))
	f.Add("")
	f.Add("!!!")
	f.Add(encodeCursor("-1.x"))
	f.Add(encodeCursor("99999999999999999999." + uuid.NewString()))
	f.Fuzz(func(t *testing.T, c string) {
		cur, err := decodeTimeCursor(c)
		if err != nil || cur == nil {
			return
		}
		micros := cur.CreatedAt.UnixMicro()
		if micros < 0 || micros > maxCursorMicros {
			t.Fatalf("decoded a time outside Postgres's range from %q: %v", c, cur.CreatedAt)
		}
		back, err := decodeTimeCursor(encodeTimeCursor(cur.CreatedAt, cur.ID))
		if err != nil || back.CreatedAt.UnixMicro() != micros || back.ID != cur.ID {
			t.Fatalf("round trip of %q changed it: %+v -> %+v (%v)", c, cur, back, err)
		}
	})
}

// Whatever checkRepoURL accepts goes to a git client: https only, no credentials,
// query or fragment, no hidden characters even once unescaped, and a public hostname.
func FuzzCheckRepoURL(f *testing.F) {
	for _, s := range []string{"https://github.com/acme/web", "https://gitlab.example.com:8443/a/b.git",
		"http://github.com/a", "https://user:pw@github.com/a", "https://169.254.169.254/latest",
		"https://github.com/a%00b", "https://github.com/a?x=1", "https://github.com/a#", "file:///etc/passwd",
		"https://localhost/a", "https://github.com:99999/a", "https://git\u202ehub.com/a", "https://[::1]/a"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if checkRepoURL(raw) != nil {
			return
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("accepted %q, which doesn't parse: %v", raw, err)
		}
		if u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			t.Fatalf("accepted %q: scheme %q, user %v, query %q, fragment %q", raw, u.Scheme, u.User, u.RawQuery, u.Fragment)
		}
		for _, s := range []string{raw, u.Path, u.Hostname()} {
			if strings.ContainsFunc(s, func(r rune) bool {
				return unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
			}) {
				t.Fatalf("accepted %q, which hides a control, space or formatting character", raw)
			}
		}
		if _, err := hostnames.Canonical(u.Hostname()); err != nil {
			t.Fatalf("accepted %q, whose host %q isn't a public hostname", raw, u.Hostname())
		}
	})
}

// A branch name ends up in a git ref and, from Phase 4, in build steps: it must never
// read as an option or break out of refs/heads/.
func FuzzCheckBranch(f *testing.F) {
	for _, s := range []string{"main", "feature/new-ui", "-x", "--upload-pack=x", "HEAD", "a..b", "a.lock/b",
		"feature/.x", "a/", "a//b", ".hidden", "a b", "release/1.0"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, b string) {
		if checkBranch(b) != nil {
			return
		}
		if b == "" || strings.HasPrefix(b, "-") || b == "HEAD" || strings.Contains(b, "..") ||
			strings.ContainsAny(b, " \t\n\\:~^?*[\x00") || strings.HasSuffix(b, "/") {
			t.Fatalf("accepted branch %q", b)
		}
		for _, part := range strings.Split(b, "/") {
			if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
				t.Fatalf("accepted branch %q (component %q)", b, part)
			}
		}
	})
}
