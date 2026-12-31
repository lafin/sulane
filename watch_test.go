package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestTelegramConnectsOnlyToSend(t *testing.T) {
	var calls []string
	var fail error
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		method := path.Base(req.URL.Path)
		calls = append(calls, method)
		if fail != nil {
			return nil, fail
		}
		result := `{"message_id":1}`
		if method == "getMe" {
			result = `{"id":1,"is_bot":true}`
		}
		body := io.NopCloser(strings.NewReader(`{"ok":true,"result":` + result + `}`))
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})
	config := &Config{TelegramToken: "123456:AAH-secret", TelegramChatID: "42"} //nolint:gosec // fake token

	ctx := withTelegram(context.Background(), config)
	if len(calls) != 0 {
		t.Fatalf("calls before any message = %q, want none", calls)
	}
	SendTelegramMessage(ctx, "one")
	SendTelegramMessage(ctx, "two")
	if want := []string{"getMe", "sendMessage", "sendMessage"}; !slices.Equal(calls, want) {
		t.Errorf("calls = %q, want %q", calls, want)
	}

	var logs bytes.Buffer
	output := log.Writer()
	t.Cleanup(func() { log.SetOutput(output) })
	log.SetOutput(&logs)
	fail = errors.New("network down")
	SendTelegramMessage(withTelegram(context.Background(), config), "three")
	if got := logs.String(); !strings.Contains(got, "network down") || strings.Contains(got, config.TelegramToken) {
		t.Errorf("log = %q, want the failure without the bot token", got)
	}
}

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

func TestRefusalTransport(t *testing.T) {
	status, limit, reply, sent := http.StatusForbidden, "", `{"message":"no"}`, 0
	transport := newRefusalTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		sent++
		header := http.Header{}
		header.Set("X-Ratelimit-Remaining", limit)
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(reply))}, nil
	}))
	send := func(method, body string, wantSent int) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), method, "https://api.github.com/x", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		before := sent
		resp, err := transport.RoundTrip(req)
		if err == nil {
			got, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil || string(got) != reply {
				t.Errorf("%s %q: reply = %q, %v, want %q", method, body, got, readErr, reply)
			}
		}
		if sent-before != wantSent || errors.Is(err, errRecentlyRefused) != (wantSent == 0) {
			t.Errorf("%s %q: sent %d times with error %v, want %d", method, body, sent-before, err, wantSent)
		}
	}
	send(http.MethodPost, "old head", 1)
	send(http.MethodPost, "old head", 0) // refused a moment ago
	send(http.MethodPost, "new head", 1)
	send(http.MethodGet, "", 1)
	send(http.MethodGet, "", 1) // reads are never held back
	for key := range transport.refused {
		transport.refused[key] = time.Now().Add(-refusalPause)
	}
	status = http.StatusOK
	send(http.MethodPost, "old head", 1) // the pause is over
	send(http.MethodPost, "old head", 1) // accepted, so not remembered
	status, limit = http.StatusForbidden, "0"
	send(http.MethodPost, "old head", 1)
	send(http.MethodPost, "old head", 1) // a rate limit is not a refusal of the write
	limit, reply = "", `{"message":"You have exceeded a secondary rate limit."}`
	send(http.MethodPost, "old head", 1)
	send(http.MethodPost, "old head", 1)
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
		{interval: 0, wantPasses: 1, wantWrites: []string{mergeWrite}},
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
