package git

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ── network guard ───────────────────────────────────────────────────────────

func TestPublicAddr(t *testing.T) {
	t.Parallel()
	blocked := []string{
		"127.0.0.1", "127.8.9.10", "10.0.0.1", "172.16.0.1", "192.168.1.1",
		"169.254.169.254", // cloud metadata
		"100.64.0.1", "0.0.0.0", "0.1.2.3", "255.255.255.255", "224.0.0.1", "240.0.0.1",
		"192.0.2.1", "198.18.0.1",
		"::1", "::", "fe80::1", "fc00::1", "fd12::1", "ff02::1",
		"::ffff:127.0.0.1", "::ffff:169.254.169.254", "::ffff:10.0.0.1", // IPv4-mapped
		"64:ff9b::7f00:1", // NAT64 of 127.0.0.1
		"2002:7f00:1::1",  // 6to4 of 127.0.0.1
		"2001:0:7f00:1::", // Teredo
		"2001:db8::1",
		"::7f00:1", // IPv4-compatible (deprecated)
	}
	allowed := []string{"140.82.112.3", "::ffff:140.82.112.3", "1.1.1.1", "8.8.8.8", "2606:50c0:8000::153", "2a00:1450:4001:80b::200e"}
	for _, s := range blocked {
		if publicAddr(netip.MustParseAddr(s)) {
			t.Errorf("publicAddr(%s) = true, want false", s)
		}
	}
	for _, s := range allowed {
		if !publicAddr(netip.MustParseAddr(s)) {
			t.Errorf("publicAddr(%s) = false, want true", s)
		}
	}
}

// The real client, against a real listener on loopback: the connection must be
// refused before it is made.
func TestClientRefusesToConnectToLoopback(t *testing.T) {
	t.Parallel()
	reached := make(chan struct{}, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached <- struct{}{} }))
	defer srv.Close()

	req, _ := http.NewRequestWithContext(withBudget(context.Background(), 1<<20), "GET", srv.URL, nil)
	_, err := newHTTPClient().Do(req)
	if !errors.Is(err, ErrForbiddenAddress) {
		t.Fatalf("err = %v, want ErrForbiddenAddress", err)
	}
	select {
	case <-reached:
		t.Fatal("the request reached the server")
	default:
	}
}

func TestClientRefusesRequestsWithoutABudget(t *testing.T) {
	t.Parallel()
	req, _ := http.NewRequest("GET", "https://example.com/", nil)
	if _, err := newHTTPClient().Do(req); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("err = %v, want a missing-budget error", err)
	}
}

func TestBudgetStopsAnOversizedDownload(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	defer srv.Close()
	// The budget transport over a plain one: the guard would refuse this loopback server.
	client := &http.Client{Transport: &budgetTransport{next: http.DefaultTransport}}

	ctx := withBudget(context.Background(), 3000)
	for i, want := range []error{ErrTooLarge, ErrTooLarge} {
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		// The second request shares the budget, which is already spent.
		if !errors.Is(err, want) {
			t.Fatalf("request %d: err = %v, want %v", i+1, err, want)
		}
	}
}

// ── webhook signatures ──────────────────────────────────────────────────────

func TestVerifySignature(t *testing.T) {
	t.Parallel()
	secret := []byte("s3cret")
	body := []byte(`{"ref":"refs/heads/main"}`)
	good := Sign(secret, body)
	if err := VerifySignature(secret, body, good); err != nil {
		t.Fatalf("a correct signature failed: %v", err)
	}
	bad := map[string]string{
		"missing":             "",
		"sha1 header style":   "sha1=" + strings.Repeat("a", 40),
		"no prefix":           strings.TrimPrefix(good, "sha256="),
		"uppercase prefix":    "SHA256=" + strings.TrimPrefix(good, "sha256="),
		"truncated":           good[:len(good)-2],
		"extra byte":          good + "00",
		"not hex":             "sha256=" + strings.Repeat("z", 64),
		"another secret":      Sign([]byte("other"), body),
		"another body":        Sign(secret, []byte(`{"ref":"refs/heads/evil"}`)),
		"whitespace appended": good + " ",
	}
	for name, header := range bad {
		if err := VerifySignature(secret, body, header); !errors.Is(err, ErrBadSignature) {
			t.Errorf("%s: err = %v, want ErrBadSignature", name, err)
		}
	}
	// The same JSON with different spacing is a different body.
	if err := VerifySignature(secret, []byte(`{"ref": "refs/heads/main"}`), good); err == nil {
		t.Error("a re-encoded body verified: the check must use the raw bytes")
	}
}

func TestParsePush(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 40)
	e, err := ParsePush([]byte(`{"ref":"refs/heads/main","after":"` + sha + `","deleted":false,"extra":{}}`))
	if err != nil || e.Ref != "refs/heads/main" || e.After != sha || e.Deleted {
		t.Fatalf("got %+v, %v", e, err)
	}
	e, err = ParsePush([]byte(`{"ref":"refs/heads/main","after":"` + zeroSHA + `"}`))
	if err != nil || !e.Deleted {
		t.Fatalf("an all-zero after must read as deleted: %+v, %v", e, err)
	}
	for _, body := range []string{
		``, `[]`, `{"after":"` + sha + `"}`, `{"ref":"refs/heads/main","after":"HEAD"}`,
		`{"ref":"refs/heads/main","after":"` + strings.ToUpper(sha) + `"}`,
		`{"ref":"refs/heads/main","after":"--upload-pack=x"}`,
	} {
		if _, err := ParsePush([]byte(body)); !errors.Is(err, ErrBadPayload) {
			t.Errorf("ParsePush(%q) = %v, want ErrBadPayload", body, err)
		}
	}
}

// ── framework detection ─────────────────────────────────────────────────────

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDetect(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		files map[string]string
		want  Strategy
	}{
		"go":            {map[string]string{"go.mod": "module x"}, Strategy{Framework: FrameworkGo}},
		"go wins":       {map[string]string{"go.mod": "module x", "package.json": "{}", "index.html": ""}, Strategy{Framework: FrameworkGo}},
		"npm default":   {map[string]string{"package.json": `{}`}, Strategy{Framework: FrameworkNode, PackageManager: "npm"}},
		"npm lockfile":  {map[string]string{"package.json": `{"scripts":{"build":"vite build"}}`, "package-lock.json": "{}"}, Strategy{Framework: FrameworkNode, PackageManager: "npm", HasBuildScript: true}},
		"pnpm lockfile": {map[string]string{"package.json": `{}`, "pnpm-lock.yaml": ""}, Strategy{Framework: FrameworkNode, PackageManager: "pnpm"}},
		"yarn lockfile": {map[string]string{"package.json": `{}`, "yarn.lock": ""}, Strategy{Framework: FrameworkNode, PackageManager: "yarn"}},
		"bun lockfile":  {map[string]string{"package.json": `{}`, "bun.lock": ""}, Strategy{Framework: FrameworkNode, PackageManager: "bun"}},
		"corepack":      {map[string]string{"package.json": `{"packageManager":"pnpm@9.1.0"}`}, Strategy{Framework: FrameworkNode, PackageManager: "pnpm"}},
		"lockfile wins": {map[string]string{"package.json": `{"packageManager":"pnpm@9.1.0"}`, "yarn.lock": ""}, Strategy{Framework: FrameworkNode, PackageManager: "yarn"}},
		"unknown pm":    {map[string]string{"package.json": `{"packageManager":"evil@1"}`}, Strategy{Framework: FrameworkNode, PackageManager: "npm"}},
		"static":        {map[string]string{"index.html": "<h1>hi</h1>"}, Strategy{Framework: FrameworkStatic}},
	}
	for name, tc := range cases {
		got, err := Detect(writeFiles(t, tc.files))
		if err != nil || got != tc.want {
			t.Errorf("%s: Detect = %+v, %v; want %+v", name, got, err, tc.want)
		}
	}

	if _, err := Detect(writeFiles(t, map[string]string{"README.md": "", "src/index.html": ""})); !errors.Is(err, ErrNoFramework) {
		t.Errorf("nothing at the root: err = %v, want ErrNoFramework", err)
	}
	if _, err := Detect(writeFiles(t, map[string]string{"package.json": "{nope"})); err == nil {
		t.Error("invalid package.json was accepted")
	}
	if _, err := Detect(writeFiles(t, map[string]string{"package.json": `{"a":"` + strings.Repeat("x", maxPackageJSON) + `"}`})); err == nil {
		t.Error("a package.json over 1 MiB was read")
	}
	// A directory named go.mod is not a go.mod.
	dir := writeFiles(t, map[string]string{"go.mod/x": "", "index.html": ""})
	if got, err := Detect(dir); err != nil || got.Framework != FrameworkStatic {
		t.Errorf("go.mod as a directory: Detect = %+v, %v; want static", got, err)
	}
}

func TestDetectIgnoresSymlinkedManifests(t *testing.T) {
	t.Parallel()
	if !symlinksWork(t) {
		t.Skip("this machine can't create symlinks (Windows without Developer Mode)")
	}
	outside := writeFiles(t, map[string]string{"go.mod": "module x"})
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "go.mod"), filepath.Join(dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	if _, err := Detect(dir); !errors.Is(err, ErrNoFramework) {
		t.Fatalf("a symlinked go.mod was followed: err = %v", err)
	}
}
