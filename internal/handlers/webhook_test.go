package handlers

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/AnkitSinha0/forgeops/internal/git"
	"github.com/AnkitSinha0/forgeops/internal/models"
	"github.com/google/uuid"
)

type hookProject struct {
	ID     string
	Secret string
}

func (a *testAPI) newHookProject(key, name, branch string) hookProject {
	a.t.Helper()
	r := a.want(201, "POST", "/v1/projects", key,
		fmt.Sprintf(`{"name":%q,"repo_url":"https://github.com/acme/%s","branch":%q}`, name, name, branch))
	var p struct {
		ID            string `json:"id"`
		WebhookSecret string `json:"webhook_secret"`
		WebhookPath   string `json:"webhook_path"`
	}
	mustJSON(a.t, r.body, &p)
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(p.WebhookSecret) {
		a.t.Fatalf("webhook_secret = %q, want 64 hex characters", p.WebhookSecret)
	}
	if p.WebhookPath != "/webhooks/github/"+p.ID {
		a.t.Fatalf("webhook_path = %q", p.WebhookPath)
	}
	return hookProject{p.ID, p.WebhookSecret}
}

type delivery struct {
	projectID   string
	event       string
	deliveryID  string
	body        string
	signature   string // used as given when set
	secret      string // signs body when signature is empty
	contentType string
}

func (a *testAPI) deliver(d delivery) result {
	a.t.Helper()
	req := httptest.NewRequest("POST", "/webhooks/github/"+d.projectID, strings.NewReader(d.body))
	if d.contentType == "" {
		d.contentType = "application/json"
	}
	req.Header.Set("Content-Type", d.contentType)
	if d.event != "" {
		req.Header.Set("X-GitHub-Event", d.event)
	}
	if d.deliveryID != "" {
		req.Header.Set("X-GitHub-Delivery", d.deliveryID)
	}
	sig := d.signature
	if sig == "" && d.secret != "" {
		sig = git.Sign([]byte(d.secret), []byte(d.body))
	}
	if sig != "" {
		req.Header.Set(git.SignatureHeader, sig)
	}
	rec := httptest.NewRecorder()
	a.router.ServeHTTP(rec, req)
	return result{rec.Code, rec.Body.String(), rec.Header()}
}

func pushBody(ref, sha string) string {
	return fmt.Sprintf(`{"ref":%q,"before":"%s","after":%q,"deleted":false,"repository":{"clone_url":"https://evil.example/x.git"}}`,
		ref, strings.Repeat("0", 40), sha)
}

type hookResponse struct {
	Status  string `json:"status"`
	BuildID string `json:"build_id"`
	Reason  string `json:"reason"`
}

func (a *testAPI) builds(projectID string) []models.Build {
	a.t.Helper()
	var bs []models.Build
	if err := a.db.Where("project_id = ?", projectID).Order("created_at").Find(&bs).Error; err != nil {
		a.t.Fatal(err)
	}
	return bs
}

var testSHA = strings.Repeat("a", 40)

func TestProjectWebhookSecretIsShownOnlyOnCreateAndRotate(t *testing.T) {
	t.Parallel()
	a := newAPI(t)
	key, _ := a.newTenant("acme")
	other, _ := a.newTenant("other")
	p := a.newHookProject(key, "web", "main")

	for _, path := range []string{"/v1/projects/" + p.ID, "/v1/projects"} {
		if r := a.want(200, "GET", path, key, ""); strings.Contains(r.body, "webhook_secret") || strings.Contains(r.body, p.Secret) {
			t.Errorf("GET %s shows the webhook secret: %s", path, r.body)
		}
	}
	// The stored value is ciphertext, not the secret.
	var stored models.Project
	if err := a.db.Where("id = ?", p.ID).Take(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored.WebhookSecret), p.Secret) {
		t.Error("the webhook secret is stored in plaintext")
	}

	a.want(404, "POST", "/v1/projects/"+p.ID+"/webhook-secret", other, "")
	r := a.want(200, "POST", "/v1/projects/"+p.ID+"/webhook-secret", key, "")
	var rotated struct {
		WebhookSecret string `json:"webhook_secret"`
	}
	mustJSON(t, r.body, &rotated)
	if rotated.WebhookSecret == p.Secret || len(rotated.WebhookSecret) != 64 {
		t.Fatalf("rotate returned %q", rotated.WebhookSecret)
	}

	push := delivery{projectID: p.ID, event: "push", deliveryID: "d-1", body: pushBody("refs/heads/main", testSHA)}
	push.secret = p.Secret
	if r := a.deliver(push); r.status != 401 {
		t.Errorf("the old secret after rotation = %d, want 401", r.status)
	}
	push.secret = rotated.WebhookSecret
	if r := a.deliver(push); r.status != 202 {
		t.Errorf("the new secret = %d, want 202: %s", r.status, r.body)
	}
}

func TestWebhookPushQueuesOneBuildPerDelivery(t *testing.T) {
	t.Parallel()
	a := newAPI(t)
	key, tenantID := a.newTenant("acme")
	p := a.newHookProject(key, "web", "release/v2")
	push := delivery{projectID: p.ID, event: "push", deliveryID: "72d3162e-cc78-11e3-81ab-4c9367dc0958",
		body: pushBody("refs/heads/release/v2", testSHA), secret: p.Secret}

	r := a.deliver(push)
	if r.status != 202 {
		t.Fatalf("push = %d: %s", r.status, r.body)
	}
	var first hookResponse
	mustJSON(t, r.body, &first)
	if first.Status != "queued" || first.BuildID == "" {
		t.Fatalf("push response = %+v", first)
	}

	bs := a.builds(p.ID)
	if len(bs) != 1 {
		t.Fatalf("%d builds, want 1", len(bs))
	}
	b := bs[0]
	if b.ID.String() != first.BuildID || b.TenantID != tenantID || b.CommitSHA != testSHA ||
		b.Branch != "release/v2" || b.Status != models.BuildQueued || b.DeliveryID == nil || *b.DeliveryID != push.deliveryID {
		t.Fatalf("stored build = %+v", b)
	}

	// GitHub's "Redeliver" sends the same delivery ID.
	r = a.deliver(push)
	var again hookResponse
	mustJSON(t, r.body, &again)
	if r.status != 200 || again.Status != "duplicate" || again.BuildID != first.BuildID {
		t.Fatalf("redelivery = %d %+v, want 200 duplicate of %s", r.status, again, first.BuildID)
	}

	// A new delivery of the same commit (someone pushed it again) is a new build.
	push.deliveryID = "second-delivery"
	if r := a.deliver(push); r.status != 202 {
		t.Fatalf("second delivery = %d: %s", r.status, r.body)
	}
	if n := len(a.builds(p.ID)); n != 2 {
		t.Fatalf("%d builds, want 2", n)
	}
}

func TestWebhookConcurrentRedeliveriesMakeOneBuild(t *testing.T) {
	t.Parallel()
	a := newAPI(t)
	key, _ := a.newTenant("acme")
	p := a.newHookProject(key, "web", "main")
	push := delivery{projectID: p.ID, event: "push", deliveryID: "same", body: pushBody("refs/heads/main", testSHA), secret: p.Secret}

	const n = 10
	ids := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			r := a.deliver(push)
			var res hookResponse
			if err := json.Unmarshal([]byte(r.body), &res); err != nil || (r.status != 202 && r.status != 200) {
				t.Errorf("delivery %d = %d %s", i, r.status, r.body)
			}
			ids[i] = res.BuildID
		})
	}
	wg.Wait()
	if got := len(a.builds(p.ID)); got != 1 {
		t.Fatalf("%d builds from %d copies of one delivery, want 1", got, n)
	}
	for i, id := range ids {
		if id != ids[0] {
			t.Errorf("delivery %d got build %s, delivery 0 got %s", i, id, ids[0])
		}
	}
}

func TestWebhookValidDeliveriesThatBuildNothing(t *testing.T) {
	t.Parallel()
	a := newAPI(t)
	key, _ := a.newTenant("acme")
	p := a.newHookProject(key, "web", "main")

	cases := map[string]struct {
		event, body, wantStatus string
	}{
		"ping":           {"ping", `{"zen":"Keep it logically awesome.","hook_id":1}`, "pong"},
		"other branch":   {"push", pushBody("refs/heads/feature", testSHA), "ignored"},
		"tag named main": {"push", pushBody("refs/tags/main", testSHA), "ignored"},
		"branch deleted": {"push", `{"ref":"refs/heads/main","after":"` + strings.Repeat("0", 40) + `","deleted":true}`, "ignored"},
		"issues event":   {"issues", `{"action":"opened"}`, "ignored"},
		"odd event name": {"x<script>", `{}`, "ignored"},
	}
	for name, tc := range cases {
		r := a.deliver(delivery{projectID: p.ID, event: tc.event, deliveryID: "d-" + strings.ReplaceAll(name, " ", "-"), body: tc.body, secret: p.Secret})
		var res hookResponse
		mustJSON(t, r.body, &res)
		if r.status != 200 || res.Status != tc.wantStatus {
			t.Errorf("%s = %d %+v, want 200 %s", name, r.status, res, tc.wantStatus)
		}
		if strings.Contains(res.Reason, "<script>") {
			t.Errorf("%s: the reason echoes the event header: %q", name, res.Reason)
		}
	}
	if n := len(a.builds(p.ID)); n != 0 {
		t.Fatalf("%d builds, want 0", n)
	}
}

// Every way of failing authentication gives the same answer, so the endpoint reveals
// neither which project IDs exist nor which have a secret.
func TestWebhookAuthenticationFailuresAllLookTheSame(t *testing.T) {
	t.Parallel()
	a := newAPI(t)
	key, _ := a.newTenant("acme")
	otherKey, _ := a.newTenant("other")
	p := a.newHookProject(key, "web", "main")
	theirs := a.newHookProject(otherKey, "web", "main")
	legacy := a.newHookProject(key, "legacy", "main")
	// A project from before Phase 3 has no secret.
	if err := a.db.Model(&models.Project{}).Where("id = ?", legacy.ID).Update("webhook_secret", nil).Error; err != nil {
		t.Fatal(err)
	}

	body := pushBody("refs/heads/main", testSHA)
	good := git.Sign([]byte(p.Secret), []byte(body))
	cases := map[string]delivery{
		"no signature":           {projectID: p.ID},
		"sha1 signature":         {projectID: p.ID, signature: "sha1=" + strings.Repeat("a", 40)},
		"wrong secret":           {projectID: p.ID, secret: "guess"},
		"other tenant's secret":  {projectID: p.ID, secret: theirs.Secret},
		"signed for another":     {projectID: theirs.ID, signature: good},
		"unknown project":        {projectID: uuid.NewString(), signature: good},
		"malformed project id":   {projectID: "not-a-uuid", signature: good},
		"uppercase project id":   {projectID: strings.ToUpper(p.ID), signature: good},
		"project with no secret": {projectID: legacy.ID, secret: ""},
		"body changed":           {projectID: p.ID, signature: good, body: pushBody("refs/heads/main", strings.Repeat("b", 40))},
	}
	var first string
	for name, d := range cases {
		d.event, d.deliveryID = "push", "d-1"
		if d.body == "" {
			d.body = body
		}
		r := a.deliver(d)
		if r.status != 401 {
			t.Errorf("%s = %d, want 401: %s", name, r.status, r.body)
			continue
		}
		if code := errorCode(t, r.body); code != "invalid_signature" {
			t.Errorf("%s: code = %q, want invalid_signature", name, code)
		}
		normalized := requestIDField.ReplaceAllString(r.body, "")
		if first == "" {
			first = normalized
		} else if normalized != first {
			t.Errorf("%s: body %s differs from %s", name, normalized, first)
		}
		if r.header.Get("WWW-Authenticate") != "" {
			t.Errorf("%s: a webhook 401 must not ask for a Bearer token", name)
		}
	}
	for _, id := range []string{p.ID, theirs.ID, legacy.ID} {
		if n := len(a.builds(id)); n != 0 {
			t.Errorf("project %s has %d builds after failed deliveries", id, n)
		}
	}
}

func TestWebhookRequestShape(t *testing.T) {
	t.Parallel()
	a := newAPI(t)
	key, _ := a.newTenant("acme")
	p := a.newHookProject(key, "web", "main")
	body := pushBody("refs/heads/main", testSHA)

	cases := map[string]struct {
		d          delivery
		wantStatus int
	}{
		"form encoded":       {delivery{contentType: "application/x-www-form-urlencoded", body: "payload=" + body}, 415},
		"bad delivery id":    {delivery{deliveryID: "../../x"}, 400},
		"not a push payload": {delivery{body: `{"zen":"hi"}`}, 400},
		"after not a sha":    {delivery{body: pushBody("refs/heads/main", "--upload-pack=touch /tmp/x")}, 400},
	}
	for name, tc := range cases {
		d := tc.d
		d.projectID, d.event, d.secret = p.ID, "push", p.Secret
		if d.body == "" {
			d.body = body
		}
		if d.deliveryID == "" {
			d.deliveryID = "d-1"
		}
		if r := a.deliver(d); r.status != tc.wantStatus {
			t.Errorf("%s = %d, want %d: %s", name, r.status, tc.wantStatus, r.body)
		}
	}

	// Missing delivery ID: signed and otherwise fine, still refused.
	r := a.deliver(delivery{projectID: p.ID, event: "push", body: body, secret: p.Secret})
	if r.status != 400 {
		t.Errorf("no delivery id = %d, want 400", r.status)
	}

	big := `{"ref":"refs/heads/main","pad":"` + strings.Repeat("x", maxWebhookBytes) + `"}`
	if r := a.deliver(delivery{projectID: p.ID, event: "push", deliveryID: "d-2", body: big, signature: "sha256=" + strings.Repeat("0", 64)}); r.status != 413 {
		t.Errorf("a body over 25 MiB = %d, want 413", r.status)
	}
	if n := len(a.builds(p.ID)); n != 0 {
		t.Fatalf("%d builds, want 0", n)
	}
}
