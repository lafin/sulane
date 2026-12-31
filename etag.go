package main

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net/http"
	"sync"
)

// maxCacheBytes bounds the response bodies etagTransport keeps in memory.
const maxCacheBytes = 64 << 20

type cachedResponse struct {
	header http.Header
	body   []byte
	used   bool
}

// etagTransport repeats GET requests conditionally and answers a 304 from memory. GitHub does not count a 304 against
// the primary rate limit, so polling unchanged data is free. One instance must serve a single token only.
type etagTransport struct {
	base    http.RoundTripper
	mu      sync.Mutex
	entries map[string]*cachedResponse
	size    int
}

func newETagTransport(base http.RoundTripper) *etagTransport {
	return &etagTransport{base: base, entries: map[string]*cachedResponse{}}
}

// RoundTrip implements http.RoundTripper.
func (t *etagTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	key := req.Header.Get("Accept") + " " + req.URL.String()
	var cached *cachedResponse
	if req.Method == http.MethodGet {
		cached = t.lookup(key)
	}
	if cached != nil {
		req = req.Clone(req.Context())
		req.Header.Set("If-None-Match", cached.header.Get("ETag"))
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("round trip: %w", err)
	}
	if cached != nil && resp.StatusCode == http.StatusNotModified {
		_ = resp.Body.Close()
		header := cached.header.Clone()
		maps.Copy(header, resp.Header) // go-github must see the current rate limit, not the cached one
		resp.StatusCode, resp.Status = http.StatusOK, "200 OK"
		resp.Header = header
		resp.Body = io.NopCloser(bytes.NewReader(cached.body))
		resp.ContentLength = int64(len(cached.body))
		return resp, nil
	}
	if req.Method != http.MethodGet || resp.StatusCode != http.StatusOK || resp.Header.Get("ETag") == "" {
		return resp, nil
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	t.store(key, resp.Header.Clone(), body)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

func (t *etagTransport) lookup(key string) *cachedResponse {
	t.mu.Lock()
	defer t.mu.Unlock()
	cached := t.entries[key]
	if cached != nil {
		cached.used = true
	}
	return cached
}

func (t *etagTransport) store(key string, header http.Header, body []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.remove(key)
	if t.size+len(body) > maxCacheBytes {
		return
	}
	t.entries[key] = &cachedResponse{header: header, body: body, used: true}
	t.size += len(body)
}

// remove drops an entry; the caller holds the lock.
func (t *etagTransport) remove(key string) {
	if cached := t.entries[key]; cached != nil {
		t.size -= len(cached.body)
		delete(t.entries, key)
	}
}

// prune drops the responses not requested since the previous prune: URLs carry dates and pull request numbers, so a
// long-running process would otherwise collect dead entries.
func (t *etagTransport) prune() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, cached := range t.entries {
		if !cached.used {
			t.remove(key)
		}
		cached.used = false
	}
}
