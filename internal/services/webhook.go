package services

import (
	"context"
	"crypto/rand"
	"errors"
	"regexp"

	"github.com/AnkitSinha0/forgeops/internal/git"
	"github.com/AnkitSinha0/forgeops/internal/models"
	"github.com/AnkitSinha0/forgeops/internal/repositories"
	"github.com/AnkitSinha0/forgeops/internal/secrets"
	"github.com/google/uuid"
)

// Delivery is one webhook request, as the HTTP layer received it.
type Delivery struct {
	ProjectID  string // from the URL, unparsed
	Event      string // X-GitHub-Event
	DeliveryID string // X-GitHub-Delivery
	Signature  string // X-Hub-Signature-256
	Body       []byte // the raw body, exactly as received
}

// WebhookOutcome says what a delivery did.
type WebhookOutcome string

const (
	WebhookPong      WebhookOutcome = "pong"      // GitHub's test delivery
	WebhookQueued    WebhookOutcome = "queued"    // a new build
	WebhookDuplicate WebhookOutcome = "duplicate" // a redelivery of a push already queued
	WebhookIgnored   WebhookOutcome = "ignored"   // a valid delivery that starts nothing
)

type WebhookResult struct {
	Outcome WebhookOutcome
	BuildID uuid.UUID // set for queued and duplicate
	Reason  string    // set for ignored, written for the person reading GitHub's delivery log
}

// WebhookService turns GitHub deliveries into queued builds.
type WebhookService struct {
	projects repositories.ProjectRepository
	builds   repositories.BuildRepository
	keys     *secrets.Keyring
	// decoy is checked against when there is no real secret, so an unknown project
	// costs the same HMAC as a known one.
	decoy []byte
	// notify is told when a new build is queued (the executor's doorbell). Optional.
	notify BuildNotifier
}

// BuildNotifier wakes an executor. It returns nothing: the build row is already
// queued in Postgres, so a failed notification only delays the build until the
// executor's fallback poll, and must never fail the delivery.
type BuildNotifier interface {
	BuildQueued(ctx context.Context)
}

// WithNotifier sets who is told about newly queued builds.
func (s *WebhookService) WithNotifier(n BuildNotifier) *WebhookService {
	s.notify = n
	return s
}

func NewWebhookService(projects repositories.ProjectRepository, builds repositories.BuildRepository, keys *secrets.Keyring) *WebhookService {
	decoy := make([]byte, webhookSecretBytes)
	_, _ = rand.Read(decoy)
	return &WebhookService{projects: projects, builds: builds, keys: keys, decoy: decoy}
}

var (
	deliveryIDPattern = regexp.MustCompile(`^[0-9A-Za-z-]{1,64}$`)
	eventPattern      = regexp.MustCompile(`^[a-z_]{1,40}$`)
)

// Receive handles one delivery. Nothing in it is trusted until the signature checks
// out against the project's own secret. Before that point every failure (no such
// project, malformed ID, no secret yet, wrong signature) is the same
// ErrUnauthenticated, so the endpoint can't be used to find out which project IDs
// exist.
func (s *WebhookService) Receive(ctx context.Context, d Delivery) (WebhookResult, error) {
	project, secret, err := s.lookup(ctx, d.ProjectID)
	if err != nil {
		return WebhookResult{}, err
	}
	if err := git.VerifySignature(secret, d.Body, d.Signature); err != nil || project == nil {
		return WebhookResult{}, ErrUnauthenticated
	}

	switch d.Event {
	case "ping":
		return WebhookResult{Outcome: WebhookPong}, nil
	case "push":
	default:
		reason := "this event type is not handled"
		if eventPattern.MatchString(d.Event) {
			reason = "the " + d.Event + " event is not handled"
		}
		return WebhookResult{Outcome: WebhookIgnored, Reason: reason}, nil
	}

	if !deliveryIDPattern.MatchString(d.DeliveryID) {
		return WebhookResult{}, invalid("X-GitHub-Delivery", "must be the delivery ID GitHub sends")
	}
	push, err := git.ParsePush(d.Body)
	if err != nil {
		return WebhookResult{}, invalid("body", "is not a GitHub push payload")
	}
	// The branch comes from the project, never from the payload. A tag push, a push to
	// another branch and a branch deletion are all valid deliveries that build nothing.
	if push.Ref != "refs/heads/"+project.Branch {
		return WebhookResult{Outcome: WebhookIgnored, Reason: "not a push to the project's branch " + project.Branch}, nil
	}
	if push.Deleted {
		return WebhookResult{Outcome: WebhookIgnored, Reason: "the branch was deleted"}, nil
	}

	deliveryID := d.DeliveryID
	b, created, err := s.builds.CreateForDelivery(ctx, &models.Build{
		TenantID: project.TenantID, ProjectID: project.ID,
		CommitSHA: push.After, Branch: project.Branch, DeliveryID: &deliveryID,
	})
	if err != nil {
		return WebhookResult{}, err
	}
	if !created {
		return WebhookResult{Outcome: WebhookDuplicate, BuildID: b.ID}, nil
	}
	if s.notify != nil {
		s.notify.BuildQueued(ctx)
	}
	return WebhookResult{Outcome: WebhookQueued, BuildID: b.ID}, nil
}

// lookup returns the project and its webhook secret, or nil and the decoy. A database
// failure is returned as itself: it becomes a 500, which GitHub's delivery log shows
// as our fault, rather than a 401 that would read as a wrong secret. GitHub doesn't
// retry either one on its own, so the push waits for a redelivery.
//
// The ID must be canonical, like every other ID in the API (see handlers.parseID).
func (s *WebhookService) lookup(ctx context.Context, rawID string) (*models.Project, []byte, error) {
	id, err := uuid.Parse(rawID)
	if err != nil || id.String() != rawID {
		return nil, s.decoy, nil
	}
	p, err := s.projects.FindForWebhook(ctx, id)
	if errors.Is(err, repositories.ErrNotFound) {
		return nil, s.decoy, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if len(p.WebhookSecret) == 0 {
		return nil, s.decoy, nil
	}
	secret, err := s.keys.Open(p.WebhookSecret, webhookSecretBound(p.TenantID, p.ID))
	if err != nil {
		return nil, s.decoy, nil
	}
	return p, secret, nil
}
