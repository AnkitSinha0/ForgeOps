// Package builder turns a checked-out commit into an image in the registry.
//
// Each build gets a BuildKit daemon of its own: a rootless moby/buildkit container,
// created for this build with its own memory, CPU and process limits, on the build
// network, and removed when the build ends. The executor drives it with the BuildKit
// Go client over `buildctl dial-stdio` run through the Docker API, so the daemon
// publishes no port and nothing on any network can reach its API.
//
// Why one daemon per build and not one shared daemon: the limits are the container's
// cgroup, so they apply to this build alone; a build that crashes or exhausts its
// daemon takes nothing else down; and one tenant's build steps never share a daemon,
// a cache or a process namespace with another tenant's. The cost is a daemon start
// per build (about a second) and no warm local cache, which the per-project registry
// cache replaces.
package builder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/cli/cli/config/types"
	bk "github.com/moby/buildkit/client"
	"github.com/moby/buildkit/exporter/containerimage/exptypes"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/auth/authprovider"
	"github.com/moby/moby/api/pkg/stdcopy"
	mobytypes "github.com/moby/moby/api/types"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/tonistiigi/fsutil"
	"go.uber.org/zap"

	"github.com/AnkitSinha0/forgeops/internal/git"
	"github.com/google/uuid"
)

// Config is how builds run. Zero values take the defaults in withDefaults.
type Config struct {
	// DaemonImage is the rootless BuildKit image, pinned.
	DaemonImage string
	// Network is the Docker network build daemons join. It must reach the registry
	// and the internet, and nothing else the platform runs (see DECISIONS.md: the
	// daemon's network is also every RUN step's network).
	Network string
	// Registry is the registry host as build daemons see it, e.g. "registry:5000".
	Registry         string
	RegistryUser     string
	RegistryPassword string
	// RegistryInsecure: the registry speaks plain HTTP (dev only; the build network
	// is private, and production puts TLS in front of it).
	RegistryInsecure bool
	// Limits for one build: its daemon and every step it runs share them.
	MemoryBytes int64
	NanoCPUs    int64
	Pids        int64
	Timeout     time.Duration
	// DiskBytes bounds what one build may write (its daemon's BuildKit state, which
	// holds every layer the build makes). DiskCheckEvery is how often it is measured.
	DiskBytes      int64
	DiskCheckEvery time.Duration
}

const (
	DefaultDaemonImage    = "moby/buildkit:v0.35.2-rootless"
	DefaultNetwork        = "forgeops-build"
	defaultMemory         = 2 << 30 // 2 GiB
	defaultNanoCPUs       = 2e9     // 2 CPUs
	defaultPids           = 2048
	defaultTimeout        = 15 * time.Minute
	defaultDisk           = 10 << 30 // 10 GiB
	defaultDiskCheckEvery = 5 * time.Second
	// daemonReadyTimeout bounds how long a fresh daemon may take to answer.
	daemonReadyTimeout = 30 * time.Second
	// logTail is how many lines of build output are kept for a failure reason.
	logTail = 30
)

func (c Config) withDefaults() Config {
	if c.DaemonImage == "" {
		c.DaemonImage = DefaultDaemonImage
	}
	if c.Network == "" {
		c.Network = DefaultNetwork
	}
	if c.MemoryBytes <= 0 {
		c.MemoryBytes = defaultMemory
	}
	if c.NanoCPUs <= 0 {
		c.NanoCPUs = defaultNanoCPUs
	}
	if c.Pids <= 0 {
		c.Pids = defaultPids
	}
	if c.Timeout <= 0 {
		c.Timeout = defaultTimeout
	}
	if c.DiskBytes <= 0 {
		c.DiskBytes = defaultDisk
	}
	if c.DiskCheckEvery <= 0 {
		c.DiskCheckEvery = defaultDiskCheckEvery
	}
	return c
}

// Job is one build.
type Job struct {
	BuildID   uuid.UUID
	TenantID  uuid.UUID
	ProjectID uuid.UUID
	// Attempt is the lease's attempt number; it labels the daemon (see Sweep).
	Attempt int
	// Src is the checkout; Work is a directory the builder may write to (the
	// generated Dockerfile goes there, outside the checkout).
	Src, Work string
	Strategy  git.Strategy
}

// Failures a tenant can be told about. Anything else is the platform's problem.
var (
	ErrTimeout     = errors.New("the build took longer than its time limit")
	ErrOutOfMemory = errors.New("the build ran out of memory")
	ErrDiskLimit   = errors.New("the build wrote more than its disk limit")
)

// BuildError is a build that ran and failed in the tenant's own steps. Tail is the
// end of the build output, which the tenant wrote.
// Err is BuildKit's own error, for the executor's log; it is not shown to the tenant.
type BuildError struct {
	Tail string
	Err  error
}

func (e *BuildError) Error() string { return "the build failed:\n" + e.Tail }
func (e *BuildError) Unwrap() error { return e.Err }

// Docker is the part of the Docker client the builder uses.
type Docker interface {
	ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerStart(ctx context.Context, id string, options client.ContainerStartOptions) (client.ContainerStartResult, error)
	ContainerInspect(ctx context.Context, id string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ContainerRemove(ctx context.Context, id string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error)
	ExecCreate(ctx context.Context, id string, options client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(ctx context.Context, id string, options client.ExecAttachOptions) (client.ExecAttachResult, error)
	ImageInspect(ctx context.Context, image string, opts ...client.ImageInspectOption) (client.ImageInspectResult, error)
	ImagePull(ctx context.Context, ref string, options client.ImagePullOptions) (client.ImagePullResponse, error)
	NetworkInspect(ctx context.Context, network string, options client.NetworkInspectOptions) (client.NetworkInspectResult, error)
}

// Prepare checks what every build needs before the executor takes any: the build
// network exists, the daemon image is present (pulled if not, so the first build
// doesn't pay for it inside its time limit), and no daemon from a crashed run is
// left over.
func (b *Builder) Prepare(ctx context.Context) error {
	if _, err := b.docker.NetworkInspect(ctx, b.cfg.Network, client.NetworkInspectOptions{}); err != nil {
		return fmt.Errorf("build network %q: %w (start it with docker compose up -d registry)", b.cfg.Network, err)
	}
	if _, err := b.docker.ImageInspect(ctx, b.cfg.DaemonImage); err != nil {
		b.log.Info("pulling the build daemon image", zap.String("image", b.cfg.DaemonImage))
		pull, err := b.docker.ImagePull(ctx, b.cfg.DaemonImage, client.ImagePullOptions{})
		if err != nil {
			return fmt.Errorf("pulling %s: %w", b.cfg.DaemonImage, err)
		}
		defer pull.Close()
		if err := pull.Wait(ctx); err != nil {
			return fmt.Errorf("pulling %s: %w", b.cfg.DaemonImage, err)
		}
	}
	return nil
}

var _ Docker = (*client.Client)(nil)

type Builder struct {
	docker Docker
	cfg    Config
	log    *zap.Logger
}

func New(docker Docker, cfg Config, log *zap.Logger) *Builder {
	return &Builder{docker: docker, cfg: cfg.withDefaults(), log: log}
}

// Labels mark the containers this package creates, so Sweep only ever looks at its
// own, and say which build attempt each one belongs to.
const (
	labelRole    = "forgeops.role"
	roleDaemon   = "build-daemon"
	labelBuildID = "forgeops.build-id"
	labelAttempt = "forgeops.attempt"
)

// Build runs one build to completion and returns the image reference, pinned by
// digest (repository@sha256:...), so what is deployed later is exactly what was built.
func (b *Builder) Build(ctx context.Context, job Job) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, b.cfg.Timeout)
	defer cancel()

	dockerfile, err := Dockerfile(job.Strategy, PatchWeek(time.Now()))
	if err != nil {
		return "", err
	}
	dfDir := filepath.Join(job.Work, "dockerfile")
	if err := os.MkdirAll(dfDir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dfDir, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		return "", err
	}

	id, err := b.startDaemon(ctx, job.BuildID, job.Attempt)
	if err != nil {
		return "", fmt.Errorf("starting the build daemon: %w", err)
	}
	defer b.removeDaemon(id)

	// The disk watchdog stops the solve when the build's state grows past DiskBytes.
	solveCtx, stopSolve := context.WithCancel(ctx)
	defer stopSolve()
	var overDisk atomic.Bool
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		b.watchDisk(solveCtx, id, func() { overDisk.Store(true); stopSolve() })
	}()
	ref, err := b.solve(solveCtx, id, job, dfDir)
	stopSolve()
	<-watched

	// Classify: the disk limit, the deadline, the memory limit, then the tenant's own
	// failure. A build that went over its disk limit fails even if the solve finished
	// first: the limit is the rule, not a race.
	if overDisk.Load() {
		return "", ErrDiskLimit
	}
	if err == nil {
		return ref, nil
	}
	if timedOut(ctx, err) {
		return "", ErrTimeout
	}
	if b.oomKilled(id) {
		return "", ErrOutOfMemory
	}
	return "", err
}

func (b *Builder) startDaemon(ctx context.Context, buildID uuid.UUID, attempt int) (string, error) {
	memory := b.cfg.MemoryBytes
	pids := b.cfg.Pids
	// The attempt is part of the name: a build that is retried after its executor
	// died gets a new daemon even if the old one hasn't been swept yet.
	created, err := b.docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: fmt.Sprintf("forgeops-build-%s-%d", buildID, attempt),
		Config: &container.Config{
			Image: b.cfg.DaemonImage,
			// The container gets exactly this environment and nothing from the
			// executor's: Docker never passes the caller's variables through, and none
			// are added here. SECRETS_KEYS and DATABASE_DSN live in the executor
			// process only.
			Env: []string{},
			Labels: map[string]string{labelRole: roleDaemon, labelBuildID: buildID.String(),
				labelAttempt: strconv.Itoa(attempt)},
		},
		HostConfig: &container.HostConfig{
			NetworkMode: container.NetworkMode(b.cfg.Network),
			// The three relaxations BuildKit's rootless guide requires for running in a
			// container (docs/rootless.md): runc needs unshare and mount, and the
			// /proc masks must be lifted for the build's own process namespace. The
			// daemon still runs as a non-root user inside a user namespace. Real
			// isolation (gVisor) is Phase 6.
			//
			// `systempaths=unconfined` is a docker CLI flag, not a daemon option: the CLI
			// turns it into empty MaskedPaths and ReadonlyPaths (docker/cli
			// parseSystemPaths), and so does this. The empty, non-nil slices are sent as
			// [] ("mask nothing"); nil would mean "use the defaults".
			SecurityOpt:   []string{"seccomp=unconfined", "apparmor=unconfined"},
			MaskedPaths:   []string{},
			ReadonlyPaths: []string{},
			Resources: container.Resources{
				Memory:     memory,
				MemorySwap: memory, // equal to Memory: no swap on top of the limit
				NanoCPUs:   b.cfg.NanoCPUs,
				PidsLimit:  &pids,
			},
		},
	})
	if err != nil {
		return "", err
	}
	if _, err := b.docker.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		b.removeDaemon(created.ID)
		return "", err
	}
	return created.ID, nil
}

// removeDaemon force-removes the daemon (killing it if it still runs), and its
// volumes. It uses its own context: it must run even when the build's context has
// expired.
//
// RemoveVolumes matters: the BuildKit image declares a VOLUME for its state
// (/home/user/.local/share/buildkit), so Docker gives every daemon an anonymous volume
// holding every layer the build wrote. Without it, each build's data stayed on the
// shared disk for good (Phase 4 audit, H1: one probe build left 3.2 GB behind).
func (b *Builder) removeDaemon(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := b.docker.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
		b.log.Error("removing build daemon", zap.String("container", id), zap.Error(err))
	}
}

func (b *Builder) oomKilled(id string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := b.docker.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil || res.Container.State == nil {
		return false
	}
	return res.Container.State.OOMKilled
}

// LiveFunc reports whether a build attempt is still running somewhere: its row is
// building, on that attempt.
type LiveFunc func(ctx context.Context, buildID uuid.UUID, attempt int) (bool, error)

// Sweep removes build daemons whose attempt is over: left by an executor that crashed,
// or by an attempt the reaper has since handed back. A daemon of an attempt that is
// still live is kept, even if this executor didn't start it: several executors may
// share one Docker host, and one starting up must not kill another's builds. So the
// decision comes from the database, never from "this executor doesn't know it".
func (b *Builder) Sweep(ctx context.Context, live LiveFunc) error {
	list, err := b.docker.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", labelRole+"="+roleDaemon),
	})
	if err != nil {
		return err
	}
	for _, c := range list.Items {
		id, idErr := uuid.Parse(c.Labels[labelBuildID])
		attempt, attErr := strconv.Atoi(c.Labels[labelAttempt])
		if idErr == nil && attErr == nil {
			ok, err := live(ctx, id, attempt)
			if err != nil {
				return err // can't tell: keep everything until the next sweep
			}
			if ok {
				continue
			}
		}
		b.log.Info("removing a build daemon whose attempt is over", zap.String("container", c.ID),
			zap.String("build_id", c.Labels[labelBuildID]), zap.String("attempt", c.Labels[labelAttempt]))
		b.removeDaemon(c.ID)
	}
	return nil
}

func (b *Builder) solve(ctx context.Context, daemonID string, job Job, dfDir string) (string, error) {
	c, err := bk.New(ctx, "docker-container://"+daemonID, bk.WithContextDialer(b.dialer(daemonID)))
	if err != nil {
		return "", err
	}
	defer c.Close()
	if err := waitReady(ctx, c); err != nil {
		return "", fmt.Errorf("the build daemon did not start: %w", err)
	}

	contextFS, err := fsutil.NewFS(job.Src)
	if err != nil {
		return "", err
	}
	dockerfileFS, err := fsutil.NewFS(dfDir)
	if err != nil {
		return "", err
	}

	repo := b.cfg.Registry + "/" + job.TenantID.String() + "/" + job.ProjectID.String()
	insecure := fmt.Sprint(b.cfg.RegistryInsecure)
	// The cache is per project: only this project's own builds read or write it, so
	// one tenant's cache entries can never land in another tenant's image.
	cacheRef := repo + "/cache:buildcache"
	cache := []bk.CacheOptionsEntry{{Type: "registry", Attrs: map[string]string{"ref": cacheRef, "registry.insecure": insecure}}}

	tail := newTail(logTail)
	status := make(chan *bk.SolveStatus)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for s := range status {
			for _, l := range s.Logs {
				tail.Write(l.Data)
			}
		}
	}()

	res, err := c.Solve(ctx, nil, bk.SolveOpt{
		Frontend: "dockerfile.v0",
		// Never nil: Solve clones this map and copies the cache options into the
		// clone (client/solve.go), and a clone of nil is nil, which panics.
		FrontendAttrs: map[string]string{"filename": "Dockerfile"},
		LocalMounts:   map[string]fsutil.FS{"context": contextFS, "dockerfile": dockerfileFS},
		Exports: []bk.ExportEntry{{
			Type: bk.ExporterImage,
			Attrs: map[string]string{
				"name":              repo + ":" + job.BuildID.String(),
				"push":              "true",
				"registry.insecure": insecure,
			},
		}},
		CacheImports: cache,
		CacheExports: []bk.CacheOptionsEntry{{Type: "registry", Attrs: map[string]string{
			"ref": cacheRef, "mode": "max", "registry.insecure": insecure}}},
		// Credentials stay in this process: the daemon asks for them over the
		// session when it talks to the registry, and never stores them where a build
		// step could read them.
		Session: []session.Attachable{authprovider.NewDockerAuthProvider(authprovider.DockerAuthProviderConfig{
			AuthConfigProvider: b.registryAuth,
		})},
	}, status)
	<-done
	if err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return "", &BuildError{Tail: tail.String(), Err: err}
	}
	return imageRef(repo, res.ExporterResponse[exptypes.ExporterImageDigestKey])
}

// registryAuth answers the daemon's credential requests, for the platform registry only.
func (b *Builder) registryAuth(_ context.Context, host string, _ []string, _ authprovider.ExpireCachedAuthCheck) (types.AuthConfig, error) {
	if host != b.cfg.Registry {
		return types.AuthConfig{}, nil
	}
	return types.AuthConfig{Username: b.cfg.RegistryUser, Password: b.cfg.RegistryPassword, ServerAddress: host}, nil
}

func waitReady(ctx context.Context, c *bk.Client) error {
	ctx, cancel := context.WithTimeout(ctx, daemonReadyTimeout)
	defer cancel()
	for {
		_, err := c.ListWorkers(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// dialer opens a connection to the daemon by running `buildctl dial-stdio` in its
// container: the same thing BuildKit's docker-container:// helper does through the
// docker CLI, here through the Docker API so the executor needs no CLI.
func (b *Builder) dialer(daemonID string) func(context.Context, string) (net.Conn, error) {
	return func(ctx context.Context, _ string) (net.Conn, error) {
		ex, err := b.docker.ExecCreate(ctx, daemonID, client.ExecCreateOptions{
			Cmd:         []string{"buildctl", "dial-stdio"},
			AttachStdin: true, AttachStdout: true, AttachStderr: true,
		})
		if err != nil {
			return nil, err
		}
		att, err := b.docker.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
		if err != nil {
			return nil, err
		}
		return newExecConn(att.HijackedResponse), nil
	}
}

// execConn is a net.Conn over an exec's stdin and stdout. Without a TTY, Docker
// multiplexes stdout and stderr into one stream with frame headers; reads go through
// stdcopy to take stdout back out. Writes go to stdin as they are.
type execConn struct {
	net.Conn // the hijacked connection: Write, Close, addresses and deadlines
	r        *io.PipeReader
	stderr   *bytes.Buffer
}

func newExecConn(h client.HijackedResponse) *execConn {
	pr, pw := io.Pipe()
	c := &execConn{Conn: h.Conn, r: pr, stderr: &bytes.Buffer{}}
	mt, _ := h.MediaType()
	go func() {
		var err error
		if mt == string(mobytypes.MediaTypeRawStream) {
			_, err = io.Copy(pw, h.Reader)
		} else {
			_, err = stdcopy.StdCopy(pw, c.stderr, h.Reader)
		}
		if err == nil {
			err = io.EOF
		}
		pw.CloseWithError(err)
	}()
	return c
}

func (c *execConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func (c *execConn) Close() error {
	_ = c.r.Close()
	return c.Conn.Close()
}

// The tail's bounds. The tenant's output becomes the stored failure reason (cut at
// 4096 bytes by the repository, from the start) and a line in the executor's log, so
// it is kept small here and cut from the front: the error is at the end. Before the
// Phase 4 audit (L1) a 50 MB line arrived as a 466,990-byte reason of 'a's.
const (
	maxLineBytes = 512
	maxTailBytes = 3500
	lineCut      = " [line cut]"
	earlierCut   = "[earlier output cut]\n"
)

// tail keeps the last n lines written to it, each at most maxLineBytes.
type tail struct {
	mu    sync.Mutex
	n     int
	lines []string
	part  []byte // the line being written, at most maxLineBytes
	cut   bool   // part lost bytes past maxLineBytes
}

func newTail(n int) *tail { return &tail{n: n} }

func (t *tail) Write(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(p) > 0 {
		chunk, rest, newline := bytes.Cut(p, []byte("\n"))
		room := maxLineBytes - len(t.part)
		if len(chunk) > room {
			chunk, t.cut = chunk[:room], true
		}
		t.part = append(t.part, chunk...)
		if !newline {
			return
		}
		t.lines = append(t.lines, t.line())
		t.part, t.cut = t.part[:0], false
		if len(t.lines) > t.n {
			t.lines = t.lines[1:]
		}
		p = rest
	}
}

// line is the current part as text: a rune cut in half at the byte limit is dropped.
func (t *tail) line() string {
	s := strings.ToValidUTF8(string(t.part), "")
	if t.cut {
		s += lineCut
	}
	return s
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := t.lines
	if len(t.part) > 0 {
		lines = append(lines[:len(lines):len(lines)], t.line())
	}
	out := strings.TrimSpace(strings.Join(lines, "\n"))
	if len(out) > maxTailBytes {
		out = out[len(out)-maxTailBytes:]
		if i := strings.IndexByte(out, '\n'); i >= 0 {
			out = out[i+1:] // start at a whole line
		}
		out = earlierCut + out
	}
	return out
}

// deadlineSlack: how close to the deadline a failure still counts as the deadline.
const deadlineSlack = 2 * time.Second

// timedOut reports whether a failed solve ran out of time. ctx.Err() alone isn't
// enough: gRPC sends the deadline to the daemon, which can cancel the build and
// answer a moment before this process's own timer fires, so the error arrives while
// ctx.Err() is still nil. Seen in TestBuildOverTheTimeLimitIsKilled (1 run in 2).
func timedOut(ctx context.Context, err error) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	dl, ok := ctx.Deadline()
	return ok && time.Until(dl) < deadlineSlack
}

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// imageRef is the reference stored for a pushed image, and later pulled to deploy it.
// The digest comes from the build daemon, the process that also runs the tenant's
// steps, so it is checked to be exactly a sha256 digest (Phase 4 audit, L2): anything
// else would reach the deployer as part of an image reference.
func imageRef(repo, digest string) (string, error) {
	if !digestPattern.MatchString(digest) {
		return "", fmt.Errorf("the build pushed no valid image digest (got %q)", digest)
	}
	return repo + "@" + digest, nil
}

// stateDir is where rootless BuildKit keeps everything a build writes: the image's
// VOLUME, and so the daemon's own anonymous volume.
const stateDir = "/home/user/.local/share/buildkit"

// watchDisk measures the build's state every DiskCheckEvery and calls over once it is
// larger than DiskBytes. Docker can't cap a container's disk use on most hosts (size
// limits need overlay2 on XFS with project quotas), so the executor measures instead.
// The build can overshoot by what it writes in one interval (about 1 GB at the 214 MB/s
// measured in the audit, with the default 5 s), which the limit has to allow for.
func (b *Builder) watchDisk(ctx context.Context, id string, over func()) {
	t := time.NewTicker(b.cfg.DiskCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		used, err := b.diskUsed(ctx, id)
		if err != nil {
			if ctx.Err() == nil {
				b.log.Warn("measuring build disk use", zap.String("container", id), zap.Error(err))
			}
			continue
		}
		if used > b.cfg.DiskBytes {
			b.log.Warn("build over its disk limit", zap.String("container", id),
				zap.Int64("used_bytes", used), zap.Int64("limit_bytes", b.cfg.DiskBytes))
			over()
			return
		}
	}
}

// diskUsed runs du in the daemon's container. As root: a tenant's step could make a
// directory unreadable to the daemon's own user and hide what it wrote inside it.
func (b *Builder) diskUsed(ctx context.Context, id string) (int64, error) {
	ex, err := b.docker.ExecCreate(ctx, id, client.ExecCreateOptions{
		User: "0", Cmd: []string{"du", "-sk", stateDir}, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		return 0, err
	}
	att, err := b.docker.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, err
	}
	defer att.Close()
	stop := context.AfterFunc(ctx, att.Close) // a cancelled build must not wait for du
	defer stop()
	var out bytes.Buffer
	if mt, _ := att.MediaType(); mt == string(mobytypes.MediaTypeRawStream) {
		_, err = io.Copy(&out, att.Reader)
	} else {
		_, err = stdcopy.StdCopy(&out, io.Discard, att.Reader)
	}
	if err != nil {
		return 0, err
	}
	// "123456\t/home/user/.local/share/buildkit". du still prints a total when it
	// couldn't read something; as root that doesn't happen.
	fields := strings.Fields(out.String())
	if len(fields) == 0 {
		return 0, fmt.Errorf("du printed nothing")
	}
	kb, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("du printed %q", out.String())
	}
	return kb << 10, nil
}
