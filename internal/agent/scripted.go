package agent

import (
	"context"
	"fmt"
)

// Scripted replays a fixed list of decisions, one per call, picked by how
// many turns have happened so far. It is for tests: it behaves like a model
// without needing Ollama. Because it indexes by len(history) instead of
// keeping a counter, it is safe to share between parallel episodes.
type Scripted struct {
	Decisions []Decision
	Err       error // if set, every call fails with this error
}

func (s *Scripted) Name() string { return "scripted" }

func (s *Scripted) Next(ctx context.Context, goal string, history []Turn) (Decision, error) {
	if s.Err != nil {
		return Decision{}, s.Err
	}
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	i := len(history)
	if i >= len(s.Decisions) {
		return Decision{}, fmt.Errorf("scripted policy has no decision for turn %d", i+1)
	}
	return s.Decisions[i], nil
}
