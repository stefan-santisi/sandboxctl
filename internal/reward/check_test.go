package reward

import (
	"testing"

	"sandboxctl/internal/sandbox"
)

// TestFromExec covers the three cases of the scoring rule. Go test functions
// must start with "Test" and take *testing.T; `go test ./...` finds them
// automatically. t.Fatal marks the test failed and stops it immediately.
func TestFromExec(t *testing.T) {
	// Exit code 0 is success.
	if FromExec(sandbox.ExecResult{ExitCode: 0}) != Pass {
		t.Fatal("exit 0 should pass")
	}
	// Any non-zero exit code is failure.
	if FromExec(sandbox.ExecResult{ExitCode: 1}) != Fail {
		t.Fatal("nonzero should fail")
	}
	// A timeout wins over the exit code: it is always a failure.
	if FromExec(sandbox.ExecResult{ExitCode: 0, TimedOut: true}) != Fail {
		t.Fatal("timeout should fail")
	}
}
