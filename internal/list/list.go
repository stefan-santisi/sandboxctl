// Package list implements `sandboxctl list`: it finds past runs on disk and
// prints them as a table. It never talks to the container runtime; it only
// reads the summary.json files that earlier `run` commands left behind.
package list

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"sandboxctl/internal/run"
)

// Summaries loads results/<run-dir>/summary.json for every run directory,
// newest first.
//
// It is deliberately forgiving: a missing results directory just means "no
// runs yet" (nil, nil), and any run directory without a readable, valid
// summary.json is skipped instead of failing the whole listing. That can
// happen if a run was interrupted before it wrote its summary.
func Summaries(resultsDir string) ([]run.Summary, error) {
	entries, err := os.ReadDir(resultsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read results dir: %w", err)
	}

	var out []run.Summary
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(resultsDir, entry.Name(), "summary.json")
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var s run.Summary
		if err := json.Unmarshal(data, &s); err != nil {
			continue
		}
		// Fall back to the directory we actually found it in, in case the
		// summary was written without a run_dir.
		if s.RunDir == "" {
			s.RunDir = filepath.Join(resultsDir, entry.Name())
		}
		out = append(out, s)
	}

	// StartedAt is an RFC3339 timestamp in UTC (e.g. "2026-10-25T14:03:00Z").
	// Timestamps in that fixed format sort correctly as plain strings, so a
	// string comparison is enough. ">" puts the newest run first.
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartedAt > out[j].StartedAt
	})
	return out, nil
}

// Print writes the summaries as an aligned table to stdout.
//
// tabwriter lines up columns: you write cells separated by \t, and on Flush
// it pads every column to the width of its widest cell.
func Print(summaries []run.Summary) error {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "STARTED\tTASK\tREWARD\tDURATION\tTIMEOUT\tSNAPSHOT\tDIR")
	for _, s := range summaries {
		// Show the start time in the local time zone. If parsing fails, keep
		// the raw string rather than dropping the row.
		started := s.StartedAt
		if t, err := time.Parse(time.RFC3339, s.StartedAt); err == nil {
			// Go formats dates by example: "2006-01-02 15:04:05" is a fixed
			// reference time, written the way you want the output to look.
			started = t.Local().Format("2006-01-02 15:04:05")
		}
		timeout := ""
		if s.TimedOut {
			timeout = "yes"
		}
		fmt.Fprintf(w, "%s\t%s\t%.1f\t%dms\t%s\t%s\t%s\n",
			started,
			s.Task,
			s.Reward,
			s.DurationMS,
			timeout,
			dash(s.Snapshot),
			s.RunDir,
		)
	}
	// Nothing is printed until Flush, because tabwriter needs every row
	// before it knows how wide each column is.
	return w.Flush()
}

// dash shows "-" for an empty value so the table has no blank cells.
func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
