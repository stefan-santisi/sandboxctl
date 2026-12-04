// Package agent decides what an LLM-driven episode does next.
//
// A Policy looks at the goal and everything that has happened so far, and
// returns either the next shell command to run or "done". The run package
// owns the loop: it asks the Policy, runs the command in the container, logs
// it, and asks again. The Policy never touches the container itself and never
// sees the task's success_check, so it cannot "cheat" by reading the grader.
//
// Ollama (ollama.go) is the real implementation; Scripted (scripted.go) is a
// stand-in for tests.
package agent

import (
	"context"

	"sandboxctl/internal/sandbox"
)

// Decision is one reply from the agent. The JSON tags are also the shape the
// model is asked to produce (see decisionSchema in ollama.go).
type Decision struct {
	Thought string `json:"thought"` // short reasoning, logged next to the command
	Command string `json:"command"` // one shell command, run with sh -c
	Done    bool   `json:"done"`    // true = the agent believes the goal is met
}

// Turn is one completed step: what the agent asked for and what happened.
type Turn struct {
	Thought string
	Command string
	Result  sandbox.ExecResult
}

// Policy chooses the next action. Implementations must be safe to call from
// several episodes at once (-parallel), so they should keep no per-episode
// state: everything they need is in goal and history.
type Policy interface {
	// Name identifies the policy in summary.json, e.g. "ollama:mistral".
	Name() string
	// Next returns the next decision. An error means the policy itself failed
	// (server down, unusable reply), which ends the episode as an
	// infrastructure error rather than a task failure.
	Next(ctx context.Context, goal string, history []Turn) (Decision, error)
}
