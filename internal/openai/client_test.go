package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testKey = "sk-test-0123456789abcdef"

// newTestClient starts a fake server with handler and returns a client for
// it, with key as its API key.
func newTestClient(t *testing.T, key string, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL+"/v1", key, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestParseBaseURL(t *testing.T) {
	tests := []struct {
		in, want, wantErr string
	}{
		{in: "http://127.0.0.1:8080/v1", want: "http://127.0.0.1:8080/v1"},
		{in: " https://llm.example.com/v1/ ", want: "https://llm.example.com/v1"},
		{in: "127.0.0.1:8080/v1", wantErr: "must start with http:// or https://"},
		{in: "ftp://box/v1", wantErr: "must start with http:// or https://"},
		{in: "http:///v1", wantErr: "missing host name"},
		{in: "https://user:hunter2@llm.example.com/v1", wantErr: "contains credentials; put the key in EVALWRIGHT_OPENAI_API_KEY"},
		{in: "http://box/v1?key=abc", wantErr: "must not have a query"},
		{in: "http://user:hunter2@[::1/v1", wantErr: "isn't a valid URL"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			u, err := parseBaseURL(tt.in)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
				}
				// The error repeats the URL, so a password in it must not appear.
				if strings.Contains(err.Error(), "hunter2") {
					t.Errorf("error shows the password: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if u.String() != tt.want {
				t.Errorf("parseBaseURL(%q) = %s, want %s", tt.in, u, tt.want)
			}
		})
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv(BaseURLEnv, "")
	if c, err := FromEnv(); c != nil || err != nil {
		t.Errorf("unset: FromEnv() = %v, %v; want no client and no error", c, err)
	}

	t.Setenv(BaseURLEnv, "http://127.0.0.1:8080/v1")
	t.Setenv(APIKeyEnv, testKey)
	c, err := FromEnv()
	if err != nil || c.BaseURL() != "http://127.0.0.1:8080/v1" || !c.HasKey() {
		t.Errorf("FromEnv() = %+v, %v", c, err)
	}
}

func TestKeyInPlainText(t *testing.T) {
	tests := []struct {
		url, key string
		want     bool
	}{
		{"http://llm.example.com/v1", testKey, true},
		{"http://ollama:11434/v1", testKey, true}, // a compose service is another machine as far as the URL says
		{"https://llm.example.com/v1", testKey, false},
		{"http://127.0.0.1:8080/v1", testKey, false},
		{"http://[::1]:8080/v1", testKey, false},
		{"http://localhost:8080/v1", testKey, false},
		{"http://llm.example.com/v1", "", false}, // no key, nothing to leak
	}
	for _, tt := range tests {
		c, err := NewClient(tt.url, tt.key, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.KeyInPlainText(); got != tt.want {
			t.Errorf("%s (key %v): KeyInPlainText = %v, want %v", tt.url, tt.key != "", got, tt.want)
		}
	}
}

func TestErrorMessage(t *testing.T) {
	tests := []struct {
		name, body, want string
	}{
		// Recorded from Ollama 0.40.22's /v1 and the llama.cpp server.
		{"ollama 404", `{"error":{"message":"model 'no-such-model' not found","type":"not_found_error","param":null,"code":null}}`, "model 'no-such-model' not found"},
		{"llama.cpp 400", `{"error":{"code":400,"message":"Field 'temperature': [json.exception.type_error.302] type must be number, but is string","type":"invalid_request_error"}}`, "Field 'temperature': [json.exception.type_error.302] type must be number, but is string"},
		{"string error", `{"error":"model not loaded"}`, "model not loaded"},
		{"not an error", `{"choices":[]}`, ""},
		{"null error", `{"error":null}`, ""},
		{"not JSON", `Bad Gateway`, ""},
	}
	for _, tt := range tests {
		if got := errorMessage([]byte(tt.body)); got != tt.want {
			t.Errorf("%s: errorMessage = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// echo answers every request with an error that repeats the request's
// Authorization header, as a misbehaving server or proxy might.
func echo(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		msg, _ := json.Marshal(map[string]any{"error": map[string]string{"message": "bad request: " + r.Header.Get("Authorization")}})
		if status == 0 {
			fmt.Fprintf(w, "data: %s\n\n", msg)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write(msg)
	}
}

// The key must never reach an error message, which ends up in the results.
func TestErrorsRedactKey(t *testing.T) {
	req := ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, 0} {
		c := newTestClient(t, testKey, echo(status))
		err := c.Chat(context.Background(), req, func(Chunk) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "Bearer [redacted]") || strings.Contains(err.Error(), testKey) {
			t.Errorf("status %d: error = %v, want it with the key redacted", status, err)
		}
		if StatusCode(err) != status {
			t.Errorf("StatusCode = %d, want %d", StatusCode(err), status)
		}
	}
	c := newTestClient(t, testKey, echo(http.StatusInternalServerError))
	if _, err := c.Models(context.Background()); err == nil || strings.Contains(err.Error(), testKey) {
		t.Errorf("Models error = %v, want one with the key redacted", err)
	}
}

// A key too short to be a secret isn't redacted: replacing every "ab"
// would make each message unreadable.
func TestShortKeyNotRedacted(t *testing.T) {
	c := newTestClient(t, "ab", echo(http.StatusBadRequest))
	err := c.Chat(context.Background(), ChatRequest{Model: "m"}, func(Chunk) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "bad request: Bearer ab") {
		t.Errorf("error = %v, want the message unchanged", err)
	}
}

func TestChatRequest(t *testing.T) {
	for _, key := range []string{testKey, ""} {
		var body map[string]any
		var auth, path string
		c := newTestClient(t, key, func(w http.ResponseWriter, r *http.Request) {
			path, auth = r.URL.Path, r.Header.Get("Authorization")
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		})
		params := map[string]any{"temperature": 0.7, "max_tokens": 64}
		err := c.Chat(context.Background(), ChatRequest{
			Model:      "m",
			Messages:   []Message{{Role: "user", Content: "hi"}},
			Parameters: params,
		}, func(Chunk) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if path != "/v1/chat/completions" {
			t.Errorf("path = %s", path)
		}
		if want := map[string]any{"include_usage": true}; body["stream"] != true || fmt.Sprint(body["stream_options"]) != fmt.Sprint(want) {
			t.Errorf("body = %v, want a stream with usage", body)
		}
		if body["model"] != "m" || body["temperature"] != 0.7 || body["max_tokens"] != float64(64) {
			t.Errorf("body = %v, want the model and parameters as top-level fields", body)
		}
		if len(params) != 2 {
			t.Errorf("parameters changed to %v; the suite's options are shared", params)
		}
		if want := map[string]string{testKey: "Bearer " + testKey, "": ""}[key]; auth != want {
			t.Errorf("Authorization = %q, want %q", auth, want)
		}
	}
}

func TestChatEnds(t *testing.T) {
	const chunk = "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"},\"finish_reason\":null}]}\n\n"
	const finish = "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	tests := []struct {
		name, stream string
		wantErr      string
	}{
		{"finished", chunk + finish + "data: [DONE]\n\n", ""},
		{"finish reason without [DONE]", chunk + finish, ""},
		// [DONE] is the stream's end, even if no choice said why.
		{"[DONE] without finish reason", chunk + "data: [DONE]\n\n", ""},
		{"cut off", chunk, "the response ended before the model finished"},
		{"not JSON", "data: {oops\n\n", "decoding the response stream"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, tt.stream) })
			err := c.Chat(context.Background(), ChatRequest{Model: "m"}, func(Chunk) error { return nil })
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestModels(t *testing.T) {
	// Recorded from the llama.cpp server, trimmed to the fields that matter.
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"object":"list","data":[{"id":"tiny-model","object":"model","owned_by":"llamacpp"}]}`)
	})
	models, err := c.Models(context.Background())
	if err != nil || len(models) != 1 || models[0].ID != "tiny-model" {
		t.Errorf("Models() = %v, %v", models, err)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		in     string
		want   time.Duration
		wantOK bool
	}{
		{"", 0, false},
		{"5", 5 * time.Second, true},
		{" 0 ", 0, true},
		{"-1", 0, false},
		{"Sat, 19 Dec 2026 12:00:30 GMT", 30 * time.Second, true},
		{"Sat, 19 Dec 2026 11:59:00 GMT", 0, true}, // already past: no wait
		{"soon", 0, false},
		// Too long for a Duration, and too long for an integer.
		{"9300000000", maxRetryAfter, true},
		{"99999999999999999999999", maxRetryAfter, true},
		{"-99999999999999999999999", 0, false},
	}
	for _, tt := range tests {
		got, ok := ParseRetryAfter(tt.in, now)
		if got != tt.want || ok != tt.wantOK {
			t.Errorf("ParseRetryAfter(%q) = %s, %v; want %s, %v", tt.in, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestAPIErrorKeepsRetryAfter(t *testing.T) {
	c := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	err := c.Chat(context.Background(), ChatRequest{Model: "m"}, func(Chunk) error { return nil })
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.RetryAfter != "7" || apiErr.StatusCode != http.StatusTooManyRequests {
		t.Errorf("error = %#v, want a 429 with Retry-After 7", err)
	}
}
