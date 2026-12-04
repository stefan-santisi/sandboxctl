// Package run is the heart of sandboxctl: it runs episodes.
//
// One episode, start to finish (see Episode below):
//
//	create container → setup cmds → step cmds → success_check
//	    → score it (reward) → snapshot container → write summary.json → teardown
//
// Every command along the way is appended to trajectory.jsonl as it happens.
// Pool (at the bottom) runs many episodes at once with a fixed number of
// workers, for -repeat and -parallel.
package run

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sandboxctl/internal/agent"
	"sandboxctl/internal/reward"
	"sandboxctl/internal/sandbox"
	"sandboxctl/internal/task"
	"sandboxctl/internal/trajectory"
)

// Options are the per-run settings that come from command-line flags rather
// than from the task spec.
type Options struct {
	ResultsDir string // where run directories are created (-results)
	ResetFrom  string // start from this snapshot image instead of spec.Image (-reset-from)
	Keep       bool   // skip teardown so the container can be inspected (-keep)
	// Policy drives tasks that have a goal (see internal/agent). It is shared
	// by all episodes, so it must hold no per-episode state.
	Policy agent.Policy
}

// Summary is the one-object result of an episode. It is printed to stdout by
// `sandboxctl run`, saved as summary.json, and read back by `sandboxctl list`.
type Summary struct {
	Task        string  `json:"task"`
	Reward      float64 `json:"reward"`
	DurationMS  int64   `json:"duration_ms"` // wall time, including container create/snapshot
	Trajectory  string  `json:"trajectory"`  // path to trajectory.jsonl
	Snapshot    string  `json:"snapshot,omitempty"`
	ContainerID string  `json:"container_id,omitempty"`
	Image       string  `json:"image"`
	TimedOut    bool    `json:"timed_out,omitempty"`
	Model       string  `json:"model,omitempty"`       // agent policy, e.g. ollama:mistral
	Turns       int     `json:"turns,omitempty"`       // commands the agent ran
	StopReason  string  `json:"stop_reason,omitempty"` // done | max_turns | timeout
	Error       string  `json:"error,omitempty"`       // infrastructure errors only, not task failures
	StartedAt   string  `json:"started_at"`
	FinishedAt  string  `json:"finished_at"`
	RunDir      string  `json:"run_dir"`
}

// Episode runs one task spec in a fresh container and returns its Summary.
//
// A returned error means the *infrastructure* failed (container could not be
// created, podman crashed, disk full). A task that simply fails its
// success_check is NOT an error: it returns reward 0.0 and err == nil.
//
// Even on error, a summary.json is written whenever the run directory exists,
// so `list` can show what went wrong.
func Episode(parent context.Context, rt sandbox.Runtime, spec task.Spec, opt Options) (Summary, error) {
	// Each run gets its own directory, e.g. results/20261025T140300Z-write-hello.
	// The odd-looking layout string is Go's reference time (see list.go).
	started := time.Now().UTC()
	runID := started.Format("20060102T150405Z") + "-" + sanitize(spec.Name)
	runDir := uniqueDir(filepath.Join(opt.ResultsDir, runID))
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return Summary{}, fmt.Errorf("create results dir: %w", err)
	}

	log, err := trajectory.Create(filepath.Join(runDir, "trajectory.jsonl"))
	if err != nil {
		return Summary{}, err
	}
	// defer schedules log.Close() to run when Episode returns, on every path.
	defer log.Close()

	// Start pessimistic: reward is Fail until the success_check proves
	// otherwise. Any early return below therefore reports 0.0.
	summary := Summary{
		Task:       spec.Name,
		Image:      spec.Image,
		Trajectory: log.Path(),
		StartedAt:  started.Format(time.RFC3339),
		RunDir:     runDir,
		Reward:     reward.Fail,
	}

	// The horizon (timeout) is one budget of command time shared by every
	// command in the episode: a slow setup leaves less time for the steps.
	// Only time spent running commands in the container counts; time spent
	// creating the container or waiting for the model to reply does not.
	// See budget.go.
	clock := newBudget(parent, spec.Horizon())

	// -reset-from swaps the starting image for a snapshot from an earlier run.
	image := spec.Image
	if opt.ResetFrom != "" {
		image = opt.ResetFrom
		summary.Image = image
	}

	// Step 1: create the container. If this fails there is nothing to
	// snapshot or tear down, so go straight to writing the summary.
	id, err := rt.Create(parent, image)
	if err != nil {
		summary.Error = err.Error()
		return finish(summary, started, runDir)
	}
	summary.ContainerID = id
	// Register teardown now, so the container is removed however Episode
	// exits from here on. Deferred calls run after the return value is
	// computed, so the snapshot in snapshotAndFinish happens BEFORE teardown.
	// context.Background() is used because ctx may already have expired, and
	// cleanup must still run after a timeout.
	if !opt.Keep {
		defer func() {
			_ = rt.Teardown(context.Background(), id)
		}()
	}

	// Steps 2 and 3: run setup commands, then step commands, in order.
	// An anonymous struct slice is a compact way to loop over both phases with
	// the same code while remembering each phase's name for the log.
	phases := []struct {
		name string
		cmds []string
	}{
		{"setup", spec.Setup},
		{"step", spec.Steps},
	}

	// Note: a command that exits non-zero does NOT stop the episode. Like an
	// agent that makes a mistake and keeps going, the remaining commands still
	// run; only the success_check decides the reward. What does stop it:
	// a logging failure, an infrastructure error, or running out of time.
	timedOut := false
	for _, phase := range phases {
		for _, cmd := range phase.cmds {
			result, execErr := clock.exec(rt, id, cmd)
			result.Phase = phase.name
			// Log first, so even the command that broke things is recorded.
			if appendErr := log.Append(result); appendErr != nil {
				summary.Error = appendErr.Error()
				return finish(summary, started, runDir)
			}
			if execErr != nil {
				summary.Error = execErr.Error()
				return snapshotAndFinish(parent, rt, spec, opt, summary, started, runDir)
			}
			if result.TimedOut || clock.expired() {
				timedOut = true
				break
			}
		}
		// `break` above only leaves the inner loop; this leaves the outer one.
		if timedOut {
			break
		}
	}

	// Step 3b (goal tasks only): the LLM agent picks and runs commands until
	// it says it is done, runs out of turns, or runs out of time. See agent.go.
	if spec.HasGoal() && !timedOut {
		if opt.Policy == nil {
			summary.Error = "task has a goal but no agent policy is configured"
			return snapshotAndFinish(parent, rt, spec, opt, summary, started, runDir)
		}
		summary.Model = opt.Policy.Name()
		stop, agentErr := runAgent(parent, rt, id, spec, opt.Policy, clock, log, &summary)
		summary.StopReason = stop
		if agentErr != nil {
			summary.Error = agentErr.Error()
			return snapshotAndFinish(parent, rt, spec, opt, summary, started, runDir)
		}
		if stop == StopTimeout {
			timedOut = true
		}
	}

	// Step 4: the success_check. It is pre-filled as a "did not run" result
	// (ExitCode -1) for the case where time already ran out (or Ctrl-C).
	check := sandbox.ExecResult{Cmd: spec.SuccessCheck, Phase: "success_check", ExitCode: -1}
	if !timedOut && !clock.expired() && parent.Err() == nil {
		var execErr error
		check, execErr = clock.exec(rt, id, spec.SuccessCheck)
		check.Phase = "success_check"
		if execErr != nil {
			if appendErr := log.Append(check); appendErr != nil {
				summary.Error = appendErr.Error()
				return finish(summary, started, runDir)
			}
			summary.Error = execErr.Error()
			return snapshotAndFinish(parent, rt, spec, opt, summary, started, runDir)
		}
		if check.TimedOut {
			timedOut = true
		}
	} else {
		// Out of time: skip the check but still log a line for it, so the
		// trajectory shows why there is no result.
		timedOut = true
		check.TimedOut = true
		check.Stderr = "episode horizon reached before success_check"
	}
	if err := log.Append(check); err != nil {
		summary.Error = err.Error()
		return finish(summary, started, runDir)
	}

	// Step 5: score it, then snapshot and write the summary.
	summary.Reward = reward.FromExec(check)
	summary.TimedOut = timedOut
	return snapshotAndFinish(parent, rt, spec, opt, summary, started, runDir)
}

// snapshotAndFinish commits the container to an image tagged like
// localhost/sandboxctl-write-hello:20261025T140300Z-write-hello and then
// writes the summary. The snapshot captures the final state of the episode,
// which is useful for debugging and for -reset-from.
func snapshotAndFinish(ctx context.Context, rt sandbox.Runtime, spec task.Spec, opt Options, summary Summary, started time.Time, runDir string) (Summary, error) {
	tag := fmt.Sprintf("localhost/sandboxctl-%s:%s", sanitize(spec.Name), filepath.Base(runDir))
	// After Ctrl-C ctx is already cancelled, and a command given a cancelled
	// context fails immediately. Use a fresh context so the snapshot still
	// happens; interrupted runs are often the ones you most want to inspect.
	snapCtx := ctx
	if ctx.Err() != nil {
		snapCtx = context.Background()
	}
	if err := rt.Snapshot(snapCtx, summary.ContainerID, tag); err != nil {
		// Keep the first error if there already was one; it's the root cause.
		if summary.Error == "" {
			summary.Error = err.Error()
		}
	} else {
		summary.Snapshot = tag
	}
	return finish(summary, started, runDir)
}

// finish stamps the end time, writes summary.json, and turns summary.Error
// into a returned error. Every exit path of Episode ends here.
func finish(summary Summary, started time.Time, runDir string) (Summary, error) {
	finished := time.Now().UTC()
	summary.FinishedAt = finished.Format(time.RFC3339)
	summary.DurationMS = finished.Sub(started).Milliseconds()

	data, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return summary, err
	}
	path := filepath.Join(runDir, "summary.json")
	// 0o644 = owner can read/write, everyone else can read.
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return summary, fmt.Errorf("write summary: %w", err)
	}

	if summary.Error != "" {
		return summary, fmt.Errorf("%s", summary.Error)
	}
	return summary, nil
}

// runSeq counts run directories created by this process. atomic.Uint64 can be
// incremented safely from several goroutines at once without a mutex.
var runSeq atomic.Uint64

// uniqueDir avoids two runs writing into the same directory.
//
// The directory name only has one-second precision, so with -repeat or
// -parallel several episodes of the same task start in the same second and
// would get the same name. The first run of the process gets the plain name
// if it is free; every later one gets a -N suffix from the counter, which is
// unique within this process.
func uniqueDir(base string) string {
	n := runSeq.Add(1)
	if n == 1 {
		if _, err := os.Stat(base); os.IsNotExist(err) {
			return base
		}
	}
	return fmt.Sprintf("%s-%d", base, n)
}

// unsafe matches any run of characters that are not safe in a file name or an
// image tag. regexp.MustCompile panics on a bad pattern, which is fine for a
// constant pattern: it would fail at startup, not at some random later time.
var unsafe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// sanitize turns a task name into something safe for directory names and image
// tags: lowercase, "My Task!" → "my-task", never empty, at most 48 characters.
func sanitize(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = unsafe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		return "task"
	}
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

// Job is one episode waiting to run: a spec plus its options.
type Job struct {
	Spec task.Spec
	Opt  Options
}

// Pool runs all jobs using at most `workers` episodes at the same time, and
// returns results in the same order as jobs (not in finishing order).
//
// This is Go's classic "worker pool" pattern:
//  1. Start `workers` goroutines (lightweight threads). Each loops, taking
//     the next job from a shared channel until the channel is closed.
//  2. The main goroutine sends every job into the channel. An unbuffered
//     channel send waits until some worker is free to receive it, which is
//     what limits how many episodes run at once.
//  3. close(indexed) tells the workers there are no more jobs, so their
//     `for range` loops end.
//  4. wg.Wait() blocks until every worker has called wg.Done().
//
// Each worker writes to its own slot out[item.i], and no two workers share a
// slot, so the results slice needs no lock.
func Pool(parent context.Context, rt sandbox.Runtime, jobs []Job, workers int) []Result {
	if len(jobs) == 0 {
		return nil
	}
	// Clamp workers to the range 1..len(jobs); extra workers would sit idle.
	if workers < 1 {
		workers = 1
	}
	if workers > len(jobs) {
		workers = len(jobs)
	}

	indexed := make(chan indexedJob)
	out := make([]Result, len(jobs))
	// A WaitGroup is a counter: Add(n) up front, Done() once per worker,
	// Wait() until it reaches zero.
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for item := range indexed {
				sum, err := Episode(parent, rt, item.job.Spec, item.job.Opt)
				out[item.i] = Result{Index: item.i, Summary: sum, Err: err}
			}
		}()
	}
	for i, job := range jobs {
		indexed <- indexedJob{i: i, job: job}
	}
	close(indexed)
	wg.Wait()
	return out
}

// indexedJob carries the job's position so its result lands in the right
// slot even though jobs finish in any order.
type indexedJob struct {
	i   int
	job Job
}

// Result is one finished episode from Pool. Err is non-nil only for
// infrastructure failures (see Episode).
type Result struct {
	Index   int
	Summary Summary
	Err     error
}
