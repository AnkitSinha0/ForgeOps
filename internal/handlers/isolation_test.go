package handlers

import (
	"encoding/base64"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// The tenant isolation matrix (SECURITY_TESTING.md check 12): tenant B, holding a valid
// key of its own and every one of tenant A's IDs, attacks every route that takes an ID.
// Each attack must look exactly like a request for something that doesn't exist, and
// A's data must be unchanged afterwards.
//
// isolationCases is keyed by the router's own route pattern. A route added later with
// an ID in its path and no entry here fails TestIsolationMatrixCoversEveryRoute, so a
// new endpoint can't ship without its isolation case.
var isolationCases = map[string]string{
	// pattern -> request body for B's attack ("" for none)
	"GET /v1/projects/{id}":                 "",
	"PUT /v1/projects/{id}":                 `{"name":"stolen","repo_url":"https://evil.example/x","branch":"main"}`,
	"DELETE /v1/projects/{id}":              "",
	"POST /v1/projects/{id}/webhook-secret": "",
	"GET /v1/projects/{id}/env":             "",
	"PUT /v1/projects/{id}/env/{key}":       `{"value":"overwritten"}`,
	"DELETE /v1/projects/{id}/env/{key}":    "",
	"GET /v1/projects/{id}/deployments":     "",
	"DELETE /v1/api-keys/{id}":              "",
	"POST /webhooks/github/{projectID}":     "", // signature-authenticated: see TestWebhookOfAnotherTenantsProject
}

// idRoutes lists every route of the real router whose path takes an ID.
func idRoutes(t *testing.T, r chi.Routes) []string {
	t.Helper()
	var out []string
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(route, "/")
		if strings.Contains(route, "{") {
			out = append(out, method+" "+route)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func TestIsolationMatrixCoversEveryRoute(t *testing.T) {
	t.Parallel()
	a := newAPI(t)
	routes := idRoutes(t, a.router)
	if len(routes) == 0 {
		t.Fatal("chi.Walk found no routes with an ID; the guard would pass vacuously")
	}
	for _, r := range routes {
		if _, ok := isolationCases[r]; !ok {
			t.Errorf("route %q takes an ID but has no case in isolationCases", r)
		}
	}
	for c := range isolationCases {
		if !contains(routes, c) {
			t.Errorf("isolationCases has %q, which is not a route (renamed or removed?)", c)
		}
	}
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func TestTenantIsolationMatrix(t *testing.T) {
	t.Parallel()
	a := newAPI(t)
	keyA, _ := a.newTenant("acme")
	keyB, _ := a.newTenant("bravo")

	hookA := a.newHookProject(keyA, "web", "main")
	a.want(200, "PUT", "/v1/projects/"+hookA.ID+"/env/DB_PASSWORD", keyA, `{"value":"a-secret"}`)
	var keysA listBody[apiKeyView]
	mustJSON(t, a.want(200, "GET", "/v1/api-keys", keyA, "").body, &keysA)
	keyIDA := keysA.Items[0].ID

	// A's state before the attacks, read as A.
	before := map[string]string{
		"project": a.want(200, "GET", "/v1/projects/"+hookA.ID, keyA, "").body,
		"env":     a.want(200, "GET", "/v1/projects/"+hookA.ID+"/env", keyA, "").body,
		"keys":    a.want(200, "GET", "/v1/api-keys", keyA, "").body,
	}

	absent := uuid.NewString()
	fill := func(pattern, id string) string {
		path := strings.SplitN(pattern, " ", 2)[1]
		path = strings.ReplaceAll(path, "{key}", "DB_PASSWORD")
		if strings.HasPrefix(path, "/v1/api-keys/") {
			if id != absent {
				id = keyIDA
			}
		}
		return strings.ReplaceAll(path, "{id}", id)
	}
	for pattern, body := range isolationCases {
		if strings.HasPrefix(pattern, "POST /webhooks/") {
			continue
		}
		method := strings.SplitN(pattern, " ", 2)[0]
		got := a.do(method, fill(pattern, hookA.ID), keyB, body)
		missing := a.do(method, fill(pattern, absent), keyB, body)
		if got.status != 404 {
			t.Errorf("%s as tenant B = %d, want 404: %s", pattern, got.status, got.body)
			continue
		}
		if requestIDField.ReplaceAllString(got.body, "") != requestIDField.ReplaceAllString(missing.body, "") {
			t.Errorf("%s: B can tell A's resource from a missing one:\n%s\n%s", pattern, got.body, missing.body)
		}
	}

	// Nothing of A's changed, including the webhook secret B tried to rotate: A's old
	// secret still signs a push that queues a build.
	after := map[string]string{
		"project": a.want(200, "GET", "/v1/projects/"+hookA.ID, keyA, "").body,
		"env":     a.want(200, "GET", "/v1/projects/"+hookA.ID+"/env", keyA, "").body,
		"keys":    a.want(200, "GET", "/v1/api-keys", keyA, "").body,
	}
	for k := range before {
		if requestIDField.ReplaceAllString(before[k], "") != requestIDField.ReplaceAllString(after[k], "") {
			t.Errorf("A's %s changed:\n%s\n%s", k, before[k], after[k])
		}
	}
	r := a.deliver(delivery{projectID: hookA.ID, event: "push", deliveryID: "iso-1",
		body: pushBody("refs/heads/main", testSHA), secret: hookA.Secret})
	if r.status != 202 {
		t.Fatalf("A's own webhook after the attacks = %d (was its secret rotated by B?): %s", r.status, r.body)
	}
}

// A tenant holds the webhook secret of its own project. Signing a push with it and
// sending it to another tenant's project must be refused, and must build nothing.
func TestWebhookOfAnotherTenantsProject(t *testing.T) {
	t.Parallel()
	a := newAPI(t)
	keyA, _ := a.newTenant("acme")
	keyB, _ := a.newTenant("bravo")
	hookA := a.newHookProject(keyA, "web", "main")
	hookB := a.newHookProject(keyB, "web", "main")

	body := pushBody("refs/heads/main", testSHA)
	got := a.deliver(delivery{projectID: hookA.ID, event: "push", deliveryID: "x-1", body: body, secret: hookB.Secret})
	missing := a.deliver(delivery{projectID: uuid.NewString(), event: "push", deliveryID: "x-1", body: body, secret: hookB.Secret})
	if got.status != 401 {
		t.Fatalf("B's signature on A's project = %d, want 401: %s", got.status, got.body)
	}
	if requestIDField.ReplaceAllString(got.body, "") != requestIDField.ReplaceAllString(missing.body, "") {
		t.Errorf("B can tell A's project from a missing one:\n%s\n%s", got.body, missing.body)
	}
	if n := len(a.builds(hookA.ID)); n != 0 {
		t.Fatalf("%d build(s) queued on A's project by B's signature", n)
	}
}

// A pagination cursor only positions a query that is already scoped to the caller:
// a cursor pointing into A's names shows B its own projects and none of A's.
func TestCursorIntoAnotherTenantsRowsShowsNothingOfTheirs(t *testing.T) {
	t.Parallel()
	a := newAPI(t)
	keyA, _ := a.newTenant("acme")
	keyB, _ := a.newTenant("bravo")
	for _, n := range []string{"alpha", "beta", "gamma"} {
		a.newProject(keyA, n)
	}
	own := a.newProject(keyB, "zeta")

	for _, pos := range []string{"", "a", "alpha", "beta", "z"} {
		path := "/v1/projects?limit=10"
		if pos != "" {
			path += "&cursor=" + base64.RawURLEncoding.EncodeToString([]byte(pos))
		}
		r := a.want(200, "GET", path, keyB, "")
		for _, n := range []string{`"alpha"`, `"beta"`, `"gamma"`} {
			if strings.Contains(r.body, n) {
				t.Errorf("cursor %q: B's list shows A's project %s: %s", pos, n, r.body)
			}
		}
		if pos == "" && !strings.Contains(r.body, own) {
			t.Errorf("B's first page lacks its own project: %s", r.body)
		}
	}
}
