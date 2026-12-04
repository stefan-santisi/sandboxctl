// Package trajectory records every command an episode runs.
//
// A "trajectory" is the full sequence of actions and what happened after
// each one. It is saved as JSON Lines (.jsonl): one complete JSON object per
// line. That format is easy to append to while the episode is still running,
// and easy to read back line by line (or with tools like jq and pandas).
package trajectory

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"sandboxctl/internal/sandbox"
)

// Logger owns the open trajectory file for one episode. The fields are
// lowercase, so code outside this package cannot touch them directly; it has
// to go through Append / Path / Close.
type Logger struct {
	path string
	file *os.File
}

// Create makes the parent directory if needed and opens a new, empty file.
// os.Create truncates an existing file, so each episode starts clean.
func Create(path string) (*Logger, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create trajectory dir: %w", err)
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("create trajectory file: %w", err)
	}
	return &Logger{path: path, file: f}, nil
}

// Path returns where the trajectory is written; it ends up in summary.json.
func (l *Logger) Path() string {
	return l.path
}

// Append writes one command result as one line of JSON.
//
// json.Encoder.Encode adds the trailing newline itself, which is exactly what
// JSON Lines needs. Each line is written straight to the file, so if the
// process crashes mid-episode, every command logged so far is still on disk.
func (l *Logger) Append(result sandbox.ExecResult) error {
	enc := json.NewEncoder(l.file)
	// By default Go escapes <, > and & as < etc. so JSON is safe to drop
	// into HTML. Shell commands are full of > and &, so turn that off to keep
	// the log readable (logger_test.go checks this).
	enc.SetEscapeHTML(false)
	if err := enc.Encode(result); err != nil {
		return fmt.Errorf("write trajectory event: %w", err)
	}
	return nil
}

// Close closes the file. The nil checks make it safe to call on a Logger that
// was never fully created, which is handy with `defer log.Close()`.
func (l *Logger) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	return l.file.Close()
}
