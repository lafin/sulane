package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v94/github"
)

// serveGitHub answers GET requests from replies, by path, with 404 for unknown paths, and records every write request.
func serveGitHub(t *testing.T, replies map[string]string) (client *github.Client, writes *[]string) {
	t.Helper()
	writes = &[]string{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		reply, ok := replies[r.URL.Path]
		if r.Method != http.MethodGet {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			}
			mu.Lock()
			*writes = append(*writes, strings.TrimSpace(fmt.Sprintf("%s %s %s", r.Method, r.URL.Path, body)))
			mu.Unlock()
			reply, ok = `{}`, true
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			reply = `{}`
		}
		if _, err := io.WriteString(w, reply); err != nil {
			t.Errorf("write reply: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	base := srv.URL + "/"
	client, err := github.NewClient(github.WithURLs(&base, &base))
	if err != nil {
		t.Fatal(err)
	}
	return client, writes
}

// fakeGitHub serves one pull request, me/r#7 at headSHA, and records every write request.
func fakeGitHub(t *testing.T, author, state, headSHA, reviews string) (client *github.Client, writes *[]string) {
	t.Helper()
	return serveGitHub(t, map[string]string{
		"/users/me/events": `[]`,
		"/search/issues": fmt.Sprintf(`{"items":[{"number":7,"user":{"login":%q},
			"repository_url":"https://api.github.com/repos/me/r",
			"pull_request":{"url":"https://api.github.com/repos/me/r/pulls/7"}}]}`, author),
		"/repos/me/r/pulls/7": fmt.Sprintf(`{"number":7,"mergeable":true,"mergeable_state":%q,
			"user":{"login":%q,"type":"User"},"head":{"sha":%q}}`, state, author, headSHA),
		"/repos/me/r/pulls/7/reviews": reviews,
		"/repos/me/r":                 `{"allow_rebase_merge":true}`,
	})
}

const (
	approveWrite = `POST /repos/me/r/pulls/7/reviews {"commit_id":"abc","event":"APPROVE"}`
	mergeWrite   = `PUT /repos/me/r/pulls/7/merge {"merge_method":"rebase","sha":"abc"}`
)

func TestDoMergeOnePrPerDayIfNoActionToday(t *testing.T) {
	tests := []struct {
		name, author, state string
		dry                 bool
		want                []string
	}{
		{name: "own pull request", author: "me", state: "clean", want: []string{approveWrite, mergeWrite}},
		{name: "third party author", author: "stranger", state: "clean"},
		{name: "conflicting", author: "me", state: "dirty"},
		{name: "dry run", author: "me", state: "clean", dry: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, writes := fakeGitHub(t, tt.author, tt.state, "abc", `[]`)
			DoMergeOnePrPerDayIfNoActionToday(AddBoolArgToContext(context.Background(), keyDry, tt.dry), client, "me")
			if !slices.Equal(*writes, tt.want) {
				t.Errorf("writes = %q, want %q", *writes, tt.want)
			}
		})
	}
}

func TestAutoApprovePullRequests(t *testing.T) {
	const (
		review    = `[{"user":{"login":"trusted"},"state":"APPROVED","commit_id":%q}]`
		ownReview = `[{"user":{"login":"Operator"},"state":%q,"commit_id":%q}]`
	)
	tests := []struct {
		name, createdBy, reviewedBy, headSHA, reviews string
		dry                                           bool
		want                                          []string
	}{
		{name: "created by", createdBy: "me", headSHA: "abc", reviews: `[]`, want: []string{approveWrite}},
		{name: "created by someone else", createdBy: "other", headSHA: "abc", reviews: `[]`},
		{name: "reviewed at head", reviewedBy: "trusted", headSHA: "abc", reviews: fmt.Sprintf(review, "abc"), want: []string{approveWrite}},
		{name: "reviewed at older commit", reviewedBy: "trusted", headSHA: "abc", reviews: fmt.Sprintf(review, "old")},
		{name: "no criterion", headSHA: "abc", reviews: fmt.Sprintf(review, "abc")},
		{name: "unknown head", createdBy: "me", reviews: `[]`},
		{name: "dry run", createdBy: "me", headSHA: "abc", reviews: `[]`, dry: true},
		{name: "already approved head", createdBy: "me", headSHA: "abc", reviews: fmt.Sprintf(ownReview, "APPROVED", "abc")},
		{name: "own approval dismissed", createdBy: "me", headSHA: "abc", reviews: fmt.Sprintf(ownReview, "DISMISSED", "abc")},
		{name: "approved older commit", createdBy: "me", headSHA: "abc", reviews: fmt.Sprintf(ownReview, "APPROVED", "old"), want: []string{approveWrite}},
		{name: "commented on head", createdBy: "me", headSHA: "abc", reviews: fmt.Sprintf(ownReview, "COMMENTED", "abc"), want: []string{approveWrite}},
		{name: "unreadable reviews", createdBy: "me", headSHA: "abc", reviews: `broken`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, writes := fakeGitHub(t, "me", "clean", tt.headSHA, tt.reviews)
			ctx := AddBoolArgToContext(context.Background(), keyVerbose, true)
			ctx = AddStringArgToContext(ctx, keyLogin, "operator")
			ctx = AddBoolArgToContext(ctx, keyDry, tt.dry)
			ctx = AddStringArgToContext(ctx, keyShouldAutoApproveIfCreatedBy, tt.createdBy)
			ctx = AddStringArgToContext(ctx, keyShouldAutoApproveIfReviewedBy, tt.reviewedBy)
			AutoApprovePullRequests(ctx, client)
			if !slices.Equal(*writes, tt.want) {
				t.Errorf("writes = %q, want %q", *writes, tt.want)
			}
		})
	}
}

func TestGetWorkflowsStatus(t *testing.T) {
	const (
		enable     = "PUT /repos/me/r/actions/workflows/1/enable"
		rerun      = "POST /repos/me/r/actions/runs/10/rerun"
		rerunOrg   = "POST /repos/acme/o/actions/runs/20/rerun"
		enableOld  = "PUT /repos/me/old/actions/workflows/4/enable"
		noneListed = `{}`
	)
	run := func(id, workflowID int, name, branch, conclusion string, age time.Duration) string {
		return fmt.Sprintf(`{"id":%d,"workflow_id":%d,"name":%q,"head_branch":%q,"conclusion":%q,"created_at":%q,"run_attempt":1}`,
			id, workflowID, name, branch, conclusion, time.Now().Add(-age).Format(time.RFC3339))
	}
	replies := map[string]string{
		// "broken" has no workflow endpoints, so its requests fail; the other repositories must still be processed.
		"/user/repos": `[{"name":"broken","owner":{"login":"me"}},{"name":"r","owner":{"login":"me"}},
			{"name":"old","owner":{"login":"me"},"archived":true}]`,
		"/user/orgs":       `[{"login":"acme"}]`,
		"/orgs/acme/repos": `[{"name":"o"}]`,
		"/repos/me/r/actions/workflows": `{"workflows":[{"id":1,"state":"disabled_inactivity"},
			{"id":2,"state":"active"},{"id":3,"state":"disabled_manually"}]}`,
		"/repos/me/r/actions/runs": `{"workflow_runs":[` + strings.Join([]string{
			run(9, 1, "ci", "main", "failure", 2*time.Hour),
			run(10, 1, "ci", "main", "failure", time.Hour),
			run(11, 2, "lint", "main", "success", time.Hour),
			run(12, 2, "lint", "main", "failure", 2*time.Hour),
			run(13, 3, "pr", "feature", "failure", time.Hour),
			strings.Replace(run(14, 4, "exhausted", "main", "failure", time.Hour), `"run_attempt":1`, `"run_attempt":3`, 1),
			strings.Replace(run(15, 5, "unknown attempt", "main", "failure", time.Hour), `,"run_attempt":1`, "", 1),
		}, ",") + `]}`,
		"/repos/me/r":                     `{"name":"r","owner":{"login":"me"}}`,
		"/repos/me/old":                   `{"name":"old","owner":{"login":"me"},"archived":true}`,
		"/repos/me/old/actions/workflows": `{"workflows":[{"id":4,"state":"disabled_inactivity"}]}`,
		"/repos/me/old/actions/runs":      noneListed,
		"/repos/acme/o/actions/workflows": noneListed,
		"/repos/acme/o/actions/runs":      `{"workflow_runs":[` + run(20, 1, "ci", "master", "failure", time.Hour) + `]}`,
	}
	tests := []struct {
		name                                     string
		restart, reactivate, includeArchive, dry bool
		repos                                    []string
		want                                     []string
	}{
		{name: "listed repositories only", restart: true, reactivate: true, repos: []string{"me/missing", "bad", "me/old", "me/r"}, want: []string{rerun, enable}},
		{name: "restart and reactivate", restart: true, reactivate: true, want: []string{rerunOrg, rerun, enable}},
		{name: "restart only", restart: true, want: []string{rerunOrg, rerun}},
		{name: "reactivate only", reactivate: true, want: []string{enable}},
		{name: "archived included", reactivate: true, includeArchive: true, want: []string{enableOld, enable}},
		{name: "report only"},
		{name: "dry run", restart: true, reactivate: true, includeArchive: true, dry: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, writes := serveGitHub(t, replies)
			ctx := AddBoolArgToContext(context.Background(), keyVerbose, true)
			ctx = AddBoolArgToContext(ctx, keyDry, tt.dry)
			ctx = AddBoolArgToContext(ctx, keyShouldRestartFailed, tt.restart)
			ctx = AddBoolArgToContext(ctx, keyShouldReactivateSuspendedWorkflows, tt.reactivate)
			ctx = AddBoolArgToContext(ctx, keySkipArchive, !tt.includeArchive)
			ctx = AddStringArgToContext(ctx, keyLast, "30d")
			ctx = AddAnyArgToContext(ctx, keyRepos, tt.repos)
			GetWorkflowsStatus(ctx, client, "me")
			slices.Sort(*writes) // repositories are processed concurrently
			if !slices.Equal(*writes, tt.want) {
				t.Errorf("writes = %q, want %q", *writes, tt.want)
			}
		})
	}
}

func TestProcessConfig(t *testing.T) {
	workflows := func(active, merge bool) *WorkflowsConfig {
		return &WorkflowsConfig{Active: active, Last: "30d", DoMergeOnePrPerDayIfNoActionToday: new(merge)}
	}
	searches := func(active bool) *[]SearchConfig {
		return &[]SearchConfig{{Active: active, Query: "is:pr", ShouldAutoApproveIfCreatedBy: "me"}}
	}
	tests := []struct {
		name   string
		config Config
		want   []string
	}{
		{name: "empty"},
		{name: "workflows with merge", config: Config{Workflows: workflows(true, true)}, want: []string{approveWrite, mergeWrite}},
		{name: "workflows without merge", config: Config{Workflows: workflows(true, false)}},
		{name: "inactive workflows", config: Config{Workflows: workflows(false, true)}},
		{name: "search", config: Config{Searches: searches(true)}, want: []string{approveWrite}},
		{name: "inactive search", config: Config{Searches: searches(false)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, writes := fakeGitHub(t, "me", "clean", "abc", `[]`)
			tt.config.GithubLogin = "me"
			processConfig(context.Background(), client, &tt.config)
			if !slices.Equal(*writes, tt.want) {
				t.Errorf("writes = %q, want %q", *writes, tt.want)
			}
		})
	}
}

func TestRunStopsBeforeConnecting(t *testing.T) {
	if err := run(context.Background(), &Config{GithubLogin: "me"}, 0); err != nil {
		t.Errorf("run without a token = %v, want nil", err)
	}
	config := &Config{GithubLogin: "me", GithubToken: "t", Workflows: &WorkflowsConfig{Active: true, Last: "soon"}}
	if err := run(context.Background(), config, 0); err == nil {
		t.Error("run with an invalid last flag = nil, want an error")
	}
}
