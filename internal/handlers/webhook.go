package handlers

import (
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/AnkitSinha0/forgeops/internal/git"
	"github.com/AnkitSinha0/forgeops/internal/services"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// maxWebhookBytes is GitHub's own cap on a webhook payload (25 MB): GitHub doesn't
// deliver anything larger, so a bigger body isn't from GitHub. The body has to be read
// whole before the signature can be checked, which is why the bound matters: until
// then, the sender is anyone on the internet.
const maxWebhookBytes = 25 << 20

type webhookView struct {
	Status  string `json:"status"`
	BuildID string `json:"build_id,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// githubWebhook receives deliveries for one project. Answers, which GitHub shows in
// the hook's delivery log:
//   - 202 queued: a new build. 200 duplicate: a redelivery of a push already queued.
//   - 200 pong / ignored: valid, but nothing to build.
//   - 401: anything that fails the signature check, unknown project included.
//   - 400 / 413 / 415: a signed delivery ForgeOps can't read, or a body that can't be
//     a GitHub delivery at all.
func (h *handler) githubWebhook(w http.ResponseWriter, r *http.Request) {
	// GitHub hooks can be set to send form-encoded bodies. Only JSON is accepted, so
	// the signed bytes are always the JSON that gets parsed.
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeProblem(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type",
			"set the GitHub webhook's content type to application/json")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeProblem(w, r, http.StatusRequestEntityTooLarge, "body_too_large", "the request body is too large")
			return
		}
		h.fail(w, r, err)
		return
	}

	res, err := h.webhooks.Receive(r.Context(), services.Delivery{
		ProjectID:  chi.URLParam(r, "projectID"),
		Event:      r.Header.Get("X-GitHub-Event"),
		DeliveryID: r.Header.Get("X-GitHub-Delivery"),
		Signature:  r.Header.Get(git.SignatureHeader),
		Body:       body,
	})
	if errors.Is(err, services.ErrUnauthenticated) {
		// Not fail(): its 401 asks for an API key, which isn't what's wrong here.
		writeProblem(w, r, http.StatusUnauthorized, "invalid_signature", "the webhook signature is missing or does not match")
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}

	v := webhookView{Status: string(res.Outcome), Reason: res.Reason}
	if res.BuildID != uuid.Nil {
		v.BuildID = res.BuildID.String()
	}
	status := http.StatusOK
	if res.Outcome == services.WebhookQueued {
		status = http.StatusAccepted
	}
	writeJSON(w, status, v)
}
