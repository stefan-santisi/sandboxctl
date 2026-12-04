package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"sandboxctl/internal/sandbox"
)

// fakeOllama answers /api/chat with the given replies in order, and /api/show
// with 200 for knownModel and 404 otherwise. It records the last chat request.
func fakeOllama(t *testing.T, knownModel string, replies ...string) (*httptest.Server, *map[string]any) {
	t.Helper()
	var calls atomic.Int32
	last := map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch r.URL.Path {
		case "/api/show":
			if req["model"] != knownModel {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"model not found"}`))
				return
			}
			_, _ = w.Write([]byte(`{}`))
		case "/api/chat":
			last = req
			i := int(calls.Add(1)) - 1
			if i >= len(replies) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"no more replies"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": map[string]string{"role": "assistant", "content": replies[i]},
				"done":    true,
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &last
}

func TestOllamaNextParsesDecision(t *testing.T) {
	srv, last := fakeOllama(t, "mistral", `{"thought":"look first","command":"ls /app","done":false}`)
	o := NewOllama(srv.URL, "mistral")
	dec, err := o.Next(context.Background(), "fix the config", nil)
	if err != nil {
		t.Fatal(err)
	}
	if dec.Command != "ls /app" || dec.Done || dec.Thought != "look first" {
		t.Fatalf("decision=%+v", dec)
	}
	req := *last
	if req["model"] != "mistral" || req["stream"] != false || req["format"] == nil {
		t.Fatalf("request=%v", req)
	}
	// The goal must reach the model; the success_check never does (it is not
	// even passed to Next).
	msgs, _ := json.Marshal(req["messages"])
	if !strings.Contains(string(msgs), "fix the config") {
		t.Fatalf("goal missing from messages: %s", msgs)
	}
}

func TestOllamaRetriesUnusableReply(t *testing.T) {
	srv, last := fakeOllama(t, "mistral",
		`not json at all`,
		`{"thought":"oops","command":"","done":false}`,
		`{"thought":"ok","command":"echo hi","done":false}`,
	)
	o := NewOllama(srv.URL, "mistral")
	dec, err := o.Next(context.Background(), "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if dec.Command != "echo hi" {
		t.Fatalf("decision=%+v", dec)
	}
	// Third request carries both corrections: system, goal, then 2×(bad reply + correction).
	if n := len((*last)["messages"].([]any)); n != 6 {
		t.Fatalf("messages on final try=%d want 6", n)
	}
}

func TestOllamaGivesUpAfterRetries(t *testing.T) {
	srv, _ := fakeOllama(t, "mistral", `x`, `y`, `z`)
	o := NewOllama(srv.URL, "mistral")
	if _, err := o.Next(context.Background(), "goal", nil); err == nil {
		t.Fatal("expected error after 3 unusable replies")
	}
}

func TestOllamaDoneIgnoresCommand(t *testing.T) {
	srv, _ := fakeOllama(t, "mistral", `{"thought":"all good","command":"cat x","done":true}`)
	dec, err := NewOllama(srv.URL, "mistral").Next(context.Background(), "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !dec.Done || dec.Command != "" {
		t.Fatalf("decision=%+v", dec)
	}
}

func TestOllamaCheck(t *testing.T) {
	srv, _ := fakeOllama(t, "mistral")
	if err := NewOllama(srv.URL, "mistral").Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := NewOllama(srv.URL, "nope").Check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "ollama pull nope") {
		t.Fatalf("err=%v", err)
	}
}

func TestBuildMessagesClipsOutput(t *testing.T) {
	long := strings.Repeat("a", 5000) + "THE END"
	msgs := BuildMessages("g", []Turn{{
		Command: "cat big",
		Result:  sandbox.ExecResult{ExitCode: 0, Stdout: long},
	}}, 100)
	if len(msgs) != 4 {
		t.Fatalf("len=%d want 4", len(msgs))
	}
	obs := msgs[3].Content
	if !strings.Contains(obs, "THE END") || !strings.Contains(obs, "earlier characters cut") || len(obs) > 400 {
		t.Fatalf("observation not clipped as expected (%d chars): %q", len(obs), obs)
	}
	if !strings.Contains(obs, "stderr:\n(empty)") {
		t.Fatalf("expected empty stderr marker: %q", obs)
	}
}

func TestResolveURL(t *testing.T) {
	cases := []struct{ flag, env, want string }{
		{"", "", DefaultOllamaURL},
		{"", "0.0.0.0", "http://127.0.0.1:11434"},
		{"", "127.0.0.1:9999", "http://127.0.0.1:9999"},
		{"http://gpu-box:11434/", "0.0.0.0", "http://gpu-box:11434"},
	}
	for _, c := range cases {
		t.Setenv("OLLAMA_HOST", c.env)
		got, err := ResolveURL(c.flag)
		if err != nil || got != c.want {
			t.Errorf("ResolveURL(%q) env=%q = %q, %v; want %q", c.flag, c.env, got, err, c.want)
		}
	}
}
