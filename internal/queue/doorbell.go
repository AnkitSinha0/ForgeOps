// Package queue tells executors that a build is waiting.
//
// It is a doorbell, not a job queue: the job is the build row in Postgres, which is
// created as queued before the bell rings, and the executor decides which build to
// run by claiming from Postgres (repositories.BuildRepository.ClaimNextQueued, which
// serves tenants in turn). So Redis never holds anything that can be lost:
//
//   - a ring that is lost (Redis down, the process dies right after the insert) only
//     delays a build until the executor's fallback poll;
//   - an extra ring costs one claim that finds nothing.
//
// That is why a plain list with BLPOP is enough here, where a job queue would need
// Streams with acks and XAUTOCLAIM (DECISIONS.md 2026-11-26 and 2026-12-21).
package queue

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// Key is the Redis list the bell rings on.
const Key = "forgeops:builds:doorbell"

// maxRings bounds the list. Each entry wakes one executor once; past this many,
// executors are already draining the whole queue on every wake, so more entries
// would only cost memory.
const maxRings = 1000

// blockStep is the longest single BLPOP. Wait loops in steps so a cancelled context
// is noticed within one step, whatever the Redis client does with a context during a
// blocking command. go-redis sets the read deadline to the block time plus 10 s.
const blockStep = 5 * time.Second

type Doorbell struct {
	rdb *redis.Client
	key string
}

func NewDoorbell(rdb *redis.Client) *Doorbell { return &Doorbell{rdb: rdb, key: Key} }

// Ring wakes one waiting executor (or the next one to wait).
func (d *Doorbell) Ring(ctx context.Context) error {
	_, err := d.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.LPush(ctx, d.key, "1")
		p.LTrim(ctx, d.key, 0, maxRings-1)
		return nil
	})
	return err
}

// Wait blocks until the bell rings, ctx ends, or timeout passes. It reports whether
// the bell rang. A Redis error is returned at once; the caller then waits out its
// own fallback interval, so Redis being down slows builds but never stops them.
func (d *Doorbell) Wait(ctx context.Context, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for ctx.Err() == nil {
		left := time.Until(deadline)
		if left <= 0 {
			return false, nil
		}
		step := min(left, blockStep)
		// go-redis sends BLPOP's timeout in whole seconds (formatSec) and turns anything
		// under one second into 1 with a log line; ask for the 1 s directly. (0 would
		// mean "block forever" to Redis.)
		step = max(step, time.Second)
		_, err := d.rdb.BLPop(ctx, step, d.key).Result()
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, redis.Nil): // timed out with no ring
			continue
		case ctx.Err() != nil:
			return false, nil
		default:
			return false, err
		}
	}
	return false, nil
}
