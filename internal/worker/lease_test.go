package worker

import (
	"context"
	"testing"
	"time"

	"github.com/AnkitSinha0/forgeops/internal/models"
)

// blockingCloner signals that a build started, then holds it until its context ends.
type blockingCloner struct{ started chan struct{} }

func (c *blockingCloner) Clone(ctx context.Context, _, _, _, _ string) (string, error) {
	close(c.started)
	<-ctx.Done()
	return "", ctx.Err()
}

func runInBackground(w *Worker, ctx context.Context) chan error {
	done := make(chan error, 1)
	go func() {
		_, err := w.RunOne(ctx)
		done <- err
	}()
	return done
}

func waitFor(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunOne did not return")
	}
}

// A shutdown mid-build hands the build back to the queue (and rings), instead of
// failing a build that did nothing wrong.
func TestRunOneHandsTheBuildBackOnShutdown(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.queue(t)
	c := &blockingCloner{started: make(chan struct{})}
	w, _, bell := f.workerWith(t, c, Options{})

	ctx, cancel := context.WithCancel(context.Background())
	done := runInBackground(w, ctx)
	<-c.started
	cancel()
	waitFor(t, done)

	got := f.reload(t, b.ID)
	if got.Status != models.BuildQueued || got.Attempts != 1 || got.Error != "" {
		t.Fatalf("after shutdown: status %s attempts %d error %q; want queued, 1, none", got.Status, got.Attempts, got.Error)
	}
	if bell.count() != 1 {
		t.Errorf("rang %d times, want 1", bell.count())
	}
}

// When the reaper hands the build to someone else, the executor that lost the lease
// stops building and writes nothing.
func TestRunOneStopsWhenItLosesTheLease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.queue(t)
	c := &blockingCloner{started: make(chan struct{})}
	w, _, _ := f.workerWith(t, c, Options{HeartbeatEvery: 20 * time.Millisecond})

	done := runInBackground(w, context.Background())
	<-c.started
	// What the reaper does when this executor's heartbeats stop arriving.
	if _, _, err := f.builds.RequeueStale(context.Background(), time.Now().Add(time.Hour), 3, "lost"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, done) // returns only because the build was cancelled

	got := f.reload(t, b.ID)
	if got.Status != models.BuildQueued || got.Error != "" {
		t.Fatalf("the executor that lost its lease wrote a result: status %s error %q", got.Status, got.Error)
	}
}

// ReapOnce requeues a build whose heartbeat stopped, and rings so it starts at once.
func TestReapOnceRequeuesStaleBuildsAndRings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.queue(t)
	if _, err := f.builds.ClaimNextQueued(context.Background()); err != nil {
		t.Fatal(err)
	}
	w, _, bell := f.workerWith(t, &fakeCloner{}, Options{StaleAfter: time.Millisecond})
	time.Sleep(20 * time.Millisecond)
	w.ReapOnce(context.Background())

	if got := f.reload(t, b.ID); got.Status != models.BuildQueued {
		t.Fatalf("status %s after reaping, want queued", got.Status)
	}
	if bell.count() != 1 {
		t.Errorf("rang %d times, want 1", bell.count())
	}
}
