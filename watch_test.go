package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestETagTransport(t *testing.T) {
	version, full, requests := "v1", 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("ETag", version)
		w.Header().Set("X-Ratelimit-Remaining", strconv.Itoa(100-requests))
		if r.Header.Get("If-None-Match") == version {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		full++
		if _, err := io.WriteString(w, version); err != nil {
			t.Errorf("write reply: %v", err)
		}
	}))
	defer srv.Close()
	transport := newETagTransport(http.DefaultTransport)
	check := func(method, wantBody string, wantFull int) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), method, srv.URL, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || string(body) != wantBody || full != wantFull {
			t.Errorf("got %d %q after %d full replies, want 200 %q after %d", resp.StatusCode, body, full, wantBody, wantFull)
		}
		if got := resp.Header.Get("X-Ratelimit-Remaining"); got != strconv.Itoa(100-requests) {
			t.Errorf("rate limit header = %s after %d requests, want the current one", got, requests)
		}
	}
	check(http.MethodGet, "v1", 1)
	check(http.MethodGet, "v1", 1) // unchanged: answered from memory
	check(http.MethodPost, "v1", 2)
	version = "v2"
	check(http.MethodGet, "v2", 3)
	transport.prune()
	check(http.MethodGet, "v2", 3) // used since the last prune: kept
	transport.prune()
	transport.prune()
	if len(transport.entries) != 0 || transport.size != 0 {
		t.Errorf("%d entries, %d bytes left after an idle pass, want none", len(transport.entries), transport.size)
	}
	transport.size = maxCacheBytes
	check(http.MethodGet, "v2", 4)
	if len(transport.entries) != 0 {
		t.Error("a full cache stored another response")
	}
}

func TestWatchRepeatsUntilCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	passes := 0
	watch(ctx, time.Millisecond, func() {
		passes++
		if passes == 3 {
			cancel()
		}
	})
	if passes != 3 {
		t.Errorf("passes = %d, want 3", passes)
	}
}

func TestProcessLeavesDailyMergeToSingleRuns(t *testing.T) {
	for _, tt := range []struct {
		interval   time.Duration
		wantPasses int
		wantWrites []string
	}{
		{interval: 0, wantPasses: 1, wantWrites: []string{approveWrite, mergeWrite}},
		{interval: time.Millisecond, wantPasses: 2},
	} {
		t.Run(tt.interval.String(), func(t *testing.T) {
			client, writes := fakeGitHub(t, "me", "clean", "abc", `[]`)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			passes := 0
			config := &Config{GithubLogin: "me", Workflows: &WorkflowsConfig{
				Active: true, Last: "30d", Repos: []string{"me/r"}, DoMergeOnePrPerDayIfNoActionToday: new(true),
			}}
			process(ctx, client, config, tt.interval, func() {
				passes++
				if passes == tt.wantPasses {
					cancel()
				}
			})
			if passes != tt.wantPasses || !slices.Equal(*writes, tt.wantWrites) {
				t.Errorf("%d passes wrote %q, want %d passes and %q", passes, *writes, tt.wantPasses, tt.wantWrites)
			}
		})
	}
}

func TestValidateConfig(t *testing.T) {
	workflows := func(repos ...string) *WorkflowsConfig {
		return &WorkflowsConfig{Active: true, Last: "30d", Repos: repos}
	}
	tests := []struct {
		name      string
		workflows *WorkflowsConfig
		interval  time.Duration
		ok        bool
	}{
		{name: "single run", workflows: workflows(), ok: true},
		{name: "watch searches only", interval: time.Minute, ok: true},
		{name: "watch listed repositories", workflows: workflows("me/r"), interval: time.Minute, ok: true},
		{name: "watch every repository", workflows: workflows(), interval: time.Minute},
		{name: "interval too short", interval: time.Second},
		{name: "negative interval", interval: -time.Minute},
		{name: "repository without owner", workflows: workflows("r")},
		{name: "repository url", workflows: workflows("https://github.com/me/r")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateConfig(&Config{Workflows: tt.workflows}, tt.interval); (err == nil) != tt.ok {
				t.Errorf("validateConfig = %v, want ok %t", err, tt.ok)
			}
		})
	}
}
