package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// DefaultOllamaURL is where `ollama serve` listens unless told otherwise.
const DefaultOllamaURL = "http://localhost:11434"

// systemPrompt tells the model the rules of the game. It deliberately says
// nothing about how the task will be graded.
const systemPrompt = `You are an agent operating a Linux shell inside a disposable container (usually Alpine Linux, with busybox tools and sh, not bash). Your job is to accomplish the goal you are given.

Each turn, reply with exactly one JSON object and nothing else:
{"thought": "<one or two sentences of reasoning>", "command": "<one shell command>", "done": false}

Rules:
- The command runs with sh -c. Pipes, redirects and && work. Do not use interactive programs (no editors, no pagers, nothing that waits for input).
- You will see the exit code, stdout and stderr of each command before choosing the next one.
- Inspect before you change things, and check your work after changing it.
- When the goal is fully accomplished and you have verified it, reply with "done": true and an empty "command".`

// decisionSchema is passed as Ollama's `format`, which constrains the model's
// output to JSON matching this schema (structured outputs). This works with any
// model, unlike tool calling, which small models often get wrong.
var decisionSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"thought": map[string]any{"type": "string"},
		"command": map[string]any{"type": "string"},
		"done":    map[string]any{"type": "boolean"},
	},
	"required": []string{"thought", "command", "done"},
}

// Ollama is a Policy backed by a model served by a local Ollama server.
// It holds no per-episode state, so one value can serve parallel episodes.
type Ollama struct {
	BaseURL        string       // e.g. http://localhost:11434
	Model          string       // e.g. mistral, qwen3:8b
	Client         *http.Client // its Timeout bounds one model reply
	MaxOutputChars int          // stdout/stderr shown to the model are cut to this
	ContextTokens  int          // num_ctx: how much conversation the model can see
	MaxRetries     int          // extra tries when the reply is not usable JSON
}

// NewOllama returns an Ollama policy with defaults suited to small models on
// a CPU: a generous per-reply timeout, short command output, and an 8k
// context window. Ollama's own default window is smaller and silently drops
// the start of the conversation (including the rules) when it overflows.
func NewOllama(baseURL, model string) *Ollama {
	return &Ollama{
		BaseURL:        strings.TrimRight(baseURL, "/"),
		Model:          model,
		Client:         &http.Client{Timeout: 10 * time.Minute},
		MaxOutputChars: 1500,
		ContextTokens:  8192,
		MaxRetries:     2,
	}
}

func (o *Ollama) Name() string { return "ollama:" + o.Model }

// chatMessage is one entry in Ollama's /api/chat "messages" list.
type chatMessage struct {
	Role    string `json:"role"` // system, user or assistant
	Content string `json:"content"`
}

// Next sends the whole conversation so far and parses the model's reply.
//
// The conversation is rebuilt from history on every call instead of being
// stored, which keeps Ollama stateless and safe to share between episodes.
// If the reply cannot be used (bad JSON, empty command), the model is told
// what was wrong and asked again, up to MaxRetries times.
func (o *Ollama) Next(ctx context.Context, goal string, history []Turn) (Decision, error) {
	msgs := BuildMessages(goal, history, o.MaxOutputChars)
	var lastErr error
	for attempt := 0; attempt <= o.MaxRetries; attempt++ {
		content, err := o.chat(ctx, msgs)
		if err != nil {
			// Server or network problem: retrying the same request rarely helps.
			return Decision{}, err
		}
		dec, perr := parseDecision(content)
		if perr == nil {
			return dec, nil
		}
		lastErr = perr
		msgs = append(msgs,
			chatMessage{Role: "assistant", Content: content},
			chatMessage{Role: "user", Content: "That reply could not be used: " + perr.Error() +
				`. Reply with one JSON object: {"thought": "...", "command": "...", "done": false}.`},
		)
	}
	return Decision{}, fmt.Errorf("%s gave no usable reply after %d tries: %w", o.Name(), o.MaxRetries+1, lastErr)
}

// BuildMessages turns the goal and history into a chat transcript:
// system rules, the goal, then for each turn the agent's decision (as
// assistant) followed by what the command printed (as user).
func BuildMessages(goal string, history []Turn, maxChars int) []chatMessage {
	msgs := []chatMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: "Goal: " + goal + "\n\nReply with your first command."},
	}
	for _, t := range history {
		prev, _ := json.Marshal(Decision{Thought: t.Thought, Command: t.Command})
		msgs = append(msgs,
			chatMessage{Role: "assistant", Content: string(prev)},
			chatMessage{Role: "user", Content: describeResult(t, maxChars) + "\n\nWhat next?"},
		)
	}
	return msgs
}

// describeResult is what the model "sees" after a command runs.
func describeResult(t Turn, maxChars int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit code: %d\n", t.Result.ExitCode)
	fmt.Fprintf(&b, "stdout:\n%s\n", orNone(clip(t.Result.Stdout, maxChars)))
	fmt.Fprintf(&b, "stderr:\n%s", orNone(clip(t.Result.Stderr, maxChars)))
	return b.String()
}

// clip keeps the end of long output, where errors and results usually are.
// The full output is still in trajectory.jsonl; this only limits what is sent
// back to the model so it does not fill its context window.
func clip(s string, max int) string {
	s = strings.TrimRight(s, "\n")
	if max <= 0 || len(s) <= max {
		return s
	}
	return fmt.Sprintf("[... %d earlier characters cut ...]\n%s", len(s)-max, s[len(s)-max:])
}

func orNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(empty)"
	}
	return s
}

// parseDecision checks the model's reply is a usable Decision.
func parseDecision(content string) (Decision, error) {
	var dec Decision
	if err := json.Unmarshal([]byte(strings.TrimSpace(content)), &dec); err != nil {
		return Decision{}, fmt.Errorf("reply is not valid JSON (%v)", err)
	}
	dec.Command = strings.TrimSpace(dec.Command)
	if dec.Done {
		// "done" wins: a command sent alongside it is ignored.
		dec.Command = ""
		return dec, nil
	}
	if dec.Command == "" {
		return Decision{}, errors.New(`"command" is empty but "done" is false`)
	}
	return dec, nil
}

// chat makes one non-streaming /api/chat call and returns the reply text.
func (o *Ollama) chat(ctx context.Context, msgs []chatMessage) (string, error) {
	body, err := json.Marshal(map[string]any{
		"model":    o.Model,
		"messages": msgs,
		"stream":   false,
		"format":   decisionSchema,
		"options":  map[string]any{"num_ctx": o.ContextTokens},
	})
	if err != nil {
		return "", err
	}
	var out struct {
		Message chatMessage `json:"message"`
	}
	if err := o.post(ctx, "/api/chat", body, &out); err != nil {
		return "", err
	}
	return out.Message.Content, nil
}

// Check confirms the server is reachable and the model is pulled, so a typo
// or a missing `ollama pull` fails before any container starts.
func (o *Ollama) Check(ctx context.Context) error {
	body, _ := json.Marshal(map[string]string{"model": o.Model})
	err := o.post(ctx, "/api/show", body, nil)
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusNotFound {
		return fmt.Errorf("model %q is not available in Ollama at %s (run: ollama pull %s)", o.Model, o.BaseURL, o.Model)
	}
	return err
}

// statusError is a non-200 reply from Ollama.
type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string { return fmt.Sprintf("ollama: %d: %s", e.code, e.msg) }

// post sends a JSON request and decodes a JSON reply into out (if non-nil).
func (o *Ollama) post(ctx context.Context, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.Client.Do(req)
	if err != nil {
		return fmt.Errorf("ollama at %s: %w (is `ollama serve` running?)", o.BaseURL, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("ollama: read reply: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// Ollama reports errors as {"error": "..."}.
		var e struct {
			Error string `json:"error"`
		}
		msg := strings.TrimSpace(string(raw))
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		return &statusError{code: resp.StatusCode, msg: msg}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("ollama: decode reply: %w", err)
	}
	return nil
}

// ResolveURL picks the Ollama address: the flag if given, else $OLLAMA_HOST,
// else localhost:11434. OLLAMA_HOST is often written without a scheme or port
// ("0.0.0.0", "127.0.0.1:11434"), so those are filled in, and the listen-on-
// everything address 0.0.0.0 is turned into one a client can connect to.
func ResolveURL(flagValue string) (string, error) {
	raw := strings.TrimSpace(flagValue)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
	}
	if raw == "" {
		return DefaultOllamaURL, nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("ollama url %q: %w", raw, err)
	}
	host, port := u.Hostname(), u.Port()
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	if port == "" {
		port = "11434"
	}
	u.Host = net.JoinHostPort(host, port)
	return strings.TrimRight(u.String(), "/"), nil
}
