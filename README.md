# sandboxctl

A Go CLI that runs one task inside a fresh, throwaway container, records every command that ran, and scores the result with a pass/fail reward.

The commands come from one of two places:

- **A script.** You list the exact shell commands (`steps`).
- **An LLM agent.** You give a plain-English `goal`, and a local model served by [Ollama](https://ollama.com) picks the commands itself, one turn at a time.

Either way, every run starts from the same image, can't touch your machine, and leaves behind a full log and a snapshot of the final state. That makes runs repeatable and comparable.

```mermaid
flowchart LR
    T["task.json<br/>(image, setup,<br/>steps or goal,<br/>success_check)"] --> S
    F["flags<br/>(-repeat, -parallel,<br/>-model, ...)"] --> S
    S["sandboxctl run"] --> C[("disposable<br/>container")]
    M["Ollama model<br/>(goal tasks only)"] <--> S
    S --> O1["stdout:<br/>one JSON summary<br/>per episode"]
    S --> O2["results/&lt;run&gt;/<br/>summary.json<br/>trajectory.jsonl"]
    S --> O3["snapshot image<br/>localhost/sandboxctl-&lt;task&gt;:&lt;run&gt;"]
```

---

## Contents

1. [Quick start](#quick-start)
2. [Input: the task file](#input-the-task-file)
3. [What happens when you press enter](#what-happens-when-you-press-enter)
4. [Output](#output)
5. [Command and flag reference](#command-and-flag-reference)
6. [How the code is organised](#how-the-code-is-organised)
7. [Examples](#examples)
8. [Tests](#tests)
9. [Troubleshooting](#troubleshooting)
10. [Why it is built this way](#why-it-is-built-this-way)

---

## Quick start

Requirements:

- **Go 1.22 or newer.**
- **`podman` or `docker`** on your `PATH`. To pick one explicitly, set `SANDBOXCTL_RUNTIME`.
- **For goal tasks only:** Ollama running, with a model pulled.

```bash
go build -o sandboxctl ./cmd/sandboxctl

# A scripted task: the commands are listed in the file
./sandboxctl run -task examples/task.json

# An agent task: a local model chooses the commands
ollama pull mistral
./sandboxctl run -task examples/agent/fix-config.json

# Table of every past run
./sandboxctl list
```

There are no third-party Go dependencies. Containers are driven by running the `podman` or `docker` command, and the model is reached over HTTP with `net/http`.

---

## Input: the task file

A task is one JSON file. It describes the starting state, what happens, and how success is judged. Tasks come in two kinds, which differ only in where the commands come from.

### Scripted task: `steps`

`examples/task.json`:

```json
{
  "name": "write-hello",
  "image": "docker.io/library/alpine:3.20",
  "setup": ["true"],
  "steps": ["echo hello > /tmp/hello.txt", "cat /tmp/hello.txt"],
  "success_check": "grep -q hello /tmp/hello.txt",
  "timeout_seconds": 60
}
```

### Agent task: `goal`

`examples/agent/fix-config.json`:

```json
{
  "name": "agent-fix-config",
  "image": "docker.io/library/alpine:3.20",
  "setup": ["mkdir -p /app", "printf 'port=80O\\nhost=localhost\\n' > /app/app.conf"],
  "goal": "The app config at /app/app.conf has an invalid port value. Fix it so the port is 8080, and leave the other settings unchanged.",
  "success_check": "grep -qx 'port=8080' /app/app.conf && grep -qx 'host=localhost' /app/app.conf",
  "max_turns": 10,
  "timeout_seconds": 60
}
```

Here `setup` breaks the environment on purpose: the port is `80O`, with a letter O. The model sees only the `goal`. It never sees `success_check`, so it can't game the grader.

### Fields

| Field | Required | Meaning |
|---|---|---|
| `name` | yes | Task name. Used in the results folder and the snapshot tag. |
| `image` | yes | Container image every episode starts from. |
| `setup` | no | Commands that prepare the environment. They are logged, but they are not the agent's actions. |
| `steps` | one of | Scripted task: the exact commands to run, in order. |
| `goal` | one of | Agent task: plain-English instructions for the model. A task can't have both `steps` and `goal`. |
| `max_turns` | no | Agent task only: the most commands the model may run (default **15**). |
| `success_check` | yes | One shell command run at the end. **Exit 0 → reward 1.0**, anything else → 0.0. |
| `timeout_seconds` | no | Total time the episode's commands may spend in the container. 0 means no limit. See [The time budget](#the-time-budget). |

A failing command does not stop the episode. As with a person at a terminal, a mistake is just information. The result depends only on the state when `success_check` runs.

---

## What happens when you press enter

Take `./sandboxctl run -task a.json -task b.json -repeat 2 -parallel 2` as the example.

### 1. Command line: load everything, fail fast

```mermaid
flowchart TD
    A["sandboxctl run ..."] --> B["parse flags"]
    B --> C["load + validate every task file<br/>(internal/task)"]
    C -->|"bad file"| X1["exit 1 before<br/>any container starts"]
    C --> D["find podman / docker<br/>(internal/sandbox)"]
    D --> E{"any task has a goal?"}
    E -->|"yes"| F["check Ollama is up and<br/>the model is pulled<br/>(internal/agent)"]
    F -->|"missing"| X2["exit 1: 'run: ollama pull mistral'"]
    F --> G
    E -->|"no"| G["build job list:<br/>each task × repeat"]
    G --> H["run the jobs in the worker pool"]
```

All checking happens before any container starts. A typo in the third task file is reported immediately, not after two episodes have already run.

### 2. Worker pool: run episodes side by side

```mermaid
flowchart LR
    J["jobs<br/>a#1 a#2 b#1 b#2"] --> Q(["queue<br/>(Go channel)"])
    Q --> W1["worker 1"]
    Q --> W2["worker 2"]
    W1 --> E1["episode a#1, then b#1"]
    W2 --> E2["episode a#2, then b#2"]
    E1 --> R["results, kept in job order"]
    E2 --> R
```

`-parallel N` starts N workers. Each worker takes the next job from the queue, runs it as one episode, and takes another. Results come back in the order the jobs were listed, not the order they finished.

### 3. One episode, start to finish

This is the core of the tool (`internal/run/run.go`, `Episode`).

```mermaid
flowchart TD
    S(["start"]) --> D1["make results/&lt;time&gt;-&lt;task&gt;/<br/>open trajectory.jsonl<br/>reward = 0.0"]
    D1 --> C1["create container<br/>podman run -d IMAGE sleep infinity"]
    C1 -->|"fails"| W["write summary.json<br/>(with error)"]
    C1 --> SU["run each setup command"]
    SU --> K{"steps or goal?"}
    K -->|"steps"| ST["run each step command"]
    K -->|"goal"| AG["agent loop<br/>(next diagram)"]
    ST --> SC
    AG --> SC
    SC{"time left?"} -->|"yes"| CH["run success_check<br/>exit 0 → reward 1.0"]
    SC -->|"no"| TO["skip check<br/>timed_out, reward 0.0"]
    CH --> SN
    TO --> SN
    SN["snapshot: podman commit<br/>→ localhost/sandboxctl-&lt;task&gt;:&lt;run&gt;"] --> W
    W --> TD["teardown: podman rm -f<br/>(skipped with -keep)"]
    TD --> E(["print summary to stdout"])
```

Every command, including setup, steps, agent commands and the check, is written to `trajectory.jsonl` as soon as it finishes. If the process crashes, everything up to that point is still on disk. Snapshot and teardown run on every path, including timeouts and errors.

Each command runs as `podman exec <container> sh -c "<command>"`, so pipes, redirects and `&&` work.

### 4. The agent loop (goal tasks)

```mermaid
sequenceDiagram
    autonumber
    participant R as sandboxctl (run loop)
    participant M as Ollama model
    participant C as Container
    participant L as trajectory.jsonl

    loop until done, max_turns, or time runs out
        R->>M: rules + goal + every earlier command and its output
        M-->>R: {"thought": "...", "command": "cat /app/app.conf", "done": false}
        R->>C: sh -c "cat /app/app.conf"
        C-->>R: exit code, stdout, stderr
        R->>L: append {phase: "agent", cmd, thought, output, ...}
    end
    M-->>R: {"thought": "verified", "command": "", "done": true}
    R->>L: append {phase: "agent_done", thought}
    R->>C: run success_check (hidden from the model)
```

Details:

- **Fixed reply format.** The model must reply with JSON in exactly this shape. Ollama enforces it through *structured outputs*, which works with any model, including small ones that are unreliable at tool calling. If a reply still can't be used, the error is sent back to the model, with up to 2 retries.
- **Short output in the prompt.** Long command output is cut to its last 1,500 characters before being shown to the model, so the conversation fits its context window. The trajectory always keeps the full output.
- **Saying "done" earns nothing by itself.** The hidden `success_check` decides the reward. `stop_reason` records why the loop ended: `done`, `max_turns` or `timeout`.
- **Failures are counted separately.** If the model server is down or keeps sending unusable replies, the episode counts as an infrastructure error, not a task failure.

### The time budget

`timeout_seconds` counts only time spent running commands in the container. Container creation and time spent waiting for the model are not counted.

```
wall clock ─────────────────────────────────────────────────────────────▶
            [create]  [setup] (model thinks 40s) [cmd] (model thinks 35s) [cmd] [check]
budget used:           ██                         █                        █     █
```

Each command gets whatever is left of the budget as its deadline, and its run time is subtracted when it finishes. The model on a slow CPU therefore gets the same limit as one on a GPU, and results stay comparable across machines. When the budget runs out, the current command is stopped, the check is skipped, and the run records `timed_out: true` with reward 0.0.

---

## Output

### On disk: one folder per episode

```
results/
└── 20261204T033155Z-agent-write-hello/
    ├── summary.json       ← the result
    └── trajectory.jsonl   ← every command, one JSON object per line
```

Episodes of the same task that start in the same second get `-2`, `-3`, … suffixes, so none overwrite each other.

### `summary.json`

This summary is from a real Mistral run:

```json
{
  "task": "agent-write-hello",
  "reward": 1,
  "duration_ms": 369036,
  "trajectory": "results/20261204T033155Z-agent-write-hello/trajectory.jsonl",
  "snapshot": "localhost/sandboxctl-agent-write-hello:20261204T033155Z-agent-write-hello",
  "container_id": "91a4f82c0100…",
  "image": "docker.io/library/alpine:3.20",
  "model": "ollama:mistral",
  "turns": 5,
  "stop_reason": "max_turns",
  "started_at": "2026-12-04T03:31:55Z",
  "finished_at": "2026-12-04T03:38:05Z",
  "run_dir": "results/20261204T033155Z-agent-write-hello"
}
```

This run passed (reward 1). Mistral wrote the file on its first turn, but then kept checking its work instead of saying `done`, so it used all 5 turns (`stop_reason: max_turns`). The trajectory is what shows that.

| Field | Meaning |
|---|---|
| `reward` | 1.0 if `success_check` exited 0, else 0.0 |
| `timed_out` | present and `true` if the time budget ran out |
| `snapshot` | image holding the container's final state (see `-reset-from`) |
| `model`, `turns`, `stop_reason` | agent tasks only |
| `error` | present only for **infrastructure** failures (podman broke, model server down). A task that simply fails has reward 0.0 and no error. |

### `trajectory.jsonl`

There is one line per event, in order. The `phase` field says where each line came from:

| `phase` | Written when |
|---|---|
| `setup` | a setup command ran |
| `step` | a scripted step ran |
| `agent` | the model chose a command and it ran (includes `thought`) |
| `agent_done` | the model said it was finished (includes its final `thought`) |
| `success_check` | the grader ran. Its `exit_code` decides the reward. |

```json
{"cmd":"echo \"hello\" > /tmp/hello.txt","phase":"agent","stdout":"","stderr":"","exit_code":0,"duration_ms":148,"thought":"Creating a new file with 'echo' command writing 'hello' to it."}
{"cmd":"grep -q hello /tmp/hello.txt","phase":"success_check","stdout":"","stderr":"","exit_code":0,"duration_ms":134}
```

JSON Lines can be appended to while the episode runs, and read easily with `jq`, Python or pandas:

```bash
jq -r '[.phase, .exit_code, .cmd] | @tsv' results/*/trajectory.jsonl
```

### On the terminal

- **stdout:** one JSON summary per successful episode, so `./sandboxctl run ... > runs.json` captures clean JSON.
- **stderr:** infrastructure errors.
- **Exit code:** `0` if every episode ran, even ones that scored 0.0; `1` if any episode hit an infrastructure error.

### `sandboxctl list`

```
STARTED              TASK               REWARD  DURATION  TIMEOUT  SNAPSHOT                                   DIR
2026-12-03 22:31:55  agent-write-hello  1.0     369036ms           localhost/sandboxctl-agent-write-hello:…   results/…
```

---

## Command and flag reference

```bash
sandboxctl run      -task FILE [-task FILE ...] [flags]
sandboxctl list     [-results DIR]
sandboxctl teardown CONTAINER_ID [CONTAINER_ID ...]
```

| Flag (`run`) | Default | Meaning |
|---|---|---|
| `-task FILE` | required | Task file; repeat the flag for several tasks |
| `-results DIR` | `results` | Where run folders are written |
| `-repeat N` | 1 | Run each task N times |
| `-parallel N` | 1 | How many episodes run at the same time |
| `-reset-from TAG` | | Start from a snapshot of an earlier run instead of `image` |
| `-keep` | off | Leave the container running for inspection; remove it later with `teardown` |
| `-model NAME` | `mistral` | Ollama model for goal tasks |
| `-ollama-url URL` | `$OLLAMA_HOST`, else `http://localhost:11434` | Ollama server address |

| Environment variable | Meaning |
|---|---|
| `SANDBOXCTL_RUNTIME` | Container tool to use (name or path), instead of auto-detecting podman, then docker |
| `OLLAMA_HOST` | Ollama address, if `-ollama-url` is not given |

Press **Ctrl-C** to stop the commands that are running. Each episode still writes its summary, takes its snapshot, and removes its container on the way out.

---

## How the code is organised

```mermaid
flowchart TD
    main["cmd/sandboxctl<br/>flags, subcommands"] --> task["internal/task<br/>load + validate task files"]
    main --> run["internal/run<br/>Episode, worker Pool,<br/>agent loop, time budget"]
    main --> list["internal/list<br/>read summaries, print table"]
    run --> sandbox["internal/sandbox<br/>Runtime interface:<br/>Create / Exec / Snapshot / Teardown"]
    run --> agent["internal/agent<br/>Policy interface:<br/>Next(goal, history) → Decision"]
    run --> traj["internal/trajectory<br/>JSONL logger"]
    run --> reward["internal/reward<br/>exit code → 1.0 / 0.0"]
    sandbox --> cli["CLI: podman / docker<br/>Fake: in-memory, for tests"]
    agent --> oll["Ollama: /api/chat over HTTP<br/>Scripted: canned replies, for tests"]
```

The two interfaces are where you extend it:

- **`sandbox.Runtime`** covers anything that can create, exec into, snapshot and remove an environment. Today that's Podman/Docker, plus an in-memory fake for tests.
- **`agent.Policy`** covers anything that, given the goal and the history so far, returns the next command. Today that's Ollama, plus a scripted fake for tests. Another provider would be one new file.

---

## Examples

| Folder | What it shows |
|---|---|
| `examples/task.json` | The smallest scripted task |
| `examples/demo/` | Scripted tasks that each show one outcome: pass (`fix-config`), wrong answer (`wrong-answer`), timeout (`slow-step`) and a 50/50 coin flip (`flaky`). Run them all with `./examples/demo/run.sh`. |
| `examples/agent/` | Goal tasks for a model: `write-hello`, `fix-config`, `count-items`, `find-largest` |

To compare models on the same tasks:

```bash
./sandboxctl run -task examples/agent/fix-config.json -model mistral  -repeat 5 -results results/mistral
./sandboxctl run -task examples/agent/fix-config.json -model qwen3:4b -repeat 5 -results results/qwen3
./sandboxctl list -results results/mistral
./sandboxctl list -results results/qwen3
```

---

## Tests

```bash
go test ./...
```

The tests use no real containers and no real model. `sandbox.Fake` stands in for podman, `agent.Scripted` stands in for the model, and an `httptest` server imitates Ollama's API. The whole suite runs in a few seconds on any machine.

---

## Troubleshooting

| Symptom | Cause and fix |
|---|---|
| `model "x" is not available in Ollama` | Run `ollama pull x`, or check `-model` / `-ollama-url`. |
| `ollama at http://…: connection refused` | Ollama isn't running: start it with `ollama serve`, or start the Ollama service. |
| Agent turns take close to a minute each | The model is running on CPU. Check with `ollama ps`: it shows `100% CPU`. Use a smaller model (`qwen3:4b`), get a GPU working, or lower `max_turns`. |
| `current system boot ID differs from cached boot ID` | Podman's runtime state is from before a reboot. Delete the `run` and `tmp` folders named in the error. Pointing `runroot` at `/run/user/<uid>/containers`, which is cleared at every boot, stops it coming back. |
| `creating read-write layer … invalid argument` | Podman's storage is on a filesystem it can't use, such as an eCryptfs-encrypted home. Set `graphroot` in `~/.config/containers/storage.conf` to a folder on a normal disk, for example `/var/lib/containers-$USER/storage`. |
| `neither podman nor docker found` | Install one, or set `SANDBOXCTL_RUNTIME` to its path. |

---

## Why it is built this way

- **One fresh container per episode.** A bad run can't damage your machine or leave state behind for the next run. It's the agent version of resetting test fixtures.
- **The same starting image every time.** Differences in results come from the agent, not the environment. `-repeat` measures how consistent an agent is, and `-reset-from` replays from an exact saved state.
- **Every action logged, not just pass/fail.** The trajectory is what you read to understand a failure. Its shape, a list of actions plus a reward, is the same one used to evaluate and train agents in reinforcement learning and in benchmarks like SWE-bench and TerminalBench.
- **A hidden grader.** The model is judged on the state it leaves behind, not on what it claims. That's why a model saying "done" doesn't earn the reward.
