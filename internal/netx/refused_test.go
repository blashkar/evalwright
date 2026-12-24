package netx

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A request to an address where nothing listens is a refused connection,
// on every system, and other errors aren't.
func TestIsConnRefused(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	_, err = http.DefaultClient.Do(req)
	if !IsConnRefused(err) {
		t.Errorf("IsConnRefused(%v) = false, want true", err)
	}
	for _, other := range []error{nil, errors.New("connection refused"), context.DeadlineExceeded, &net.DNSError{Err: "no such host"}} {
		if IsConnRefused(other) {
			t.Errorf("IsConnRefused(%v) = true", other)
		}
	}
}
