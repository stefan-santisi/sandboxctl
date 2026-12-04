// Package sandbox is the only part of sandboxctl that touches containers.
//
// It defines a Runtime interface (create / exec / snapshot / teardown) and one
// real implementation, CLI, that shells out to the `podman` or `docker`
// command. Both tools accept the same subcommands used here, so one
// implementation covers both. fake.go has a second, in-memory implementation
// used by the tests.
package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// ExecResult is one action inside the sandbox (one trajectory event).
//
// Every command run inside the container produces one of these, and each one
// becomes one line in trajectory.jsonl. Phase ("setup", "step", "agent",
// "agent_done" or "success_check") is filled in by the run package, not by Exec.
// `omitempty` leaves timed_out out of the JSON when it is false.
type ExecResult struct {
	Cmd        string `json:"cmd"`
	Phase      string `json:"phase"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	// Thought is the agent's reasoning for this command (agent phases only).
	Thought string `json:"thought,omitempty"`
}

// Runtime is the container lifecycle used by an episode.
//
// This is a Go interface: any type with these four methods counts as a
// Runtime automatically, with no "implements" keyword. The run package only
// depends on this interface, which is what lets the tests swap in Fake for the
// real CLI without starting any containers.
//
// Every method takes a context.Context first. A context carries a deadline
// and a cancel signal; when it expires or is cancelled (timeout, Ctrl-C), the
// work stops early.
type Runtime interface {
	Create(ctx context.Context, image string) (containerID string, err error)
	Exec(ctx context.Context, containerID, cmd string) (ExecResult, error)
	Snapshot(ctx context.Context, containerID, tag string) error
	Teardown(ctx context.Context, containerID string) error
}

// CLI is the real Runtime. Binary is the full path to podman or docker.
type CLI struct {
	Binary string
}

// Detect picks which container tool to use: $SANDBOXCTL_RUNTIME if set,
// otherwise the first of podman / docker found on PATH.
func Detect() (*CLI, error) {
	if override := strings.TrimSpace(os.Getenv("SANDBOXCTL_RUNTIME")); override != "" {
		// LookPath resolves a bare name like "docker" to its full path, and
		// also accepts a path to a script or binary.
		path, err := exec.LookPath(override)
		if err != nil {
			return nil, fmt.Errorf("SANDBOXCTL_RUNTIME=%s: %w", override, err)
		}
		return &CLI{Binary: path}, nil
	}
	for _, name := range []string{"podman", "docker"} {
		if path, err := exec.LookPath(name); err == nil {
			return &CLI{Binary: path}, nil
		}
	}
	return nil, errors.New("neither podman nor docker found in PATH (set SANDBOXCTL_RUNTIME to override)")
}

// Create starts a new container from image and returns its ID.
//
// Equivalent to: podman run -d --rm=false IMAGE sleep infinity
//   - -d runs it in the background ("detached") and prints the container ID.
//   - --rm=false keeps the container after it stops, so it can still be
//     snapshotted; Teardown removes it explicitly.
//   - `sleep infinity` keeps the container alive doing nothing, so we can
//     `exec` commands into it one at a time.
func (c *CLI) Create(ctx context.Context, image string) (string, error) {
	out, err := c.run(ctx, "run", "-d", "--rm=false", image, "sleep", "infinity")
	if err != nil {
		return "", fmt.Errorf("create container from %s: %w", image, err)
	}
	id := strings.TrimSpace(out)
	if id == "" {
		return "", fmt.Errorf("create container from %s: empty container id", image)
	}
	return id, nil
}

// Exec runs one shell command inside the container and records what happened.
//
// Equivalent to: podman exec CONTAINER sh -c 'CMD'
// Running through `sh -c` means the command can use shell features such as
// pipes, redirects (>) and && — exactly like typing it into a terminal.
//
// Important distinction in the return values:
//   - The command ran but failed (non-zero exit) → normal result, error nil.
//     A failing command is useful data for the trajectory, not a bug.
//   - The command was cut off by the deadline → result with TimedOut set,
//     error nil.
//   - podman itself could not run → error returned. That is an
//     infrastructure problem, and the episode stops.
func (c *CLI) Exec(ctx context.Context, containerID, cmd string) (ExecResult, error) {
	// ExitCode starts at -1 so a result that never got a real exit code is
	// obvious.
	result := ExecResult{Cmd: cmd, ExitCode: -1}
	start := time.Now()
	// CommandContext kills the process if ctx expires, which is how the
	// episode timeout interrupts a long-running command.
	command := exec.CommandContext(ctx, c.Binary, "exec", containerID, "sh", "-c", cmd)
	// Capture stdout and stderr separately into in-memory buffers.
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	result.DurationMS = time.Since(start).Milliseconds()
	result.Stdout = stdout.String()
	result.Stderr = stderr.String()
	if err == nil {
		result.ExitCode = 0
		return result, nil
	}

	// errors.As checks whether err is (or wraps) an *exec.ExitError, meaning
	// "the process ran and exited non-zero". If so, record the exit code.
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}
	// The context ended (deadline hit, or cancelled with Ctrl-C).
	// TimedOut is only true for the deadline case.
	if ctx.Err() != nil {
		result.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		result.ExitCode = -1
		if result.Stderr == "" {
			result.Stderr = ctx.Err().Error()
		}
		return result, nil
	}
	// Anything else (e.g. the podman binary vanished) is a real error.
	return result, fmt.Errorf("exec %q: %w", cmd, err)
}

// Snapshot saves the container's current filesystem as a new image.
//
// Equivalent to: podman commit CONTAINER TAG
// The tag can later be passed to `sandboxctl run -reset-from TAG` to start a
// new episode from exactly the state this one ended in.
func (c *CLI) Snapshot(ctx context.Context, containerID, tag string) error {
	if _, err := c.run(ctx, "commit", containerID, tag); err != nil {
		return fmt.Errorf("snapshot %s as %s: %w", containerID, tag, err)
	}
	return nil
}

// Teardown force-removes the container (stopping it first if needed).
//
// Equivalent to: podman rm -f CONTAINER
func (c *CLI) Teardown(ctx context.Context, containerID string) error {
	if _, err := c.run(ctx, "rm", "-f", containerID); err != nil {
		return fmt.Errorf("teardown %s: %w", containerID, err)
	}
	return nil
}

// run is the shared helper for the lifecycle commands above (not for Exec,
// which needs the full stdout/stderr/exit code). It runs `BINARY args...` and
// returns stdout. On failure it builds an error from stderr, since that is
// where podman/docker explain what went wrong.
func (c *CLI) run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, c.Binary, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("%s %s: %s", c.Binary, strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
}
