package sandbox

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Fake is an in-memory runtime for tests. Commands that contain "fail"
// exit 1; "sleep:" delays; "hang" waits on context.
//
// It implements the same Runtime interface as CLI, but nothing is real: no
// containers, no shell. Instead it records every call in its exported slices
// (Created, Execs, ...) so a test can check afterwards what the episode did,
// for example "was the container torn down?". This is a common testing
// pattern called a "fake": a simple stand-in for something slow or external.
type Fake struct {
	// mu protects the fields below. With -parallel, several goroutines call
	// the Fake at the same time, and Go slices and maps are not safe to modify
	// concurrently without a lock.
	mu         sync.Mutex
	nextID     int
	Created    []string          // "image=containerID" for every Create
	Execs      []string          // "containerID:cmd" for every Exec
	Snapshots  map[string]string // containerID → snapshot tag
	TornDown   []string          // container IDs passed to Teardown
	FailCreate bool              // set true to make Create fail
}

// NewFake returns a ready-to-use Fake. The map must be created with a
// literal (or make) before use; writing to a nil map panics.
func NewFake() *Fake {
	return &Fake{Snapshots: map[string]string{}}
}

// Create hands out IDs fake-1, fake-2, ... and remembers which image each
// came from.
func (f *Fake) Create(ctx context.Context, image string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f.mu.Lock()
	// defer runs Unlock when the function returns, whichever return it takes.
	defer f.mu.Unlock()
	if f.FailCreate {
		return "", fmt.Errorf("create failed for %s", image)
	}
	f.nextID++
	id := fmt.Sprintf("fake-%d", f.nextID)
	f.Created = append(f.Created, image+"="+id)
	return id, nil
}

// Exec pretends to run cmd. The command text is a tiny control language:
//   - contains "hang":   block until the context ends (simulates a stuck
//     command, used to test timeouts)
//   - starts "sleep:5s": wait that long, or until the context ends
//   - contains "fail":   exit code 1
//   - anything else:     exit code 0 with stdout "ok\n"
func (f *Fake) Exec(ctx context.Context, containerID, cmd string) (ExecResult, error) {
	start := time.Now()
	// Lock only around the shared slice, not around the sleeping below, so
	// parallel episodes don't wait on each other.
	f.mu.Lock()
	f.Execs = append(f.Execs, containerID+":"+cmd)
	f.mu.Unlock()

	switch {
	case strings.Contains(cmd, "hang"):
		// ctx.Done() is a channel that closes when the context ends. Receiving
		// from it (<-) blocks until then.
		<-ctx.Done()
		return ExecResult{
			Cmd:        cmd,
			ExitCode:   -1,
			TimedOut:   ctx.Err() == context.DeadlineExceeded,
			Stderr:     ctx.Err().Error(),
			DurationMS: time.Since(start).Milliseconds(),
		}, nil
	case strings.HasPrefix(cmd, "sleep:"):
		n := strings.TrimPrefix(cmd, "sleep:")
		d, err := time.ParseDuration(n)
		if err != nil {
			d = 10 * time.Millisecond
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		// select waits on several channels and runs whichever is ready first:
		// either the context ends (timeout) or the timer fires (sleep done).
		select {
		case <-ctx.Done():
			return ExecResult{
				Cmd:        cmd,
				ExitCode:   -1,
				TimedOut:   ctx.Err() == context.DeadlineExceeded,
				Stderr:     ctx.Err().Error(),
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		case <-timer.C:
		}
	}

	exit := 0
	if strings.Contains(cmd, "fail") {
		exit = 1
	}
	return ExecResult{
		Cmd:        cmd,
		Stdout:     "ok\n",
		ExitCode:   exit,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// Snapshot records the tag instead of committing an image.
func (f *Fake) Snapshot(ctx context.Context, containerID, tag string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Snapshots[containerID] = tag
	return nil
}

// Teardown records the ID instead of removing a container.
func (f *Fake) Teardown(ctx context.Context, containerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.TornDown = append(f.TornDown, containerID)
	return nil
}
