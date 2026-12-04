// Command sandboxctl is the CLI entry point. It only parses arguments and
// hands off to the internal packages:
//
//	run      → internal/task (load specs) + internal/run (execute episodes),
//	           with internal/agent choosing commands for tasks that have a goal
//	list     → internal/list (read past results)
//	teardown → internal/sandbox (remove containers)
//
// Go convention: code under cmd/<name>/ builds into the <name> binary, and
// code under internal/ can only be imported by this module, never by other
// projects.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"

	"sandboxctl/internal/agent"
	"sandboxctl/internal/list"
	"sandboxctl/internal/run"
	"sandboxctl/internal/sandbox"
	"sandboxctl/internal/task"
)

// usage is printed for `sandboxctl help` and on bad input. The backticks make
// a raw string literal, so the newlines are kept exactly as typed.
const usage = `sandboxctl — run scripted or LLM agent tasks in disposable containers.

Usage:
  sandboxctl run    -task FILE [options]
  sandboxctl list   [-results DIR]
  sandboxctl teardown CONTAINER_ID [CONTAINER_ID...]

Run options:
  -task FILE         Task spec JSON (repeatable)
  -results DIR       Results directory (default: ./results)
  -reset-from TAG    Start from a previously committed snapshot instead of task.image
  -repeat N          Repeat each task N times (default: 1)
  -parallel N        Worker pool size for repeated/multiple episodes (default: 1)
  -keep              Leave the container running after the episode

Agent options (tasks with a "goal" instead of "steps"):
  -model NAME        Ollama model that picks the commands (default: mistral)
  -ollama-url URL    Ollama server (default: $OLLAMA_HOST or http://localhost:11434)
`

func main() {
	// os.Args[0] is the program name; os.Args[1] is the subcommand.
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	// ctx is cancelled when you press Ctrl-C (os.Interrupt). It is passed down
	// into every container call, so an interrupt stops a running command
	// instead of killing the program mid-write. Episodes still snapshot and
	// tear down their containers on the way out.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	// Dispatch on the subcommand. Each cmdX function returns an error, and all
	// error printing and exit codes are handled in one place below.
	var err error
	switch os.Args[1] {
	case "run":
		err = cmdRun(ctx, os.Args[2:])
	case "list":
		err = cmdList(os.Args[2:])
	case "teardown":
		err = cmdTeardown(ctx, os.Args[2:])
	case "-h", "-help", "--help", "help":
		fmt.Fprint(os.Stdout, usage)
		return
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
		fmt.Fprint(os.Stderr, usage)
	}
	// Exit code 1 lets scripts and CI detect failure (`if ! sandboxctl run ...`).
	// Note os.Exit skips deferred calls, so it only happens after all the real
	// work has returned.
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandboxctl: %v\n", err)
		os.Exit(1)
	}
}

// cmdRun implements `sandboxctl run`: parse flags, load every task spec, build
// one Job per episode, run them through the worker pool, and print each
// episode's Summary as JSON on stdout.
func cmdRun(ctx context.Context, args []string) error {
	// Each subcommand gets its own FlagSet, so `run` and `list` can have
	// different flags. ContinueOnError makes Parse return an error instead of
	// exiting the program itself.
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var tasks multiFlag
	// fs.String / fs.Int / fs.Bool return *pointers*; the values are filled in
	// by fs.Parse, which is why they are read later as *results, *repeat, ...
	results := fs.String("results", "results", "results directory")
	resetFrom := fs.String("reset-from", "", "snapshot tag to start from")
	repeat := fs.Int("repeat", 1, "repeat each task N times")
	parallel := fs.Int("parallel", 1, "number of concurrent episodes")
	keep := fs.Bool("keep", false, "do not teardown the container")
	model := fs.String("model", "mistral", "Ollama model for goal tasks")
	ollamaURL := fs.String("ollama-url", "", "Ollama server URL (default $OLLAMA_HOST or http://localhost:11434)")
	fs.Var(&tasks, "task", "task spec JSON (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(tasks) == 0 {
		return fmt.Errorf("run: -task is required")
	}
	if *repeat < 1 {
		return fmt.Errorf("run: -repeat must be >= 1")
	}
	if *parallel < 1 {
		return fmt.Errorf("run: -parallel must be >= 1")
	}

	rt, err := sandbox.Detect()
	if err != nil {
		return err
	}

	// Build the job list up front: every task file × repeat count. All specs
	// are loaded and validated before any container starts, so a typo in the
	// third file fails fast instead of after two episodes have run.
	var specs []task.Spec
	needAgent := false
	for _, path := range tasks {
		spec, err := task.Load(path)
		if err != nil {
			return err
		}
		specs = append(specs, spec)
		needAgent = needAgent || spec.HasGoal()
	}

	// Goal tasks need a model. Check Ollama is up and the model is pulled
	// now, so a missing `ollama pull` fails before any container starts.
	var policy agent.Policy
	if needAgent {
		base, err := agent.ResolveURL(*ollamaURL)
		if err != nil {
			return err
		}
		o := agent.NewOllama(base, *model)
		if err := o.Check(ctx); err != nil {
			return err
		}
		policy = o
	}

	var jobs []run.Job
	for _, spec := range specs {
		for i := 0; i < *repeat; i++ {
			jobs = append(jobs, run.Job{
				Spec: spec,
				Opt: run.Options{
					ResultsDir: *results,
					ResetFrom:  *resetFrom,
					Keep:       *keep,
					Policy:     policy,
				},
			})
		}
	}

	resultsOut := run.Pool(ctx, rt, jobs, *parallel)
	// Print successful summaries to stdout and errors to stderr. Keeping them
	// apart means `sandboxctl run ... > out.json` captures only clean JSON.
	// Remember: a task that fails its check is still a "successful" episode
	// here (reward 0.0); only infrastructure errors count as failed.
	failed := 0
	for _, r := range resultsOut {
		if r.Err != nil {
			failed++
			fmt.Fprintf(os.Stderr, "episode %d (%s): %v\n", r.Index+1, r.Summary.Task, r.Err)
			continue
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r.Summary); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d/%d episodes failed", failed, len(resultsOut))
	}
	return nil
}

// cmdList implements `sandboxctl list`: print a table of past runs.
func cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	results := fs.String("results", "results", "results directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	summaries, err := list.Summaries(*results)
	if err != nil {
		return err
	}
	if len(summaries) == 0 {
		fmt.Println("no runs found")
		return nil
	}
	return list.Print(summaries)
}

// cmdTeardown implements `sandboxctl teardown ID...`: force-remove containers
// that were left running with -keep. It tries every ID even if one fails, and
// returns the last error so the exit code still reports the failure.
func cmdTeardown(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("teardown: container id required")
	}
	rt, err := sandbox.Detect()
	if err != nil {
		return err
	}
	var last error
	for _, id := range args {
		if err := rt.Teardown(ctx, id); err != nil {
			fmt.Fprintf(os.Stderr, "teardown %s: %v\n", id, err)
			last = err
		}
	}
	return last
}

// multiFlag lets -task be given more than once:
//
//	sandboxctl run -task a.json -task b.json
//
// The flag package accepts any type with String() and Set() methods (the
// flag.Value interface). Set is called once per occurrence of the flag, and
// here it appends instead of overwriting.
type multiFlag []string

func (m *multiFlag) String() string { return fmt.Sprint(*m) }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}
