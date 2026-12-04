// Package task defines the task spec: the JSON file that describes one
// episode (see examples/task.json), plus loading and validating it.
package task

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Spec is one episode: initial state, actions, termination, and horizon.
//
// Mapping to reinforcement-learning terms:
//   - Image        = initial state (every episode starts from the same image)
//   - Setup        = commands that prepare the environment (not the "agent")
//   - Steps        = scripted actions, run in order
//   - Goal         = instead of Steps: a plain-English goal for an LLM agent,
//     which picks its own commands one at a time (see internal/agent)
//   - MaxTurns     = the most commands the agent may run (default 15)
//   - SuccessCheck = how the episode is scored (exit 0 → reward 1.0)
//   - TimeoutSeconds = the horizon: total time the episode's commands may
//     take inside the container (time the model spends thinking is not
//     counted, so slow hardware does not change the result)
//
// The `json:"..."` text after each field is a struct tag. encoding/json reads
// it to know which JSON key maps to which field, so "success_check" in the
// file fills SuccessCheck here.
type Spec struct {
	Name           string   `json:"name"`
	Image          string   `json:"image"`
	Setup          []string `json:"setup"`
	Steps          []string `json:"steps"`
	Goal           string   `json:"goal,omitempty"`
	MaxTurns       int      `json:"max_turns,omitempty"`
	SuccessCheck   string   `json:"success_check"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

// DefaultMaxTurns caps agent episodes whose spec does not set max_turns.
const DefaultMaxTurns = 15

// Load reads a task spec from a JSON file and checks it is usable.
//
// Note the error style used throughout the project: fmt.Errorf with %w
// "wraps" the original error, adding context ("read task spec: ...") while
// keeping the original available to errors.Is / errors.As callers.
func Load(path string) (Spec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Spec{}, fmt.Errorf("read task spec: %w", err)
	}
	var spec Spec
	// Unmarshal fills spec from the JSON bytes. Unknown keys are ignored and
	// missing keys leave the field at its zero value ("" / nil / 0), which is
	// why Validate checks for empty strings below.
	if err := json.Unmarshal(data, &spec); err != nil {
		return Spec{}, fmt.Errorf("parse task spec %s: %w", path, err)
	}
	if err := spec.Validate(); err != nil {
		return Spec{}, fmt.Errorf("%s: %w", path, err)
	}
	return spec, nil
}

// Validate rejects specs that could never run. Setup and Steps may be empty
// (a task can be "just run the check"), but there must be a name, an image to
// start from, and a check to score with. A timeout of 0 means "no limit".
func (s Spec) Validate() error {
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("name is required")
	}
	if strings.TrimSpace(s.Image) == "" {
		return fmt.Errorf("image is required")
	}
	if strings.TrimSpace(s.SuccessCheck) == "" {
		return fmt.Errorf("success_check is required")
	}
	if s.TimeoutSeconds < 0 {
		return fmt.Errorf("timeout_seconds must be >= 0")
	}
	if s.MaxTurns < 0 {
		return fmt.Errorf("max_turns must be >= 0")
	}
	// A task is either scripted (steps) or agent-driven (goal), not both:
	// mixing them would make it unclear what the reward measures.
	if strings.TrimSpace(s.Goal) != "" && len(s.Steps) > 0 {
		return fmt.Errorf("use either steps or goal, not both")
	}
	return nil
}

// HasGoal reports whether this task is run by an LLM agent.
func (s Spec) HasGoal() bool {
	return strings.TrimSpace(s.Goal) != ""
}

// TurnLimit is MaxTurns, or DefaultMaxTurns when unset.
func (s Spec) TurnLimit() int {
	if s.MaxTurns > 0 {
		return s.MaxTurns
	}
	return DefaultMaxTurns
}

// Horizon converts TimeoutSeconds into a time.Duration, the type Go's timing
// APIs (like context.WithTimeout) expect. 0 means "no horizon"; the caller
// checks for that and skips setting a deadline.
func (s Spec) Horizon() time.Duration {
	if s.TimeoutSeconds <= 0 {
		return 0
	}
	return time.Duration(s.TimeoutSeconds) * time.Second
}
