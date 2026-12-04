#!/bin/sh
# Runs the demo episodes into ${RESULTS:-results/demo}.
#
# Run it from the repo root after `go build -o sandboxctl ./cmd/sandboxctl`:
#   ./examples/demo/run.sh
#
# What each task is meant to show:
#   task.json         pass:    the original hello-world example
#   fix-config.json   pass:    steps repair a typo'd config file ("80O" → 8080)
#   wrong-answer.json fail:    steps finish, but produce the wrong count (3, check wants 4)
#   slow-step.json    timeout: a 30s step inside a 5s horizon
#   flaky.json        mixed:   a random roll, repeated 6 times, 3 at a time
#
# Override the output folder or binary with env vars, e.g.
#   RESULTS=/tmp/demo BIN=/path/to/sandboxctl ./examples/demo/run.sh

# -u: treat unset variables as an error. No -e: a timed-out or failed episode
# should not stop the remaining commands.
set -u
RESULTS=${RESULTS:-results/demo}
BIN=${BIN:-./sandboxctl}
# Directory this script lives in, so task paths work from anywhere.
DIR=$(dirname "$0")

# Four different tasks, one episode each, run one after another.
"$BIN" run -results "$RESULTS" -task "$DIR/../task.json" -task "$DIR/fix-config.json" -task "$DIR/wrong-answer.json" -task "$DIR/slow-step.json"
# One task, six episodes, up to three containers at once (the worker pool).
"$BIN" run -results "$RESULTS" -task "$DIR/flaky.json" -repeat 6 -parallel 3
# Print the table of everything in the results folder.
"$BIN" list -results "$RESULTS"
