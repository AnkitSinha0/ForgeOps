package builder

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// Regression tests from the Phase 4 security audit (2026-12-23).

// H1: the BuildKit image declares a VOLUME for its state, so every daemon container
// gets an anonymous volume holding every layer the build wrote. Removing the container
// must remove it too, or each build's data stays on the shared disk for good.
func TestDaemonVolumeIsRemovedWithIt(t *testing.T) {
	b, dc := newTestBuilder(t, Config{})
	ctx := context.Background()
	id, err := b.startDaemon(ctx, [16]byte{1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	res, err := dc.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var volumes []string
	for _, m := range res.Container.Mounts {
		if m.Type == "volume" {
			volumes = append(volumes, m.Name)
		}
	}
	if len(volumes) == 0 {
		b.removeDaemon(id)
		t.Fatal("the daemon has no volume; this test would pass without checking anything")
	}
	b.removeDaemon(id)
	for _, v := range volumes {
		if _, err := dc.VolumeInspect(ctx, v, client.VolumeInspectOptions{}); err == nil {
			t.Errorf("volume %s survived its daemon", v)
			_, _ = dc.VolumeRemove(ctx, v, client.VolumeRemoveOptions{Force: true})
		}
	}
}

// H2: a build may not write without bound to the disk every tenant and the platform's
// own database share. Measured before the fix: 3 GB in 14 s, nothing stopped it.
func TestBuildOverTheDiskLimitIsKilled(t *testing.T) {
	b, dc := newTestBuilder(t, Config{DiskBytes: 1 << 30, DiskCheckEvery: 2 * time.Second})
	job := nodeJob(t, `node -e "const fs=require('fs');const b=Buffer.alloc(64<<20,1);const f=fs.openSync('big','w');for(let i=0;i<48;i++)fs.writeSync(f,b)"`)
	start := time.Now()
	_, err := b.Build(context.Background(), job)
	if !errors.Is(err, ErrDiskLimit) {
		t.Fatalf("a build writing 3 GiB with a 1 GiB disk limit: err = %v, want ErrDiskLimit", err)
	}
	t.Logf("stopped after %s", time.Since(start))
	noDaemonLeft(t, dc, job.BuildID)
}

// L1: the stored failure reason must show the end of the output, where the error is,
// and no single line may make it (or the executor's log) huge. Measured before: a
// 50 MB line without a newline reached the executor as 466,990 bytes.
func TestTailKeepsTheEndAndCapsLines(t *testing.T) {
	tl := newTail(logTail)
	tl.Write([]byte(strings.Repeat("a", 466990) + "\n"))
	for i := range 40 {
		tl.Write([]byte("line " + strings.Repeat("x", 200) + "\n"))
		_ = i
	}
	tl.Write([]byte("npm ERR! the real error"))
	got := tl.String()
	if len(got) > 4000 {
		t.Fatalf("tail is %d bytes, want at most 4000", len(got))
	}
	if !strings.HasSuffix(got, "npm ERR! the real error") {
		t.Fatalf("tail does not end with the last line: ...%q", got[max(0, len(got)-80):])
	}
	long := newTail(logTail)
	long.Write([]byte(strings.Repeat("b", 1<<20)))
	if n := len(long.String()); n > 1024 {
		t.Fatalf("one unfinished 1 MiB line is kept as %d bytes", n)
	}
}

// L2: the digest comes from the build daemon, the process that also runs the tenant's
// steps; what is stored for deployment must be exactly repository@sha256:<64 hex>.
func TestImageRefNeedsAFullDigest(t *testing.T) {
	const repo = "registry:5000/t/p"
	good := "sha256:" + strings.Repeat("0a", 32)
	if ref, err := imageRef(repo, good); err != nil || ref != repo+"@"+good {
		t.Fatalf("imageRef(good) = %q, %v", ref, err)
	}
	for _, d := range []string{"", "sha256:", "sha256:abc", "sha256:" + strings.Repeat("0A", 32),
		"sha256:" + strings.Repeat("0a", 32) + "/../../other", "sha256:" + strings.Repeat("0a", 32) + " x"} {
		if ref, err := imageRef(repo, d); err == nil {
			t.Errorf("imageRef accepted digest %q -> %q", d, ref)
		}
	}
}

// H2: a step can't hide what it writes from the watchdog. The files a step writes
// belong to the step's own users, which the daemon's user can't read through a 0700
// directory; the watchdog measures as root so they still count.
func TestBuildCannotHideDiskUseFromTheWatchdog(t *testing.T) {
	b, dc := newTestBuilder(t, Config{DiskBytes: 1 << 30, DiskCheckEvery: 2 * time.Second})
	job := nodeJob(t, `node -e "const fs=require('fs');fs.mkdirSync('h',{mode:0o700});const b=Buffer.alloc(64<<20,1);const f=fs.openSync('h/big','w');for(let i=0;i<48;i++)fs.writeSync(f,b)"`)
	_, err := b.Build(context.Background(), job)
	if !errors.Is(err, ErrDiskLimit) {
		t.Fatalf("3 GiB written inside a 0700 directory with a 1 GiB disk limit: err = %v, want ErrDiskLimit", err)
	}
	noDaemonLeft(t, dc, job.BuildID)
}
