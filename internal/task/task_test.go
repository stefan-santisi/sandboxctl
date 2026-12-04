package task

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLoadAndValidate writes a valid spec to a temp file and loads it back.
func TestLoadAndValidate(t *testing.T) {
	// t.TempDir() makes a fresh directory that Go deletes when the test ends,
	// so tests never leave files behind or interfere with each other.
	dir := t.TempDir()
	path := filepath.Join(dir, "task.json")
	if err := os.WriteFile(path, []byte(`{
		"name": "demo",
		"image": "alpine:3.20",
		"setup": ["true"],
		"steps": ["echo hi"],
		"success_check": "true",
		"timeout_seconds": 5
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	// Checks that JSON keys mapped to the right fields and that
	// timeout_seconds became a 5-second Duration.
	if spec.Name != "demo" || spec.Horizon() != 5*time.Second {
		t.Fatalf("unexpected spec: %+v", spec)
	}
}

// TestLoadRejectsMissingFields makes sure Validate runs inside Load: a spec
// with only a name (no image, no success_check) must be refused.
func TestLoadRejectsMissingFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(path, []byte(`{"name":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected validation error")
	}
}

// TestGoalRules: a goal task needs no steps, may not also have steps, and
// gets a default turn limit.
func TestGoalRules(t *testing.T) {
	base := Spec{Name: "g", Image: "alpine", SuccessCheck: "true", Goal: "do it"}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	if !base.HasGoal() || base.TurnLimit() != DefaultMaxTurns {
		t.Fatalf("HasGoal=%v TurnLimit=%d", base.HasGoal(), base.TurnLimit())
	}
	both := base
	both.Steps = []string{"echo"}
	if err := both.Validate(); err == nil {
		t.Fatal("expected error for goal + steps")
	}
	neg := base
	neg.MaxTurns = -1
	if err := neg.Validate(); err == nil {
		t.Fatal("expected error for negative max_turns")
	}
}
