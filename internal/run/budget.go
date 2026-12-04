package run

import (
	"context"
	"errors"
	"time"

	"sandboxctl/internal/sandbox"
)

// budget is the episode's horizon, counted in command time only.
//
// Each command gets a deadline of "whatever time is left", and the time it
// actually took is subtracted afterwards. Time between commands (creating the
// container, waiting for a model to reply) is not charged, so a slow CPU-bound
// model gets the same horizon as a fast one and results stay comparable.
//
// One budget belongs to one episode and is used from one goroutine, so it
// needs no lock.
type budget struct {
	parent    context.Context // cancelled by Ctrl-C
	limited   bool            // false when the task has no timeout
	remaining time.Duration
}

func newBudget(parent context.Context, horizon time.Duration) *budget {
	return &budget{parent: parent, limited: horizon > 0, remaining: horizon}
}

// expired reports whether the horizon has been used up.
func (b *budget) expired() bool {
	return b.limited && b.remaining <= 0
}

// exec runs one command with the time that is left, then charges for it.
func (b *budget) exec(rt sandbox.Runtime, id, cmd string) (sandbox.ExecResult, error) {
	ctx, cancel := b.parent, context.CancelFunc(func() {})
	if b.limited {
		ctx, cancel = context.WithTimeout(b.parent, b.remaining)
	}
	defer cancel()

	start := time.Now()
	result, err := rt.Exec(ctx, id, cmd)
	if b.limited {
		b.remaining -= time.Since(start)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			result.TimedOut = true
			b.remaining = 0
		}
	}
	return result, err
}
