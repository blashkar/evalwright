package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blashkar/evalwright/internal/openai"
)

const testKey = "sk-test-0123456789abcdef"

// fakeServer is an OpenAI-compatible server that answers chat requests
// with a fixed response and records their bodies.
type fakeServer struct {
	mu       sync.Mutex
	requests []map[string]any
	status   int    // if not 0, every request fails with this status
	stream   []byte // the response stream otherwise
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.requests = append(f.requests, body)
	status, stream := f.status, f.stream
	f.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"message":"rejected with %d","type":"invalid_request_error"}}`, status)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write(stream)
}

func (f *fakeServer) request(i int) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[i]
}

// newOpenAI returns a provider for a fake server that answers with stream.
func newOpenAI(t *testing.T, key string, stream []byte) (*fakeServer, *OpenAI) {
	t.Helper()
	f := &fakeServer{stream: stream}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := openai.NewClient(srv.URL+"/v1", key, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return f, &OpenAI{Client: c}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "openai", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Streams recorded from real servers, and vLLM's documented format, are
// read into the same answer, token counts and stop reason.
func TestOpenAIGenerateFixtures(t *testing.T) {
	tests := []struct {
		fixture                    string
		text                       string
		promptTokens, outputTokens int
		truncated                  bool
	}{
		{"ollama-v1-stop.sse", "The three primary colors are red, blue, and yellow.", 36, 13, false},
		{"ollama-v1-length.sse", "Here is the count from 1 to", 36, 8, true},
		// Without a usage block the token counts stay unmeasured.
		{"ollama-v1-no-usage.sse", "The three primary colors are red, blue, and yellow.", 0, 0, false},
		// The thinking isn't part of the answer the checks see.
		{"ollama-v1-reasoning.sse", "5", 23, 103, false},
		{"llamacpp-stop.sse", "5", 21, 136, false},
		// Cut off while still thinking: no answer at all.
		{"llamacpp-length.sse", "", 20, 8, true},
		{"vllm-stop.sse", "Red, yellow and blue.", 18, 6, false},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			_, o := newOpenAI(t, "", fixture(t, tt.fixture))
			resp, err := o.Generate(context.Background(), Request{Model: "m", Prompt: "hi"})
			if err != nil {
				t.Fatal(err)
			}
			if resp.Text != tt.text || resp.Truncated != tt.truncated {
				t.Errorf("Text = %q, Truncated = %v; want %q, %v", resp.Text, resp.Truncated, tt.text, tt.truncated)
			}
			m := resp.Metrics
			if m.PromptTokens != tt.promptTokens || m.OutputTokens != tt.outputTokens {
				t.Errorf("tokens = %d in, %d out; want %d, %d", m.PromptTokens, m.OutputTokens, tt.promptTokens, tt.outputTokens)
			}
			// Generation time isn't reported, so speed stays unmeasured.
			if m.GenerationDuration != 0 || m.TokensPerSecond() != 0 {
				t.Errorf("GenerationDuration = %s, want unmeasured", m.GenerationDuration)
			}
			if m.TimeToFirstToken <= 0 || m.TimeToFirstToken > resp.Latency {
				t.Errorf("TimeToFirstToken = %s, want it measured and within the latency %s", m.TimeToFirstToken, resp.Latency)
			}
		})
	}
}

// The server's model ID and backend fingerprint are recorded as it reports
// them, and left empty when it doesn't.
func TestOpenAIGenerateServedModel(t *testing.T) {
	for _, tt := range []struct{ fixture, served, backend string }{
		{"ollama-v1-stop.sse", "llama3.2:3b", "fp_ollama"},
		{"llamacpp-stop.sse", "tiny-model", "b13449-0e66caddc"},
		{"vllm-stop.sse", "example-org/example-model", ""},
	} {
		_, o := newOpenAI(t, "", fixture(t, tt.fixture))
		resp, err := o.Generate(context.Background(), Request{Model: "requested-name", Prompt: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.ServedModel != tt.served || resp.Backend != tt.backend {
			t.Errorf("%s: served %q, backend %q; want %q, %q", tt.fixture, resp.ServedModel, resp.Backend, tt.served, tt.backend)
		}
	}
}

// A served model ID that is a filesystem path keeps only its file name, so
// no user name or directory reaches results or baselines; a name with
// slashes is left alone.
func TestServedModelID(t *testing.T) {
	for in, want := range map[string]string{
		"/Users/someone/models/qwen3-0.6b.gguf":  "qwen3-0.6b.gguf",
		"/home/someone/models/Model-7B-Instruct": "Model-7B-Instruct",
		"~/models/x.gguf":                        "x.gguf",
		"./models/x.gguf":                        "x.gguf",
		`C:\Users\someone\models\x.gguf`:         "x.gguf",
		"C:/Users/someone/models/x.gguf":         "x.gguf",
		`models\x.gguf`:                          "x.gguf",
		"org/Model-7B-Instruct":                  "org/Model-7B-Instruct",
		"llama3.2:3b":                            "llama3.2:3b",
		"tiny-model":                             "tiny-model",
		"/models/qwen-dir/":                      "qwen-dir",
		`C:\models\qwen-dir\`:                    "qwen-dir",
		"/":                                      "",
		"":                                       "",
	} {
		if got := servedModelID(in); got != want {
			t.Errorf("servedModelID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOpenAIGenerateFails(t *testing.T) {
	// A recorded stream cut off after its first few events, as when the
	// connection drops part-way.
	recorded := fixture(t, "ollama-v1-stop.sse")
	end := bytes.Index(recorded, []byte(`" three"`))
	if end < 0 {
		t.Fatal("fixture changed: no chunk to cut before")
	}
	cut := recorded[:bytes.LastIndex(recorded[:end], []byte("\n\n"))+2]

	for _, tt := range []struct {
		name    string
		stream  []byte
		wantErr string
	}{
		{"cut off", cut, "the response ended before the model finished"},
		{"error event", fixture(t, "error-midstream.sse"), "the model ran out of memory"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, o := newOpenAI(t, "", tt.stream)
			_, err := o.Generate(context.Background(), Request{Model: "m", Prompt: "hi"})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestOpenAIGenerateSends(t *testing.T) {
	fake, o := newOpenAI(t, "", fixture(t, "vllm-stop.sse"))
	opts := map[string]any{"temperature": 0.7, "seed": 8, "max_tokens": 64, "stop": []any{"END"}}
	if _, err := o.Generate(context.Background(), Request{Model: "org/Model-7B", System: "Be brief.", Prompt: "Colors?", Options: opts}); err != nil {
		t.Fatal(err)
	}
	got := fake.request(0)
	msgs, _ := got["messages"].([]any)
	if got["model"] != "org/Model-7B" || len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" {
		t.Errorf("request = %v", got)
	}
	// The shared settings are the API's own names, so they are sent as written.
	if got["temperature"] != 0.7 || got["seed"] != float64(8) || got["max_tokens"] != float64(64) || fmt.Sprint(got["stop"]) != "[END]" {
		t.Errorf("request = %v, want the options as top-level fields", got)
	}

	if _, err := o.Generate(context.Background(), Request{Model: "m", Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := fake.request(1)["messages"].([]any); len(msgs) != 1 {
		t.Errorf("messages = %v, want no empty system message", msgs)
	}
}

func TestOpenAICheck(t *testing.T) {
	_, o := newOpenAI(t, "", nil)
	tests := []struct {
		options string // YAML-like, decoded as JSON here
		wantErr []string
	}{
		{`{"temperature": 0.7, "top_p": 0.9, "seed": 7, "max_tokens": 64, "stop": ["END"]}`, nil},
		{`{"max_completion_tokens": 64}`, nil},
		{`{"top_k": 20, "num_ctx": 4096}`, []string{
			"options.num_ctx: an OpenAI-compatible server can't be sent it; it can send only temperature",
			"options.top_k: an OpenAI-compatible server can't be sent it",
		}},
		{`{"num_predict": 64}`, []string{"options.num_predict: an OpenAI-compatible server can't be sent it; use max_tokens"}},
		// Ollama's -1 means no limit; the API wants a positive count.
		{`{"max_tokens": -1}`, []string{"options.max_tokens must be a whole number of at least 1, got -1"}},
		{`{"max_tokens": 0}`, []string{"options.max_tokens must be a whole number of at least 1, got 0"}},
		{`{"max_completion_tokens": 2.5}`, []string{"options.max_completion_tokens must be a whole number of at least 1, got 2.5"}},
		{`{"max_tokens": "many"}`, []string{"options.max_tokens must be a whole number of at least 1, got many"}},
	}
	for _, tt := range tests {
		var opts map[string]any
		if err := json.Unmarshal([]byte(tt.options), &opts); err != nil {
			t.Fatal(err)
		}
		err := o.Check(opts)
		if len(tt.wantErr) == 0 {
			if err != nil {
				t.Errorf("%s: %v", tt.options, err)
			}
			continue
		}
		for _, want := range tt.wantErr {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error = %v, want it to contain %q", tt.options, err, want)
			}
		}
	}

	if err := (&OpenAI{}).Check(nil); err == nil || !strings.Contains(err.Error(), "set EVALWRIGHT_OPENAI_BASE_URL") {
		t.Errorf("unconfigured: error = %v, want it to say how to configure the server", err)
	}
}

// Prepare and Warm send a one-token request with the suite's options, under
// the name the suite used for the token limit.
func TestOpenAIPrepareAndWarm(t *testing.T) {
	fake, o := newOpenAI(t, "", fixture(t, "vllm-stop.sse"))
	opts := map[string]any{"temperature": 0.7, "max_completion_tokens": 256}
	if _, err := o.Prepare(context.Background(), "m", opts); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Warm(context.Background(), "m", map[string]any{"seed": 7}); err != nil {
		t.Fatal(err)
	}
	if got := fake.request(0); got["max_completion_tokens"] != float64(1) || got["max_tokens"] != nil || got["temperature"] != 0.7 {
		t.Errorf("Prepare sent %v, want max_completion_tokens 1 and the suite's other options", got)
	}
	if got := fake.request(1); got["max_tokens"] != float64(1) || got["seed"] != float64(7) {
		t.Errorf("Warm sent %v, want max_tokens 1 and the suite's options", got)
	}
	if opts["max_completion_tokens"] != 256 {
		t.Errorf("suite options changed to %v", opts)
	}
}

func TestOpenAIPrepareErrors(t *testing.T) {
	tests := []struct {
		status  int
		key     string
		wantErr string
	}{
		{http.StatusUnauthorized, "", "the server requires an API key; set EVALWRIGHT_OPENAI_API_KEY"},
		{http.StatusUnauthorized, testKey, "the server refused the API key in EVALWRIGHT_OPENAI_API_KEY"},
		{http.StatusForbidden, testKey, "the server refused the API key"},
		{http.StatusNotFound, "", `doesn't serve model "m", or the URL lacks the API prefix, such as /v1`},
		// The server's message usually names the setting; the list says what was sent.
		{http.StatusBadRequest, "", "rejected a request with the suite's options (max_tokens=1, temperature=hot): rejected with 400"},
	}
	for _, tt := range tests {
		fake, o := newOpenAI(t, tt.key, nil)
		fake.status = tt.status
		_, err := o.Prepare(context.Background(), "m", map[string]any{"temperature": "hot"})
		if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("HTTP %d: error = %v, want %q", tt.status, err, tt.wantErr)
		}
	}

	// A server that isn't running.
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c, err := openai.NewClient(srv.URL+"/v1", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&OpenAI{Client: c}).Prepare(context.Background(), "m", nil); err == nil || !strings.Contains(err.Error(), "cannot reach the server") {
		t.Errorf("server down: error = %v", err)
	}
}

// stuck accepts a request and never answers it, until the client gives up.
// It reads the body first: until then the server can't notice the client
// leaving, and closing the test server would wait for it forever.
func stuck(_ http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	<-r.Context().Done()
}

// The check before the run is a generation request, so a server that never
// answers it must not hang the run: it is limited by Timeout (--timeout).
func TestOpenAIPrepareTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(stuck))
	t.Cleanup(srv.Close)
	c, err := openai.NewClient(srv.URL+"/v1", "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	o := &OpenAI{Client: c, Timeout: 200 * time.Millisecond}

	start := time.Now()
	_, err = o.Prepare(context.Background(), "m", nil)
	if err == nil || err.Error() != "the check before the run timed out after 200ms" {
		t.Errorf("error = %v, want a timeout", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("Prepare took %s, want about 200ms", took)
	}

	// Ctrl-C is a cancellation, not a timeout.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := o.Prepare(ctx, "m", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: error = %v, want context.Canceled", err)
	}
}

// scripted answers each request with the next of its responses, and
// repeats the last one once they run out.
type scripted struct {
	mu        sync.Mutex
	responses []http.HandlerFunc
	requests  int
}

func (s *scripted) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	s.mu.Lock()
	respond := s.responses[min(s.requests, len(s.responses)-1)]
	s.requests++
	s.mu.Unlock()
	respond(w, r)
}

func (s *scripted) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// refuse turns a request away with status, asking to retry after
// retryAfter if it isn't empty.
func refuse(status int, retryAfter string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"message":"refused with %d"}}`, status)
	}
}

func answer(stream []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(stream) }
}

// newRetrying returns a provider for a server with the given responses.
// It doesn't wait between attempts: it records the waits in *waits, with
// jitter fixed at half.
func newRetrying(t *testing.T, responses ...http.HandlerFunc) (*scripted, *OpenAI, *[]time.Duration) {
	t.Helper()
	s := &scripted{responses: responses}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	c, err := openai.NewClient(srv.URL+"/v1", "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	waits := &[]time.Duration{}
	return s, &OpenAI{
		Client: c,
		sleep:  func(_ context.Context, d time.Duration) error { *waits = append(*waits, d); return nil },
		jitter: func() float64 { return 0.5 },
	}, waits
}

func TestOpenAIRetries(t *testing.T) {
	const slow = 150 * time.Millisecond
	stream := fixture(t, "vllm-stop.sse")
	s, o, waits := newRetrying(t,
		func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(slow) // a slow refusal must not count as latency
			refuse(http.StatusTooManyRequests, "7")(w, r)
		},
		refuse(http.StatusServiceUnavailable, ""),
		refuse(http.StatusBadGateway, ""),
		answer(stream),
	)
	resp, err := o.Generate(context.Background(), Request{Model: "m", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "Red, yellow and blue." || resp.Attempts != 4 || s.count() != 4 {
		t.Errorf("response = %+v after %d requests, want the answer on attempt 4", resp, s.count())
	}
	// Retry-After as asked; then 2s and 4s backoffs, half fixed and half jitter.
	if want := []time.Duration{7 * time.Second, 1500 * time.Millisecond, 3 * time.Second}; !slices.Equal(*waits, want) {
		t.Errorf("waits = %v, want %v", *waits, want)
	}
	if resp.Latency >= slow || resp.Metrics.TimeToFirstToken >= slow {
		t.Errorf("latency %s, first token %s: want the answered attempt's only", resp.Latency, resp.Metrics.TimeToFirstToken)
	}
}

func TestOpenAINotRetried(t *testing.T) {
	stream := fixture(t, "vllm-stop.sse")
	for _, tt := range []struct {
		name  string
		first http.HandlerFunc
	}{
		{"bad request", refuse(http.StatusBadRequest, "")},
		{"unauthorized", refuse(http.StatusUnauthorized, "")},
		{"not implemented", refuse(http.StatusNotImplemented, "")},
		// The answer had started: retrying would hide a failing server.
		{"error part-way through the stream", answer(fixture(t, "error-midstream.sse"))},
	} {
		s, o, waits := newRetrying(t, tt.first, answer(stream))
		resp, err := o.Generate(context.Background(), Request{Model: "m", Prompt: "hi"})
		if err == nil || resp.Attempts != 1 || s.count() != 1 || len(*waits) != 0 {
			t.Errorf("%s: err = %v, %d attempts, %d requests, waits %v; want one failed attempt", tt.name, err, resp.Attempts, s.count(), *waits)
		}
	}
}

func TestOpenAIRetryGivesUp(t *testing.T) {
	s, o, waits := newRetrying(t, refuse(http.StatusServiceUnavailable, ""))
	resp, err := o.Generate(context.Background(), Request{Model: "m", Prompt: "hi"})
	if err == nil || !strings.Contains(err.Error(), "refused with 503 (HTTP 503) (gave up after 5 attempts)") {
		t.Errorf("error = %v, want the server's message and the attempts", err)
	}
	if resp.Attempts != maxAttempts || s.count() != maxAttempts || len(*waits) != maxAttempts-1 {
		t.Errorf("%d attempts, %d requests, waits %v", resp.Attempts, s.count(), *waits)
	}
}

// A wait that would outlast the request's time limit fails at once, and
// says so, rather than ending in a timeout later. That includes one too
// long for a Duration, which must not wrap around to an immediate retry.
func TestOpenAIRetryPastDeadline(t *testing.T) {
	for retryAfter, want := range map[string]string{
		"30":                      "the server asked to retry after 30s, past the time limit",
		"9300000000":              "past the time limit",
		"99999999999999999999999": "past the time limit",
		// A date's wait has a fraction of a second, which isn't shown.
		time.Now().Add(time.Hour).UTC().Format(http.TimeFormat): "past the time limit",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		s, o, waits := newRetrying(t, refuse(http.StatusTooManyRequests, retryAfter))
		_, err := o.Generate(ctx, Request{Model: "m", Prompt: "hi"})
		cancel()
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), ".") {
			t.Errorf("Retry-After %s: error = %v, want %q in whole seconds", retryAfter, err, want)
		}
		if s.count() != 1 || len(*waits) != 0 {
			t.Errorf("Retry-After %s: %d requests, waits %v; want no retry", retryAfter, s.count(), *waits)
		}
	}
}

// Ctrl-C while waiting to retry stops at once, with the real sleep.
func TestOpenAIRetryCancelled(t *testing.T) {
	_, o, _ := newRetrying(t, refuse(http.StatusTooManyRequests, "60"))
	o.sleep = nil
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	if _, err := o.Generate(ctx, Request{Model: "m", Prompt: "hi"}); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %s, want it to stop at once", took)
	}
}

// The check before the run and the warm-up retry too: one 429 there
// shouldn't fail the whole run.
func TestOpenAIPrepareAndWarmRetry(t *testing.T) {
	stream := fixture(t, "vllm-stop.sse")
	s, o, _ := newRetrying(t,
		refuse(http.StatusTooManyRequests, ""), answer(stream),
		refuse(http.StatusServiceUnavailable, ""), answer(stream),
	)
	if _, err := o.Prepare(context.Background(), "m", nil); err != nil {
		t.Errorf("Prepare: %v", err)
	}
	if _, err := o.Warm(context.Background(), "m", nil); err != nil {
		t.Errorf("Warm: %v", err)
	}
	if s.count() != 4 {
		t.Errorf("%d requests, want each retried once", s.count())
	}
}

// redirect sends every request to target, whatever host its URL names, so
// a client can be configured with a remote-looking URL in a test.
type redirect struct{ target *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.target.Scheme, r.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

func TestOpenAIWarnsKeyInPlainText(t *testing.T) {
	srv := httptest.NewServer(&fakeServer{stream: fixture(t, "vllm-stop.sse")})
	t.Cleanup(srv.Close)
	target, _ := url.Parse(srv.URL)
	hc := &http.Client{Transport: redirect{target}}

	for _, tt := range []struct {
		url, key string
		warn     bool
	}{
		{"http://llm.example.com/v1", testKey, true},
		{"https://llm.example.com/v1", testKey, false},
		{"http://llm.example.com/v1", "", false},
	} {
		c, err := openai.NewClient(tt.url, tt.key, hc)
		if err != nil {
			t.Fatal(err)
		}
		var warn bytes.Buffer
		o := &OpenAI{Client: c, Warn: &warn}
		for range 2 { // warned once, however many models are prepared
			if _, err := o.Prepare(context.Background(), "m", nil); err != nil {
				t.Fatal(err)
			}
		}
		want := 0
		if tt.warn {
			want = 1
		}
		got := warn.String()
		if strings.Count(got, "warning:") != want {
			t.Errorf("%s (key set: %v): warnings = %q, want %d", tt.url, tt.key != "", got, want)
		}
		if strings.Contains(got, testKey) {
			t.Errorf("the warning shows the key: %q", got)
		}
	}
}

// The key must not reach anything Generate returns, even when the server
// repeats the request's headers in its error.
func TestOpenAIErrorsNeverShowKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"error":{"message":"upstream failed for %s"}}`, r.Header.Get("Authorization"))
	}))
	t.Cleanup(srv.Close)
	c, err := openai.NewClient(srv.URL+"/v1", testKey, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	// A 500 is retried, so the final error is from the last attempt.
	noWait := func(context.Context, time.Duration) error { return nil }
	_, err = (&OpenAI{Client: c, sleep: noWait}).Generate(context.Background(), Request{Model: "m", Prompt: "hi"})
	if err == nil || strings.Contains(err.Error(), testKey) || !strings.Contains(err.Error(), "[redacted]") {
		t.Errorf("error = %v, want the server's message with the key redacted", err)
	}
}
