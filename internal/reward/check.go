// Package reward turns the result of a task's success_check into a number.
//
// In reinforcement-learning terms the "reward" is the score an episode earns.
// sandboxctl keeps it binary: the episode either achieved the goal (1.0) or it
// did not (0.0). Keeping this in its own tiny package means the scoring rule
// lives in exactly one place, so if you ever want partial credit (e.g. 0.5
// for "close"), this is the only file you change.
package reward

import "sandboxctl/internal/sandbox"

// Named constants instead of bare 1.0 / 0.0 sprinkled through the code.
// They are untyped float constants, so they work anywhere a float64 is used.
const (
	Pass = 1.0
	Fail = 0.0
)

// FromExec scores one command result, normally the success_check.
//
// The rule follows the Unix convention: exit code 0 means "success", anything
// else means "failure". A timeout always counts as a failure, even if the
// exit code happened to be 0, because the command never finished properly.
func FromExec(result sandbox.ExecResult) float64 {
	if result.TimedOut {
		return Fail
	}
	if result.ExitCode == 0 {
		return Pass
	}
	return Fail
}
