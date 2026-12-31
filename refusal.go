package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"sync"
	"time"
)

// refusalPause is how long a write GitHub refused is held back before it is tried again.
const refusalPause = time.Hour

var errRecentlyRefused = errors.New("GitHub refused this write less than an hour ago, not repeating it yet")

// refusalTransport holds back writes GitHub recently refused. It is the backstop for refusals no read can predict, such
// as a token without the needed permission or a locked pull request; everything predictable is skipped by the callers.
type refusalTransport struct {
	base    http.RoundTripper
	mu      sync.Mutex
	refused map[string]time.Time
}

func newRefusalTransport(base http.RoundTripper) *refusalTransport {
	return &refusalTransport{base: base, refused: map[string]time.Time{}}
}

// RoundTrip implements http.RoundTripper.
func (t *refusalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet {
		return t.base.RoundTrip(req) //nolint:wrapcheck // a transparent pass-through
	}
	key, err := writeKey(req)
	if err != nil {
		return nil, err
	}
	if t.isRefused(key) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errRecentlyRefused
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("round trip: %w", err)
	}
	refused, err := isRefusal(resp)
	if err != nil {
		return nil, err
	}
	if refused {
		t.mu.Lock()
		t.refused[key] = time.Now()
		t.mu.Unlock()
	}
	return resp, nil
}

// isRefused reports whether the write was refused within refusalPause, and forgets older refusals.
func (t *refusalTransport) isRefused(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	maps.DeleteFunc(t.refused, func(_ string, at time.Time) bool { return time.Since(at) >= refusalPause })
	_, ok := t.refused[key]
	return ok
}

// writeKey identifies a write by its body too: an approval names the head commit, so a new commit is tried at once.
func writeKey(req *http.Request) (string, error) {
	key := req.Method + " " + req.URL.String()
	if req.GetBody == nil {
		return key, nil
	}
	reader, err := req.GetBody()
	if err != nil {
		return "", fmt.Errorf("copy request body: %w", err)
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil {
		return "", fmt.Errorf("read request body: %w", err)
	}
	return key + " " + string(body), nil
}

// isRefusal reports whether GitHub rejected the write itself; a rate limit says nothing about the write.
func isRefusal(resp *http.Response) (bool, error) {
	switch resp.StatusCode {
	case http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity:
	default:
		return false, nil
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return false, fmt.Errorf("read response: %w", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	// GitHub may send a secondary rate limit without any header that tells it apart.
	limited := resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-Ratelimit-Remaining") == "0" ||
		bytes.Contains(body, []byte("rate limit"))
	return !limited, nil
}
