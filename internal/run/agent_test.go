package run

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"sandboxctl/internal/agent"
	"sandboxctl/internal/sandbox"
	"sandboxctl/internal/task"
)

// These tests drive goal tasks with agent.Scripted instead of a real model,
// and sandbox.Fake instead of real containers.

func goalSpec(name string) task.Spec {
	return task.Spec{
		Name:           name,
		Image:          "alpine:test",
		Setup:          []string{"true"},
		Goal:           "make it work",
		SuccessCheck:   "true",
		TimeoutSeconds: 5,
	}
}

// phases reads a trajectory back as its list of phase names.
func phases(t *testing.T, path string) []sandbox.ExecResult {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []sandbox.ExecResult
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var ev sandbox.ExecResult
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

func TestAgentRunsUntilDone(t *testing.T) {
	rt := sandbox.NewFake()
	policy := &agent.Scripted{Decisions: []agent.Decision{
		{Thought: "look", Command: "ls /app"},
		{Thought: "fix", Command: "fix-it"},
		{Thought: "verified", Done: true},
	}}
	sum, err := Episode(context.Background(), rt, goalSpec("agent-ok"), Options{ResultsDir: t.TempDir(), Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Reward != 1 || sum.StopReason != StopDone || sum.Turns != 2 || sum.Model != "scripted" {
		t.Fatalf("summary=%+v", sum)
	}
	evs := phases(t, sum.Trajectory)
	want := []string{"setup", "agent", "agent", "agent_done", "success_check"}
	if len(evs) != len(want) {
		t.Fatalf("events=%+v", evs)
	}
	for i, ev := range evs {
		if ev.Phase != want[i] {
			t.Fatalf("event %d phase=%q want %q", i, ev.Phase, want[i])
		}
	}
	if evs[1].Cmd != "ls /app" || evs[1].Thought != "look" || evs[3].Thought != "verified" {
		t.Fatalf("agent events not logged with thoughts: %+v", evs)
	}
	// The fake must have run the agent's
	// commands in the container, in order (setup, 2 agent commands, check).
	if len(rt.Execs) != 4 || rt.Execs[1] != "fake-1:ls /app" || rt.Execs[2] != "fake-1:fix-it" {
		t.Fatalf("execs=%v", rt.Execs)
	}
}

// Saying "done" earns nothing: the success_check still decides.
func TestAgentDoneButCheckFails(t *testing.T) {
	spec := goalSpec("agent-wrong")
	spec.SuccessCheck = "fail"
	policy := &agent.Scripted{Decisions: []agent.Decision{{Done: true, Thought: "sure"}}}
	sum, err := Episode(context.Background(), sandbox.NewFake(), spec, Options{ResultsDir: t.TempDir(), Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Reward != 0 || sum.StopReason != StopDone {
		t.Fatalf("summary=%+v", sum)
	}
}

func TestAgentStopsAtMaxTurns(t *testing.T) {
	spec := goalSpec("agent-turns")
	spec.MaxTurns = 3
	var ds []agent.Decision
	for i := 0; i < 10; i++ {
		ds = append(ds, agent.Decision{Command: "echo again"})
	}
	sum, err := Episode(context.Background(), sandbox.NewFake(), spec, Options{ResultsDir: t.TempDir(), Policy: &agent.Scripted{Decisions: ds}})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Turns != 3 || sum.StopReason != StopMaxTurns || sum.Reward != 1 {
		t.Fatalf("summary=%+v", sum)
	}
}

func TestAgentTimeout(t *testing.T) {
	spec := goalSpec("agent-slow")
	spec.TimeoutSeconds = 1
	policy := &agent.Scripted{Decisions: []agent.Decision{{Command: "hang"}, {Command: "never"}}}
	sum, err := Episode(context.Background(), sandbox.NewFake(), spec, Options{ResultsDir: t.TempDir(), Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	if !sum.TimedOut || sum.StopReason != StopTimeout || sum.Reward != 0 || sum.Turns != 1 {
		t.Fatalf("summary=%+v", sum)
	}
}

// A broken model server is an infrastructure error, but the run is still
// recorded, snapshotted and torn down.
func TestAgentPolicyError(t *testing.T) {
	rt := sandbox.NewFake()
	policy := &agent.Scripted{Err: errors.New("connection refused")}
	sum, err := Episode(context.Background(), rt, goalSpec("agent-down"), Options{ResultsDir: t.TempDir(), Policy: policy})
	if err == nil {
		t.Fatal("expected error")
	}
	if sum.Reward != 0 || sum.Snapshot == "" || len(rt.TornDown) != 1 {
		t.Fatalf("summary=%+v torn=%v", sum, rt.TornDown)
	}
}

func TestGoalWithoutPolicy(t *testing.T) {
	_, err := Episode(context.Background(), sandbox.NewFake(), goalSpec("no-policy"), Options{ResultsDir: t.TempDir()})
	if err == nil {
		t.Fatal("expected error for goal task without a policy")
	}
}
