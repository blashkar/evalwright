package openai

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
)

// Message is one turn of a chat conversation.
type Message struct {
	Role    string `json:"role"` // "system", "user" or "assistant"
	Content string `json:"content"`
}

// ChatRequest asks a model to continue a conversation.
type ChatRequest struct {
	Model    string
	Messages []Message
	// Parameters are sent as top-level fields of the request, such as
	// temperature, seed and max_tokens. They must not include model,
	// messages, stream or stream_options, which Chat sets.
	Parameters map[string]any
}

// Chunk is one event of a streamed chat completion. The last chunks carry
// the finish reason and, if the server reports it, the token usage.
type Chunk struct {
	// Model is the ID of the model that answered, as the server names it.
	// It can differ from the one requested, for example behind a router.
	Model string `json:"model"`
	// SystemFingerprint identifies the server's backend configuration, if
	// the server reports it.
	SystemFingerprint string   `json:"system_fingerprint"`
	Choices           []Choice `json:"choices"`
	Usage             *Usage   `json:"usage"`
}

// Choice is one choice of a Chunk; evalwright asks for one.
type Choice struct {
	Delta Delta `json:"delta"`
	// FinishReason is set on the choice's last chunk: "stop" when the model
	// finished, "length" when it reached the token limit.
	FinishReason string `json:"finish_reason"`
}

// Delta is the text a chunk adds.
type Delta struct {
	Content string `json:"content"`
	// Servers stream a reasoning model's thinking separately from its
	// answer, under one of these names.
	ReasoningContent string `json:"reasoning_content"`
	Reasoning        string `json:"reasoning"`
}

// Usage counts a completion's tokens.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// Chat streams a chat completion, calling fn for each chunk as it arrives.
// It returns an error if the stream ends before the model is done: before
// a finish reason or the closing [DONE].
func (c *Client) Chat(ctx context.Context, req ChatRequest, fn func(Chunk) error) error {
	body := maps.Clone(req.Parameters)
	if body == nil {
		body = map[string]any{}
	}
	body["model"] = req.Model
	body["messages"] = req.Messages
	body["stream"] = true
	// Without this, servers send no token counts when streaming.
	body["stream_options"] = map[string]any{"include_usage": true}

	resp, err := c.do(ctx, http.MethodPost, "/chat/completions", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	finished := false
	err = c.stream(resp.Body, func(ch Chunk) error {
		for _, choice := range ch.Choices {
			finished = finished || choice.FinishReason != ""
		}
		return fn(ch)
	})
	switch {
	case errors.Is(err, errDone):
		return nil
	case err != nil:
		return err
	case !finished:
		return errors.New("the response ended before the model finished")
	}
	// A server that sends a finish reason but no closing [DONE] still
	// finished the answer.
	return nil
}

// errDone marks the closing "data: [DONE]" event.
var errDone = errors.New("done")

// stream reads a server-sent event stream and calls fn for each data
// event, until "[DONE]", which it reports as errDone. Comments (lines
// starting with ":") and other fields are ignored. An event carrying an
// error object is returned as an *APIError, with the key redacted.
func (c *Client) stream(body io.Reader, fn func(Chunk) error) error {
	sc := bufio.NewScanner(body)
	// A chunk is usually small, but a server may send a long one at once.
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return errDone
		}
		if msg := errorMessage([]byte(data)); msg != "" {
			return &APIError{Message: c.redact(msg)}
		}
		var ch Chunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			return fmt.Errorf("decoding the response stream: %w", err)
		}
		if err := fn(ch); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("reading the response stream: %w", err)
	}
	return nil
}

// Model is one model a server serves.
type Model struct {
	ID string `json:"id"`
}

// Models lists the models the server serves.
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	resp, err := c.do(ctx, http.MethodGet, "/models", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Data []Model `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decoding the model list: %w", err)
	}
	return out.Data, nil
}
