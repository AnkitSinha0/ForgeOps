package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AnkitSinha0/forgeops/internal/builder"
	"github.com/AnkitSinha0/forgeops/internal/git"
	"github.com/AnkitSinha0/forgeops/internal/models"
	"github.com/AnkitSinha0/forgeops/internal/repositories"
	"github.com/AnkitSinha0/forgeops/internal/testdb"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// fakeCloner stands in for git.Cloner: it writes files, or fails, without a network.
type fakeCloner struct {
	files map[string]string
	err   error
	saw   string // the workspace it was given
}

func (f *fakeCloner) Clone(_ context.Context, _, _, _, workspace string) (string, error) {
	f.saw = workspace
	if f.err != nil {
		return "", f.err
	}
	src := filepath.Join(workspace, "src")
	if err := os.MkdirAll(src, 0o700); err != nil {
		return "", err
	}
	for name, content := range f.files {
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o644); err != nil {
			return "", err
		}
	}
	return src, nil
}

type fixture struct {
	db      *gorm.DB
	builds  repositories.BuildRepository
	project *models.Project
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	db := testdb.New(t)
	ctx := context.Background()
	tn := &models.Tenant{Name: "Acme", Slug: "acme"}
	if err := repositories.NewTenantRepository(db).Create(ctx, tn); err != nil {
		t.Fatal(err)
	}
	p := &models.Project{TenantID: tn.ID, Name: "web", RepoURL: "https://github.com/acme/web", Branch: "main"}
	if err := repositories.NewProjectRepository(db).Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	return fixture{db: db, builds: repositories.NewBuildRepository(db), project: p}
}

func (f fixture) queue(t *testing.T) *models.Build {
	t.Helper()
	b := &models.Build{TenantID: f.project.TenantID, ProjectID: f.project.ID, CommitSHA: strings.Repeat("c", 40), Branch: "main"}
	if err := f.builds.Create(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	return b
}

// fakeBell counts rings and never blocks.
type fakeBell struct {
	mu    sync.Mutex
	rings int
}

func (b *fakeBell) Ring(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rings++
	return nil
}

func (b *fakeBell) Wait(ctx context.Context, d time.Duration) (bool, error) {
	return false, nil
}

func (b *fakeBell) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rings
}

func (f fixture) worker(t *testing.T, c Cloner) (*Worker, string) {
	t.Helper()
	w, dir, _ := f.workerWith(t, c, Options{})
	return w, dir
}

// fakeImages stands in for builder.Builder: it returns ref, or fails with err.
type fakeImages struct {
	ref string
	err error
	got builder.Job
}

func (f *fakeImages) Build(_ context.Context, job builder.Job) (string, error) {
	f.got = job
	if f.err != nil {
		return "", f.err
	}
	return f.ref, nil
}

const testImage = "registry:5000/t/p@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func (f fixture) workerWith(t *testing.T, c Cloner, opt Options) (*Worker, string, *fakeBell) {
	t.Helper()
	w, dir, bell, _ := f.workerWithImages(t, c, &fakeImages{ref: testImage}, opt)
	return w, dir, bell
}

func (f fixture) workerWithImages(t *testing.T, c Cloner, images *fakeImages, opt Options) (*Worker, string, *fakeBell, *fakeImages) {
	t.Helper()
	opt.Workspace = t.TempDir()
	bell := &fakeBell{}
	return New(f.builds, repositories.NewProjectRepository(f.db), c, images, bell, opt, zap.NewNop()), opt.Workspace, bell, images
}

func (f fixture) reload(t *testing.T, id uuid.UUID) *models.Build {
	t.Helper()
	b, err := f.builds.FindByID(context.Background(), f.project.TenantID, id)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRunOneClonesDetectsAndCleansUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.queue(t)
	c := &fakeCloner{files: map[string]string{"package.json": `{"scripts":{"build":"x"}}`, "pnpm-lock.yaml": ""}}
	w, _, _, images := f.workerWithImages(t, c, &fakeImages{ref: testImage}, Options{})

	did, err := w.RunOne(context.Background())
	if err != nil || !did {
		t.Fatalf("RunOne = %v, %v", did, err)
	}
	got := f.reload(t, b.ID)
	if got.Status != models.BuildSucceeded || got.ImageRef != testImage || got.Error != "" ||
		got.StartedAt == nil || got.FinishedAt == nil {
		t.Fatalf("build after RunOne = %+v", got)
	}
	// The builder got the detected strategy and this build's identity.
	if images.got.Strategy.Framework != git.FrameworkNode || images.got.Strategy.PackageManager != "pnpm" ||
		images.got.BuildID != b.ID || images.got.TenantID != b.TenantID || images.got.ProjectID != b.ProjectID {
		t.Errorf("builder got %+v", images.got)
	}
	if _, err := os.Stat(c.saw); !os.IsNotExist(err) {
		t.Fatalf("workspace %s still exists (err %v)", c.saw, err)
	}

	did, err = w.RunOne(context.Background())
	if err != nil || did {
		t.Fatalf("RunOne on an empty queue = %v, %v; want false, nil", did, err)
	}
}

// A tenant sees an explanation for known failures and nothing more for unknown ones:
// a raw error could name the executor's paths or internal addresses.
func TestRunOneFailureReasons(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		cloner     *fakeCloner
		want       string
		mustNotSay string
	}{
		"branch moved":    {&fakeCloner{err: git.ErrBranchMoved}, git.ErrBranchMoved.Error(), ""},
		"internal target": {&fakeCloner{err: errors.Join(git.ErrForbiddenAddress, errors.New("dial 10.1.2.3"))}, git.ErrForbiddenAddress.Error(), "10.1.2.3"},
		"unknown error":   {&fakeCloner{err: errors.New("open /var/lib/forgeops/x: permission denied")}, "the clone failed", "/var/lib"},
		"no framework":    {&fakeCloner{files: map[string]string{"README.md": "hi"}}, git.ErrNoFramework.Error(), ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			b := f.queue(t)
			w, _ := f.worker(t, tc.cloner)
			if _, err := w.RunOne(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := f.reload(t, b.ID)
			if got.Status != models.BuildFailed || got.Error != tc.want {
				t.Fatalf("build = %s %q, want failed %q", got.Status, got.Error, tc.want)
			}
			if tc.mustNotSay != "" && strings.Contains(got.Error, tc.mustNotSay) {
				t.Fatalf("reason leaks %q: %q", tc.mustNotSay, got.Error)
			}
		})
	}
}

// Many executors claiming at once: every build is claimed exactly once.
func TestClaimNextQueuedNeverHandsOutABuildTwice(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const builds, claimers = 6, 12
	for range builds {
		f.queue(t)
	}
	var mu sync.Mutex
	claimed := map[uuid.UUID]int{}
	var wg sync.WaitGroup
	for range claimers {
		wg.Go(func() {
			for {
				b, err := f.builds.ClaimNextQueued(context.Background())
				if errors.Is(err, repositories.ErrNotFound) {
					return
				}
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				claimed[b.ID]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(claimed) != builds {
		t.Fatalf("%d builds claimed, want %d", len(claimed), builds)
	}
	for id, n := range claimed {
		if n != 1 {
			t.Errorf("build %s claimed %d times", id, n)
		}
		if got := f.reload(t, id); got.Status != models.BuildBuilding {
			t.Errorf("build %s is %s after its claim, want building", id, got.Status)
		}
	}
}

func TestSweepRemovesOnlyBuildWorkspaces(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	w, dir := f.worker(t, &fakeCloner{})
	stale := filepath.Join(dir, uuid.NewString())
	keep := filepath.Join(dir, "not-a-build")
	upper := filepath.Join(dir, strings.ToUpper(uuid.NewString()))
	for _, d := range []string{filepath.Join(stale, "src"), keep, upper} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.sweep(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale workspace survived: %v", err)
	}
	for _, d := range []string{keep, upper} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s was removed: only canonical build IDs may be", d)
		}
	}
}

// The tenant sees its own build output and the platform's limits; the platform's own
// errors (Docker, the registry) stay generic.
func TestRunOneBuildFailureReasons(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		err        error
		want       string
		mustNotSay string
	}{
		"tenant step failed": {&builder.BuildError{Tail: "npm ERR! missing script", Err: errors.New("exit 1")},
			"the build failed:\nnpm ERR! missing script", ""},
		"time limit":   {builder.ErrTimeout, builder.ErrTimeout.Error(), ""},
		"memory limit": {builder.ErrOutOfMemory, builder.ErrOutOfMemory.Error(), ""},
		"disk limit":   {builder.ErrDiskLimit, builder.ErrDiskLimit.Error(), ""},
		"docker down": {errors.New("Cannot connect to the Docker daemon at unix:///var/run/docker.sock"),
			"internal error: the build could not run", "docker.sock"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			b := f.queue(t)
			c := &fakeCloner{files: map[string]string{"go.mod": "module x\n"}}
			w, _, _, _ := f.workerWithImages(t, c, &fakeImages{err: tc.err}, Options{})
			if _, err := w.RunOne(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := f.reload(t, b.ID)
			if got.Status != models.BuildFailed || got.Error != tc.want {
				t.Fatalf("build = %s %q, want failed %q", got.Status, got.Error, tc.want)
			}
			if tc.mustNotSay != "" && strings.Contains(got.Error, tc.mustNotSay) {
				t.Fatalf("reason leaks %q", tc.mustNotSay)
			}
		})
	}
}

func (f *fakeImages) Sweep(context.Context, builder.LiveFunc) error { return nil }
