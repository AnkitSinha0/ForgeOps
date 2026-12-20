package queue

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// newBell returns a doorbell on a key of its own, against the Redis in
// TEST_REDIS_ADDR (e.g. localhost:6380). Skipped without it.
func newBell(t *testing.T) *Doorbell {
	t.Helper()
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	key := "forgeops:test:doorbell:" + uuid.NewString()
	t.Cleanup(func() {
		_ = rdb.Del(context.Background(), key).Err()
		_ = rdb.Close()
	})
	return &Doorbell{rdb: rdb, key: key}
}

func TestRingWakesAWaiter(t *testing.T) {
	t.Parallel()
	d := newBell(t)
	ctx := context.Background()
	got := make(chan bool, 1)
	go func() {
		rang, err := d.Wait(ctx, 10*time.Second)
		if err != nil {
			t.Error(err)
		}
		got <- rang
	}()
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	if err := d.Ring(ctx); err != nil {
		t.Fatal(err)
	}
	if !<-got {
		t.Fatal("Wait returned without the ring")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the waiter woke %s after the ring", took)
	}
}

// A ring with nobody waiting is kept for the next waiter.
func TestRingBeforeWaitIsNotLost(t *testing.T) {
	t.Parallel()
	d := newBell(t)
	ctx := context.Background()
	if err := d.Ring(ctx); err != nil {
		t.Fatal(err)
	}
	rang, err := d.Wait(ctx, 5*time.Second)
	if err != nil || !rang {
		t.Fatalf("Wait = %v, %v; want true, nil", rang, err)
	}
}

func TestWaitTimesOutAndHonoursCancel(t *testing.T) {
	t.Parallel()
	d := newBell(t)
	start := time.Now()
	rang, err := d.Wait(context.Background(), 1500*time.Millisecond)
	if err != nil || rang {
		t.Fatalf("Wait = %v, %v; want false, nil", rang, err)
	}
	if took := time.Since(start); took < time.Second || took > 4*time.Second {
		t.Errorf("timeout of 1.5s took %s", took)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	start = time.Now()
	rang, _ = d.Wait(ctx, time.Minute)
	if rang {
		t.Fatal("a cancelled Wait reported a ring")
	}
	if took := time.Since(start); took > 7*time.Second {
		t.Errorf("cancel was noticed after %s; want within one block step", took)
	}
}

// The list is bounded, however many builds are queued at once.
func TestRingsAreBounded(t *testing.T) {
	t.Parallel()
	d := newBell(t)
	ctx := context.Background()
	for range maxRings + 50 {
		if err := d.Ring(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := d.rdb.LLen(ctx, d.key).Val(); n != maxRings {
		t.Errorf("list holds %d rings, want %d", n, maxRings)
	}
}
