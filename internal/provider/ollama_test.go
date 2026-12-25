package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blashkar/evalwright/internal/ollama"
)

// fakeOllama is an in-memory Ollama server that knows about a set of
// installed models and records the chat requests it receives.
type fakeOllama struct {
	mu        sync.Mutex
	installed map[string]bool
	chats     []map[string]any
	loads     []map[string]any // bodies of load requests
	// doneReason is the final chat chunk's done_reason; "stop" if empty.
	doneReason string
}

func (f *fakeOllama) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	model, _ := body["model"].(string)

	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/api/show":
		// Like Ollama, a model named without a tag means its :latest tag.
		if !f.installed[model] && !f.installed[model+":latest"] {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"error":"model '%s' not found"}`, model)
			return
		}
		fmt.Fprint(w, `{"details":{"family":"llama","parameter_size":"3.2B","quantization_level":"Q4_K_M"},`+
			`"parameters":"temperature                    0.7\nstop                           \"<|eot_id|>\"\ntop_k                          20"}`)
	case "/api/tags":
		var models []map[string]string
		for m := range f.installed {
			models = append(models, map[string]string{"name": m, "digest": "digest-of-" + m})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"models": models})
	case "/api/version":
		fmt.Fprint(w, `{"version":"0.32.15"}`)
	case "/api/ps":
		// Loaded models are listed by their full name, with the tag.
		var models []map[string]any
		for _, l := range f.loads {
			name, _ := l["model"].(string)
			if !strings.Contains(name, ":") {
				name += ":latest"
			}
			models = append(models, map[string]any{"name": name, "size": 4000, "size_vram": 3000, "context_length": 8192})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"models": models})
	case "/api/pull":
		fmt.Fprintln(w, `{"status":"pulling manifest"}`)
		fmt.Fprintln(w, `{"status":"pulling abc","digest":"sha256:abc","total":2000000000,"completed":1000000000}`)
		fmt.Fprintln(w, `{"status":"pulling abc","digest":"sha256:abc","total":2000000000,"completed":2000000000}`)
		fmt.Fprintln(w, `{"status":"success"}`)
		f.installed[model] = true
	case "/api/chat":
		if msgs, _ := body["messages"].([]any); len(msgs) == 0 {
			f.loads = append(f.loads, body)
			fmt.Fprint(w, `{"done":true,"done_reason":"load"}`)
			return
		}
		f.chats = append(f.chats, body)
		fmt.Fprintln(w, `{"message":{"role":"assistant","content":"Par"},"done":false}`)
		fmt.Fprintln(w, `{"message":{"role":"assistant","content":"is"},"done":false}`)
		reason := f.doneReason
		if reason == "" {
			reason = "stop"
		}
		fmt.Fprintf(w, `{"message":{"role":"assistant","content":""},"done":true,"done_reason":%q,"prompt_eval_count":12,"prompt_eval_duration":3000000,"eval_count":2,"eval_duration":40000000}`+"\n", reason)
	default:
		http.NotFound(w, r)
	}
}

// The fake's state is written by the server goroutine, so tests read it under the lock.
func (f *fakeOllama) chat(i int) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.chats[i]
}

func (f *fakeOllama) isInstalled(model string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.installed[model]
}

func (f *fakeOllama) loaded() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loads
}

func newFakeOllama(t *testing.T, installed ...string) (*fakeOllama, *ollama.Client) {
	t.Helper()
	f := &fakeOllama{installed: map[string]bool{}}
	for _, m := range installed {
		f.installed[m] = true
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := ollama.NewClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func TestOllamaGenerate(t *testing.T) {
	fake, client := newFakeOllama(t, "llama3.2:3b")
	o := &Ollama{Client: client}

	resp, err := o.Generate(context.Background(), Request{
		Model:   "llama3.2:3b",
		System:  "Be brief.",
		Prompt:  "Capital of France?",
		Options: map[string]any{"temperature": 0},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.Text != "Paris" {
		t.Errorf("Text = %q, want streamed chunks joined into Paris", resp.Text)
	}
	if resp.Truncated {
		t.Error(`Truncated = true for done_reason "stop"`)
	}
	m := resp.Metrics
	if m.PromptTokens != 12 || m.PromptDuration != 3*time.Millisecond || m.OutputTokens != 2 || m.GenerationDuration != 40*time.Millisecond {
		t.Errorf("Metrics = %+v, want the counts and durations from the final chunk", m)
	}
	if m.TimeToFirstToken <= 0 || m.TimeToFirstToken > resp.Latency {
		t.Errorf("TimeToFirstToken = %s, want it measured and within the latency %s", m.TimeToFirstToken, resp.Latency)
	}
	if tps := m.TokensPerSecond(); tps != 50 {
		t.Errorf("TokensPerSecond = %v, want 2 tokens / 40ms = 50", tps)
	}

	got := fake.chat(0)
	msgs := got["messages"].([]any)
	if len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" || msgs[1].(map[string]any)["content"] != "Capital of France?" {
		t.Errorf("messages sent = %v", msgs)
	}
	if got["options"].(map[string]any)["temperature"] != 0.0 {
		t.Errorf("options sent = %v", got["options"])
	}
}

func TestOllamaGenerateTruncated(t *testing.T) {
	fake, client := newFakeOllama(t, "m")
	fake.doneReason = "length"
	resp, err := (&Ollama{Client: client}).Generate(context.Background(), Request{Model: "m", Prompt: "Write an essay."})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Truncated || resp.Text != "Paris" {
		t.Errorf("response = %+v, want the cut-off text, marked truncated", resp)
	}
}

func TestOllamaGenerateOmitsEmptySystem(t *testing.T) {
	fake, client := newFakeOllama(t, "m")
	if _, err := (&Ollama{Client: client}).Generate(context.Background(), Request{Model: "m", Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	if msgs := fake.chat(0)["messages"].([]any); len(msgs) != 1 {
		t.Errorf("sent %d messages, want only the user message", len(msgs))
	}
}

func TestOllamaPrepare(t *testing.T) {
	t.Run("installed", func(t *testing.T) {
		_, client := newFakeOllama(t, "llama3.2:3b", "qwen3:latest")
		info, err := (&Ollama{Client: client}).Prepare(context.Background(), "llama3.2:3b", nil)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		want := ModelInfo{
			Digest: "digest-of-llama3.2:3b", Family: "llama", ParameterSize: "3.2B", Quantization: "Q4_K_M",
			Defaults: map[string]any{"temperature": 0.7, "top_k": 20.0}, Engine: "ollama 0.32.15",
		}
		if !reflect.DeepEqual(info, want) {
			t.Errorf("info = %+v, want %+v", info, want)
		}
		// A model named without a tag is installed as :latest.
		if info, err := (&Ollama{Client: client}).Prepare(context.Background(), "qwen3", nil); err != nil || info.Digest != "digest-of-qwen3:latest" {
			t.Errorf("untagged model: info = %+v, err = %v", info, err)
		}
	})

	t.Run("missing without pull", func(t *testing.T) {
		_, client := newFakeOllama(t)
		_, err := (&Ollama{Client: client}).Prepare(context.Background(), "llama3.2:1b", nil)
		if err == nil || !strings.Contains(err.Error(), "ollama pull llama3.2:1b") {
			t.Errorf("error = %v, want a hint to pull the model", err)
		}
	})

	t.Run("missing with pull", func(t *testing.T) {
		fake, client := newFakeOllama(t)
		var log bytes.Buffer
		o := &Ollama{Client: client, AutoPull: true, Log: &log}
		info, err := o.Prepare(context.Background(), "llama3.2:1b", nil)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if !fake.isInstalled("llama3.2:1b") || info.Digest != "digest-of-llama3.2:1b" {
			t.Error("model was not pulled")
		}
		for _, want := range []string{"Pulling llama3.2:1b", " 50% of 2.0 GB", "100% of 2.0 GB"} {
			if !strings.Contains(log.String(), want) {
				t.Errorf("log missing %q:\n%s", want, log.String())
			}
		}
	})
}

// Each check before a run is limited by Timeout, so a server that accepts
// connections but never answers fails the run instead of hanging it. A
// download isn't limited.
func TestOllamaPrepareTimeout(t *testing.T) {
	const limit = 100 * time.Millisecond
	// server answers every request, except that hang never answers and
	// pullFor makes a download take that long.
	server := func(t *testing.T, hang string, pullFor time.Duration) *ollama.Client {
		var installed atomic.Bool // the server answers on another goroutine
		installed.Store(pullFor == 0)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body) // or the server's Close waits for it
			if r.URL.Path == hang {
				<-r.Context().Done()
				return
			}
			switch r.URL.Path {
			case "/api/show":
				if !installed.Load() {
					http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
					return
				}
				fmt.Fprint(w, `{"details":{"family":"llama"}}`)
			case "/api/pull":
				time.Sleep(pullFor)
				installed.Store(true)
				fmt.Fprint(w, `{"status":"success"}`)
			case "/api/tags":
				fmt.Fprint(w, `{"models":[]}`)
			case "/api/version":
				fmt.Fprint(w, `{"version":"0.32.15"}`)
			}
		}))
		t.Cleanup(srv.Close)
		client, err := ollama.NewClient(srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		return client
	}

	for _, hang := range []string{"/api/show", "/api/tags", "/api/version"} {
		t.Run(hang, func(t *testing.T) {
			start := time.Now()
			_, err := (&Ollama{Client: server(t, hang, 0), Timeout: limit}).Prepare(context.Background(), "m", nil)
			if err == nil || err.Error() != "the check before the run timed out after 100ms" {
				t.Errorf("error = %v, want a timeout", err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("took %s", d)
			}
		})
	}

	t.Run("download", func(t *testing.T) {
		o := &Ollama{Client: server(t, "", 3*limit), AutoPull: true, Timeout: limit}
		if _, err := o.Prepare(context.Background(), "m", nil); err != nil {
			t.Errorf("a download longer than Timeout failed: %v", err)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(limit/4, cancel)
		_, err := (&Ollama{Client: server(t, "/api/show", 0), Timeout: time.Hour}).Prepare(ctx, "m", nil)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want a cancellation, not a timeout", err)
		}
	})
}

func TestOllamaWarm(t *testing.T) {
	fake, client := newFakeOllama(t, "m")
	// num_ctx changes how a model is loaded, so the load must use the
	// suite's options or Ollama would reload the model on the first case.
	opts := map[string]any{"num_ctx": 8192}
	info, err := (&Ollama{Client: client}).Warm(context.Background(), "m", opts)
	if err != nil {
		t.Fatalf("Warm: %v", err)
	}
	// Where the model runs can change its answers, so Warm reports it.
	if want := (LoadInfo{Processor: "25%/75% CPU/GPU", ContextLength: 8192}); info != want {
		t.Errorf("info = %+v, want %+v", info, want)
	}
	loads := fake.loaded()
	if len(loads) != 1 || loads[0]["model"] != "m" {
		t.Fatalf("loads = %v, want one load of m", loads)
	}
	if got, _ := loads[0]["options"].(map[string]any); got["num_ctx"] != float64(8192) {
		t.Errorf("load options = %v, want num_ctx 8192", loads[0]["options"])
	}
}

func TestOllamaOptions(t *testing.T) {
	tests := []struct {
		name     string
		in, want map[string]any
	}{
		{"native names unchanged", map[string]any{"num_predict": 5, "top_k": 20}, map[string]any{"num_predict": 5, "top_k": 20}},
		{"max_tokens", map[string]any{"max_tokens": 5, "temperature": 0.7}, map[string]any{"num_predict": 5, "temperature": 0.7}},
		{"max_completion_tokens", map[string]any{"max_completion_tokens": 5}, map[string]any{"num_predict": 5}},
		// Ollama rejects a plain string: "option \"stop\" must be of type array".
		{"stop string", map[string]any{"stop": "END"}, map[string]any{"stop": []string{"END"}}},
		{"stop list unchanged", map[string]any{"stop": []any{"A", "B"}}, map[string]any{"stop": []any{"A", "B"}}},
		{"none", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := maps.Clone(tt.in)
			if got := ollamaOptions(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ollamaOptions(%v) = %v, want %v", tt.in, got, tt.want)
			}
			// Concurrent requests share the suite's options, so they must not change.
			if !reflect.DeepEqual(tt.in, in) {
				t.Errorf("input changed to %v", tt.in)
			}
		})
	}
}

// The shared names reach Ollama under its own names, in requests and when
// the model is loaded: a load with different options would reload it.
func TestOllamaSendsSharedSettings(t *testing.T) {
	fake, client := newFakeOllama(t, "m")
	o := &Ollama{Client: client}
	opts := map[string]any{"max_tokens": 64, "stop": "END"}
	if _, err := o.Warm(context.Background(), "m", opts); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Generate(context.Background(), Request{Model: "m", Prompt: "hi", Options: opts}); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"num_predict": float64(64), "stop": []any{"END"}}
	if got := fake.loaded()[0]["options"]; !reflect.DeepEqual(got, want) {
		t.Errorf("load options = %v, want %v", got, want)
	}
	if got := fake.chat(0)["options"]; !reflect.DeepEqual(got, want) {
		t.Errorf("chat options = %v, want %v", got, want)
	}
}

func TestParseParameters(t *testing.T) {
	got := parseParameters("top_p                          0.95\nstop                           \"<end_of_turn>\"\n" +
		"stop                           \"<eos>\"\ntemperature                    1\nnum_ctx 4096\nsystem \"You are helpful\"\n\nbroken\n")
	want := map[string]any{"top_p": 0.95, "temperature": 1.0, "num_ctx": 4096.0, "system": "You are helpful"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseParameters = %v, want %v", got, want)
	}
	if got := parseParameters(""); got != nil {
		t.Errorf("no parameters = %v, want nil", got)
	}
}

func TestProcessor(t *testing.T) {
	for _, tc := range []struct {
		size, vram int64
		want       string
	}{
		{4000, 4000, "100% GPU"},
		{4000, 0, "100% CPU"},
		{4000, 1000, "75%/25% CPU/GPU"},
		{0, 0, ""},     // not reported
		{100, 200, ""}, // inconsistent
	} {
		if got := processor(tc.size, tc.vram); got != tc.want {
			t.Errorf("processor(%d, %d) = %q, want %q", tc.size, tc.vram, got, tc.want)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	for n, want := range map[int64]string{999: "999 B", 1500: "1.5 kB", 2019393189: "2.0 GB"} {
		if got := formatBytes(n); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

// A time is never zero, which would read as "not seen yet", even when the
// clock hasn't moved since start.
func TestElapsedIsNeverZero(t *testing.T) {
	if d := elapsed(time.Now().Add(time.Hour)); d != time.Nanosecond {
		t.Errorf("elapsed from a start in the future = %s, want 1ns", d)
	}
	start := time.Now().Add(-time.Second)
	if d := elapsed(start); d < time.Second {
		t.Errorf("elapsed = %s, want at least 1s", d)
	}
}
