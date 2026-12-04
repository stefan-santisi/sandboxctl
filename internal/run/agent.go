package run

import (
	"context"
	"fmt"

	"sandboxctl/internal/agent"
	"sandboxctl/internal/sandbox"
	"sandboxctl/internal/task"
	"sandboxctl/internal/trajectory"
)

// Why an agent loop ended (Summary.StopReason).
const (
	StopDone     = "done"      // the agent said the goal is met
	StopMaxTurns = "max_turns" // it ran out of turns
	StopTimeout  = "timeout"   // it ran out of command time
)

// runAgent is the agent loop for a goal task:
//
//	ask policy → run its command in the container → log it → ask again
//
// It ends when the policy says done, after spec.TurnLimit() commands, or when
// the time budget runs out. Whether the agent actually succeeded is decided
// afterwards by the success_check, exactly as for scripted tasks; saying
// "done" earns nothing by itself.
//
// A returned error is an infrastructure failure (model server down, unusable
// replies, podman failure, Ctrl-C), not a task failure.
func runAgent(parent context.Context, rt sandbox.Runtime, id string, spec task.Spec,
	policy agent.Policy, clock *budget, log *trajectory.Logger, summary *Summary) (string, error) {

	var history []agent.Turn
	for len(history) < spec.TurnLimit() {
		if clock.expired() {
			return StopTimeout, nil
		}
		if err := parent.Err(); err != nil {
			return "", err
		}

		dec, err := policy.Next(parent, spec.Goal, history)
		if err != nil {
			return "", fmt.Errorf("agent: %w", err)
		}
		if dec.Done || dec.Command == "" {
			// Log the agent's closing reasoning so the trajectory shows why it
			// stopped.
			ev := sandbox.ExecResult{Phase: "agent_done", Thought: dec.Thought}
			if err := log.Append(ev); err != nil {
				return "", err
			}
			return StopDone, nil
		}

		result, execErr := clock.exec(rt, id, dec.Command)
		result.Phase = "agent"
		result.Thought = dec.Thought
		if err := log.Append(result); err != nil {
			return "", err
		}
		if execErr != nil {
			return "", execErr
		}
		history = append(history, agent.Turn{Thought: dec.Thought, Command: dec.Command, Result: result})
		summary.Turns = len(history)
		if result.TimedOut || clock.expired() {
			return StopTimeout, nil
		}
	}
	return StopMaxTurns, nil
}
