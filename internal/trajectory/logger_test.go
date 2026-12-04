package trajectory

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sandboxctl/internal/sandbox"
)

// TestAppendWritesOneObjectPerLine checks the .jsonl contract: N appends give
// N lines, every line is valid JSON on its own, and reading the lines back
// gives exactly the events that were written (a "round trip").
func TestAppendWritesOneObjectPerLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trajectory.jsonl")
	l, err := Create(path)
	if err != nil {
		t.Fatal(err)
	}
	// The events are chosen to be awkward on purpose:
	//   1. stdout with embedded newlines (must not split the JSON line),
	//   2. quotes, backslashes, <, > and &, plus terminal color codes and \r,
	//   3. a plain success_check.
	events := []sandbox.ExecResult{
		{Cmd: "echo hello > /tmp/hello.txt", Phase: "step", Stdout: "line1\nline2\n"},
		{Cmd: `printf '"q" \\ <tag> &'`, Phase: "step", Stdout: "\x1b[31mred\x1b[0m\r\n", ExitCode: 1},
		{Cmd: "grep -q hello /tmp/hello.txt", Phase: "success_check"},
	}
	for _, e := range events {
		if err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// bufio.Scanner reads the file one line at a time.
	var got []sandbox.ExecResult
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		// > is an escaped ">" and & an escaped "&". Seeing them means
		// SetEscapeHTML(false) was lost and the log became hard to read.
		if strings.Contains(line, "\\u003e") || strings.Contains(line, "\\u0026") {
			t.Errorf("line is HTML-escaped: %s", line)
		}
		var e sandbox.ExecResult
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("line %d is not valid JSON: %v: %s", len(got)+1, err, line)
		}
		got = append(got, e)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(events) {
		t.Fatalf("got %d lines, want %d", len(got), len(events))
	}
	// ExecResult has only comparable fields (strings, ints, bools), so == can
	// compare whole structs.
	for i := range events {
		if got[i] != events[i] {
			t.Errorf("event %d round-trip mismatch:\n got  %+v\n want %+v", i, got[i], events[i])
		}
	}
}
