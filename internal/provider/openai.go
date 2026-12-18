package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blashkar/evalwright/internal/openai"
	"github.com/blashkar/evalwright/internal/suite"
)

// OpenAI runs models on a server that implements the OpenAI-compatible
// chat completions API.
type OpenAI struct {
	// Client is nil if no server is configured; Check then says how to
	// configure one.
	Client *openai.Client
	// Warn receives warnings about the configuration, such as an API key
	// sent unencrypted. May be nil.
	Warn io.Writer
	// Timeout limits Prepare's request, which, unlike checking that an
	// Ollama model is installed, is a generation that a busy or stuck
	// server may never answer. Zero means no limit. Warm and Generate are
	// limited by the runner instead.
	Timeout time.Duration

	warnOnce sync.Once
}

var (
	_ Provider = (*OpenAI)(nil)
	_ Checker  = (*OpenAI)(nil)
	_ Preparer = (*OpenAI)(nil)
	_ Warmer   = (*OpenAI)(nil)
)

// openaiOptions are the options the provider can send: the shared
// settings, whose names are the API's own. Anything else is rejected
// rather than dropped, so a suite never measures something other than
// what it says.
var openaiOptions = []string{"temperature", "top_p", "seed", "max_tokens", "max_completion_tokens", "stop"}

// Check implements Checker.
func (o *OpenAI) Check(options map[string]any) error {
	if o.Client == nil {
		return fmt.Errorf("set %s to the server's base URL, for example http://127.0.0.1:8080/v1", openai.BaseURLEnv)
	}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(options)) {
		switch v := options[name]; {
		case !slices.Contains(openaiOptions, name):
			hint := "it can send only temperature, top_p, seed, max_tokens (or max_completion_tokens) and stop"
			if name == "num_predict" {
				hint = "use max_tokens"
			}
			errs = append(errs, fmt.Errorf("options.%s: an OpenAI-compatible server can't be sent it; %s", name, hint))
		case name == "max_tokens" || name == "max_completion_tokens":
			// Unlike Ollama's num_predict, where -1 means no limit, the API
			// only accepts a positive count.
			if n, ok := suite.WholeNumber(v); !ok || n < 1 {
				errs = append(errs, fmt.Errorf("options.%s must be a whole number of at least 1, got %v", name, v))
			}
		}
	}
	return errors.Join(errs...)
}

// Generate implements Provider. The response is streamed, so cancelling ctx
// stops generation immediately instead of waiting for the model to finish.
func (o *OpenAI) Generate(ctx context.Context, req Request) (Response, error) {
	msgs := make([]openai.Message, 0, 2)
	if req.System != "" {
		msgs = append(msgs, openai.Message{Role: "system", Content: req.System})
	}
	msgs = append(msgs, openai.Message{Role: "user", Content: req.Prompt})

	start := time.Now()
	var text strings.Builder
	var m Metrics
	truncated := false
	var served, backend string
	err := o.Client.Chat(ctx, openai.ChatRequest{Model: req.Model, Messages: msgs, Parameters: req.Options},
		func(ch openai.Chunk) error {
			if served == "" {
				served = servedModelID(ch.Model)
			}
			if backend == "" {
				backend = ch.SystemFingerprint
			}
			for _, c := range ch.Choices {
				// A reasoning model's first tokens are its thinking, which
				// also keeps the user waiting, so either counts.
				d := c.Delta
				if m.TimeToFirstToken == 0 && (d.Content != "" || d.ReasoningContent != "" || d.Reasoning != "") {
					m.TimeToFirstToken = time.Since(start)
				}
				text.WriteString(d.Content)
				// "length" means generation hit max_tokens or the context
				// length; the answer is cut off, not finished.
				truncated = truncated || c.FinishReason == "length"
			}
			// Servers that report usage do so in the last chunk. They don't
			// report how long generation took, so tokens per second stays
			// unmeasured: timing it here would include the network.
			if u := ch.Usage; u != nil {
				m.PromptTokens, m.OutputTokens = u.PromptTokens, u.CompletionTokens
			}
			return nil
		})
	if err != nil {
		return Response{}, err
	}
	return Response{
		Text: text.String(), Latency: time.Since(start), Truncated: truncated,
		ServedModel: served, Backend: backend, Metrics: m,
	}, nil
}

// servedModelID returns the model ID a server reported, reduced to its
// file name if it is a filesystem path. Servers that load a model from a
// file or folder, such as the llama.cpp server without --alias, report
// its path, and the ID ends up in results and in baselines that users
// commit, where a path would reveal a user name and directory layout.
// The file name still tells one model from another. An ID that only
// contains slashes, like org/Model-7B-Instruct, is a name, not a path.
func servedModelID(id string) string {
	if !looksLikePath(id) {
		return id
	}
	// A folder may be named with a trailing separator: its name is the
	// last part before it. A bare "/" names nothing, so nothing is recorded.
	id = strings.TrimRight(id, `/\`)
	return id[strings.LastIndexAny(id, `/\`)+1:]
}

// looksLikePath reports whether id is an absolute, home-relative or
// relative filesystem path on Unix or Windows.
func looksLikePath(id string) bool {
	switch {
	case strings.ContainsRune(id, '\\'),
		strings.HasPrefix(id, "/"),
		strings.HasPrefix(id, "~/"),
		strings.HasPrefix(id, "./"),
		strings.HasPrefix(id, "../"):
		return true
	}
	// A drive path: C:/models or C:\models.
	return len(id) >= 3 && isLetter(id[0]) && id[1] == ':' && id[2] == '/'
}

func isLetter(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

// Prepare implements Preparer. It sends a one-token request with the
// suite's options, so a wrong URL, key or model name, or an option the
// server rejects, fails the run before any case runs.
func (o *OpenAI) Prepare(ctx context.Context, model string, options map[string]any) (ModelInfo, error) {
	if o.Timeout <= 0 {
		return ModelInfo{}, o.probe(ctx, model, options)
	}
	probeCtx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	err := o.probe(probeCtx, model, options)
	// Only this limit's own expiry is a timeout; Ctrl-C stays a cancellation.
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return ModelInfo{}, fmt.Errorf("the check before the run timed out after %s", o.Timeout)
	}
	return ModelInfo{}, err
}

// Warm implements Warmer. It repeats Prepare's request just before the
// model's cases run: a server that loads a model on its first request
// loads it now, so the load isn't counted in the first case's latency.
func (o *OpenAI) Warm(ctx context.Context, model string, options map[string]any) (LoadInfo, error) {
	return LoadInfo{}, o.probe(ctx, model, options)
}

// probe sends a request for one token with the suite's options, and
// explains a failure in terms of what to fix.
func (o *OpenAI) probe(ctx context.Context, model string, options map[string]any) error {
	o.warnOnce.Do(func() {
		if o.Warn != nil && o.Client.KeyInPlainText() {
			fmt.Fprintf(o.Warn, "warning: %s is sent unencrypted to %s, over http to another machine; use https if the network isn't trusted\n",
				openai.APIKeyEnv, o.Client.BaseURL())
		}
	})

	params := maps.Clone(options)
	if params == nil {
		params = map[string]any{}
	}
	limit := "max_tokens"
	if _, ok := params["max_completion_tokens"]; ok {
		limit = "max_completion_tokens"
	}
	params[limit] = 1
	req := openai.ChatRequest{Model: model, Messages: []openai.Message{{Role: "user", Content: "Say OK."}}, Parameters: params}
	err := o.Client.Chat(ctx, req, func(openai.Chunk) error { return nil })

	switch openai.StatusCode(err) {
	case 0:
		return err
	case http.StatusUnauthorized, http.StatusForbidden:
		if !o.Client.HasKey() {
			return fmt.Errorf("the server requires an API key; set %s: %w", openai.APIKeyEnv, err)
		}
		return fmt.Errorf("the server refused the API key in %s: %w", openai.APIKeyEnv, err)
	case http.StatusNotFound:
		return fmt.Errorf("the server at %s doesn't serve model %q, or the URL lacks the API prefix, such as /v1: %w",
			o.Client.BaseURL(), model, err)
	case http.StatusBadRequest:
		return fmt.Errorf("the server rejected a request with the suite's options (%s): %w", describe(params), err)
	default:
		return err
	}
}

// describe lists options as "name=value", sorted by name.
func describe(options map[string]any) string {
	parts := make([]string, 0, len(options))
	for _, name := range slices.Sorted(maps.Keys(options)) {
		parts = append(parts, fmt.Sprintf("%s=%v", name, options[name]))
	}
	return strings.Join(parts, ", ")
}
