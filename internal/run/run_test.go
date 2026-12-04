package run

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sandboxctl/internal/sandbox"
	"sandboxctl/internal/task"
)

// All tests here use sandbox.NewFake() instead of real containers, so they run
// in about a second and need no podman or docker. See fake.go for how the
// command text controls the fake ("fail", "hang", "sleep:").

// TestEpisodePassAndTeardown is the happy path: everything succeeds, so we
// expect reward 1.0, a snapshot, a teardown, and 3 trajectory lines
// (1 setup + 1 step + 1 success_check).
func TestEpisodePassAndTeardown(t *testing.T) {
	rt := sandbox.NewFake()
	spec := task.Spec{
		Name:           "ok-task",
		Image:          "alpine:test",
		Setup:          []string{"true"},
		Steps:          []string{"echo hello"},
		SuccessCheck:   "true",
		TimeoutSeconds: 5,
	}
	sum, err := Episode(context.Background(), rt, spec, Options{ResultsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Reward != 1.0 {
		t.Fatalf("reward=%v want 1.0", sum.Reward)
	}
	if len(rt.TornDown) != 1 {
		t.Fatalf("expected teardown, got %v", rt.TornDown)
	}
	if sum.Snapshot == "" {
		t.Fatal("expected snapshot tag")
	}
	if _, err := os.Stat(sum.Trajectory); err != nil {
		t.Fatal(err)
	}
	// Read the trajectory back and count lines, checking each is valid JSON.
	f, err := os.Open(sum.Trajectory)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var n int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var ev sandbox.ExecResult
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 3 {
		t.Fatalf("trajectory events=%d want 3", n)
	}
}

// TestEpisodeFailingCheck: the fake exits 1 for any command containing
// "fail", so the check fails. That is a normal outcome (reward 0.0), not an
// error, so err must still be nil.
func TestEpisodeFailingCheck(t *testing.T) {
	rt := sandbox.NewFake()
	spec := task.Spec{
		Name:         "fail-task",
		Image:        "alpine:test",
		Steps:        []string{"echo hello"},
		SuccessCheck: "fail now",
	}
	sum, err := Episode(context.Background(), rt, spec, Options{ResultsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Reward != 0.0 {
		t.Fatalf("reward=%v want 0.0", sum.Reward)
	}
}

// TestEpisodeTimeout: "hang" blocks until the context ends, so only the 1s
// horizon can stop it. The test checks that it stops promptly (well under 3s)
// and is recorded as timed out with reward 0.
func TestEpisodeTimeout(t *testing.T) {
	rt := sandbox.NewFake()
	spec := task.Spec{
		Name:           "slow",
		Image:          "alpine:test",
		Steps:          []string{"hang"},
		SuccessCheck:   "true",
		TimeoutSeconds: 1,
	}
	start := time.Now()
	sum, err := Episode(context.Background(), rt, spec, Options{ResultsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("timeout did not fire promptly")
	}
	if !sum.TimedOut || sum.Reward != 0 {
		t.Fatalf("summary=%+v", sum)
	}
}

// TestResetFrom: with ResetFrom set, the container must be created from that
// snapshot tag, not from spec.Image. The fake records "image=id" per Create.
func TestResetFrom(t *testing.T) {
	rt := sandbox.NewFake()
	spec := task.Spec{
		Name:         "replay",
		Image:        "alpine:test",
		SuccessCheck: "true",
	}
	_, err := Episode(context.Background(), rt, spec, Options{
		ResultsDir: t.TempDir(),
		ResetFrom:  "localhost/sandboxctl-replay:prior",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.Created) != 1 || rt.Created[0] != "localhost/sandboxctl-replay:prior=fake-1" {
		t.Fatalf("created=%v", rt.Created)
	}
}

// TestPoolParallel runs the same spec 3 times with 3 workers. All three start
// in the same second, so this also checks uniqueDir gives each its own
// directory instead of overwriting one another.
func TestPoolParallel(t *testing.T) {
	rt := sandbox.NewFake()
	spec := task.Spec{Name: "p", Image: "alpine:test", SuccessCheck: "true"}
	opt := Options{ResultsDir: t.TempDir()}
	jobs := []Job{{Spec: spec, Opt: opt}, {Spec: spec, Opt: opt}, {Spec: spec, Opt: opt}}
	out := Pool(context.Background(), rt, jobs, 3)
	if len(out) != 3 {
		t.Fatalf("len=%d", len(out))
	}
	// A map with empty-struct values is Go's idiom for a set.
	dirs := map[string]struct{}{}
	for _, r := range out {
		if r.Err != nil {
			t.Fatal(r.Err)
		}
		if r.Summary.Reward != 1 {
			t.Fatalf("reward=%v", r.Summary.Reward)
		}
		dirs[r.Summary.RunDir] = struct{}{}
	}
	if len(dirs) != 3 {
		t.Fatalf("expected unique run dirs, got %v", dirs)
	}
}

// TestKeepSkipsTeardown: with Keep, the container must be left running.
func TestKeepSkipsTeardown(t *testing.T) {
	rt := sandbox.NewFake()
	spec := task.Spec{Name: "keep", Image: "alpine:test", SuccessCheck: "true"}
	_, err := Episode(context.Background(), rt, spec, Options{ResultsDir: t.TempDir(), Keep: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.TornDown) != 0 {
		t.Fatalf("teardown should be skipped: %v", rt.TornDown)
	}
}

// TestSummaryFile: summary.json on disk must parse back into a Summary with
// the expected fields, since `sandboxctl list` depends on it.
func TestSummaryFile(t *testing.T) {
	rt := sandbox.NewFake()
	spec := task.Spec{Name: "sum", Image: "alpine:test", SuccessCheck: "true"}
	sum, err := Episode(context.Background(), rt, spec, Options{ResultsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(sum.RunDir, "summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got Summary
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Task != "sum" || got.Trajectory == "" {
		t.Fatalf("summary file: %+v", got)
	}
}
