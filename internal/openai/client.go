// Package openai is a small client for servers that implement the
// OpenAI-compatible chat completions API, such as the llama.cpp server,
// vLLM and Ollama's /v1 endpoint.
//
// It covers only what evalwright needs. Completions are streamed as
// server-sent events, so a long response can be cancelled the moment its
// context is.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/blashkar/evalwright/internal/netx"
)

// The environment variables that configure the client. They are not the
// OPENAI_* names other tools read: a machine that has those set for
// another tool would otherwise send eval prompts, and that tool's key, to
// whatever endpoint they name.
const (
	BaseURLEnv = "EVALWRIGHT_OPENAI_BASE_URL"
	APIKeyEnv  = "EVALWRIGHT_OPENAI_API_KEY"
)

// Client talks to one server. It is safe for concurrent use.
type Client struct {
	base *url.URL
	key  string
	http *http.Client
}

// NewClient returns a client for the server at baseURL, which includes the
// API prefix, as in "http://127.0.0.1:8080/v1". key, if not empty, is sent
// as a bearer token. If httpClient is nil, http.DefaultClient is used.
func NewClient(baseURL, key string, httpClient *http.Client) (*Client, error) {
	u, err := parseBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		// No overall timeout: generations can legitimately take minutes.
		// Callers bound each request with a context instead.
		httpClient = http.DefaultClient
	}
	return &Client{base: u, key: strings.TrimSpace(key), http: httpClient}, nil
}

// FromEnv returns a client configured by BaseURLEnv and APIKeyEnv, or nil
// if BaseURLEnv isn't set: most runs don't use this provider, and only one
// that does needs it configured.
func FromEnv() (*Client, error) {
	base := strings.TrimSpace(os.Getenv(BaseURLEnv))
	if base == "" {
		return nil, nil
	}
	return NewClient(base, os.Getenv(APIKeyEnv), nil)
}

// BaseURL returns the server's base URL.
func (c *Client) BaseURL() string {
	return c.base.String()
}

// HasKey reports whether requests carry an API key.
func (c *Client) HasKey() bool {
	return c.key != ""
}

// KeyInPlainText reports whether the API key is sent unencrypted to
// another machine: over http to a host that isn't loopback.
func (c *Client) KeyInPlainText() bool {
	if c.key == "" || c.base.Scheme != "http" {
		return false
	}
	host := c.base.Hostname()
	if host == "localhost" {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

func parseBaseURL(s string) (*url.URL, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		return nil, fmt.Errorf("invalid %s: it must start with http:// or https://, as in http://127.0.0.1:8080/v1", BaseURLEnv)
	}
	u, err := url.Parse(s)
	if err != nil {
		// url.Parse's error repeats the URL, with any password in it.
		return nil, fmt.Errorf("invalid %s: it isn't a valid URL, such as http://127.0.0.1:8080/v1", BaseURLEnv)
	}
	switch {
	case u.Hostname() == "":
		return nil, fmt.Errorf("invalid %s %q: missing host name", BaseURLEnv, u.Redacted())
	case u.User != nil:
		// Credentials in a URL end up in logs and error messages.
		return nil, fmt.Errorf("invalid %s %q: it contains credentials; put the key in %s instead", BaseURLEnv, u.Redacted(), APIKeyEnv)
	case u.RawQuery != "" || u.Fragment != "":
		return nil, fmt.Errorf("invalid %s %q: it must not have a query or fragment", BaseURLEnv, u.Redacted())
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	return u, nil
}

// APIError is an error reported by the server.
type APIError struct {
	// StatusCode is the HTTP status, or 0 if the error arrived in the
	// middle of a stream.
	StatusCode int
	Message    string
	// RetryAfter is the response's Retry-After header, if it sent one:
	// how long the server asks the client to wait before trying again.
	// See ParseRetryAfter.
	RetryAfter string
}

func (e *APIError) Error() string {
	if e.StatusCode == 0 {
		return "server error: " + e.Message
	}
	return fmt.Sprintf("%s (HTTP %d)", e.Message, e.StatusCode)
}

// StatusCode returns the HTTP status of err if it is an *APIError, or 0.
func StatusCode(err error) int {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

// minRedactedKey is the shortest key that is redacted. A shorter one is
// no secret worth hiding, and replacing every occurrence of, say, "a"
// would make each message unreadable.
const minRedactedKey = 8

// redact removes the API key from text that came from the server, which
// may echo parts of the request. The key must never reach an error, the
// results or a baseline.
func (c *Client) redact(s string) string {
	if len(c.key) < minRedactedKey {
		return s
	}
	return strings.ReplaceAll(s, c.key, "[redacted]")
}

// do sends a request and returns the response if the server accepted it.
// The caller must close the response body.
func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.JoinPath(path).String(), r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if netx.IsConnRefused(err) {
			return nil, fmt.Errorf("cannot reach the server at %s; is it running? Check %s: %w", c.base, BaseURLEnv, err)
		}
		return nil, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		defer resp.Body.Close()
		return nil, c.readError(resp)
	}
	return resp, nil
}

// readError turns an error response into an *APIError. Servers send
// {"error": {"message": "..."}}, some {"error": "..."}; anything else is
// reported as raw text.
func (c *Client) readError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	msg := errorMessage(b)
	if msg == "" {
		msg = strings.TrimSpace(string(b))
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &APIError{StatusCode: resp.StatusCode, Message: c.redact(msg), RetryAfter: resp.Header.Get("Retry-After")}
}

// maxRetryAfter is the longest whole number of seconds a Duration holds,
// about 292 years.
const maxRetryAfter = math.MaxInt64 / time.Second * time.Second

// ParseRetryAfter returns how long a Retry-After header asks to wait, as
// of now. The header is a number of seconds or an HTTP date. It returns
// false if v is empty or neither; a date in the past means no wait, and a
// number too large for a Duration means maxRetryAfter: wrapping around
// would turn a request to stay away into an immediate retry.
func ParseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	// Out of range, ParseInt returns the nearest int64, which is capped too.
	secs, err := strconv.ParseInt(v, 10, 64)
	if err == nil || errors.Is(err, strconv.ErrRange) {
		if secs < 0 {
			return 0, false
		}
		return time.Duration(min(secs, int64(maxRetryAfter/time.Second))) * time.Second, true
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return 0, false
	}
	return max(t.Sub(now), 0), true
}

// errorMessage returns the message of an error object, or "" if b isn't one.
func errorMessage(b []byte) string {
	var body struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(b, &body) != nil || len(body.Error) == 0 || string(body.Error) == "null" {
		return ""
	}
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body.Error, &obj) == nil && obj.Message != "" {
		return obj.Message
	}
	var s string
	if json.Unmarshal(body.Error, &s) == nil && s != "" {
		return s
	}
	return string(body.Error)
}
