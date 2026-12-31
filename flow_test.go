package main

import (
	"cmp"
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

// unexpected is a reply for a path that must not be requested.
const unexpected = "unexpected"

// serveGitHub answers GET requests from replies, by path, with 404 for unknown paths, and records every write request.
func serveGitHub(t *testing.T, replies map[string]string) (client *github.Client, writes *[]string) {
	t.Helper()
	writes = &[]string{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		reply, ok := replies[r.URL.Path]
		if reply == unexpected {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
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
		{name: "own pull request", author: "me", state: "clean", want: []string{mergeWrite}},
		{name: "own pull request needing a review", author: "me", state: "blocked"},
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

func TestDailyMergePassesOverOwnBlockedPullRequest(t *testing.T) {
	pull := `{"number":%d,"mergeable":true,"mergeable_state":%q,"user":{"login":%q,"type":%q},"head":{"sha":"abc"}}`
	client, writes := serveGitHub(t, map[string]string{
		"/users/Me/events": `[]`,
		"/search/issues": `{"items":[{"number":6,"pull_request":{"url":"https://api.github.com/repos/me/r/pulls/6"}},
			{"number":7,"pull_request":{"url":"https://api.github.com/repos/me/r/pulls/7"}}]}`,
		"/repos/me/r/pulls/6": fmt.Sprintf(pull, 6, "blocked", "me", "User"),
		"/repos/me/r/pulls/7": fmt.Sprintf(pull, 7, "clean", "github-actions[bot]", "Bot"),
		"/repos/me/r":         `{"allow_rebase_merge":true}`,
	})
	DoMergeOnePrPerDayIfNoActionToday(context.Background(), client, "Me") // GitHub ignores the case of a login
	if want := []string{approveWrite, mergeWrite}; !slices.Equal(*writes, want) {
		t.Errorf("writes = %q, want %q", *writes, want)
	}
}

func TestIsSameLocalDay(t *testing.T) {
	now := time.Date(2026, 12, 30, 20, 0, 0, 0, time.FixedZone("UTC-8", -8*60*60)) // already December 31 in UTC
	for created, want := range map[string]bool{
		"2026-12-31T03:00:00Z": true,  // December 30, 19:00 local
		"2026-12-30T09:00:00Z": true,  // December 30, 01:00 local
		"2026-12-30T07:00:00Z": false, // December 29, 23:00 local
	} {
		at, err := time.Parse(time.RFC3339, created)
		if err != nil {
			t.Fatal(err)
		}
		if got := isSameLocalDay(at, now); got != want {
			t.Errorf("isSameLocalDay(%s, %s) = %t, want %t", created, now, got, want)
		}
	}
}

func TestDailyMergeSkipsAfterActivity(t *testing.T) {
	client, _ := serveGitHub(t, map[string]string{
		"/users/me/events": fmt.Sprintf(`[{"created_at":%q}]`, time.Now().UTC().Format(time.RFC3339)),
		"/search/issues":   unexpected,
	})
	DoMergeOnePrPerDayIfNoActionToday(context.Background(), client, "me")
}

// A push run list with more pages than are read must not make an older scheduled failure look like the latest run.
func TestGetWorkflowRunsTruncated(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	run := func(id int64, hoursAgo int) string {
		return fmt.Sprintf(`{"id":%d,"created_at":%q}`, id, now.Add(-time.Duration(hoursAgo)*time.Hour).UTC().Format(time.RFC3339))
	}
	for _, tt := range []struct {
		name  string
		pages int
		want  []int64
	}{
		{name: "complete", pages: maxWorkflowRunPages, want: []int64{1, 2, 3, 4, 5, 102, 110}},
		{name: "truncated", pages: maxWorkflowRunPages + 1, want: []int64{1, 2, 3, 4, 102}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var runs string
				switch r.URL.Query().Get("event") {
				case "push":
					page := 1
					if value := r.URL.Query().Get("page"); value != "" {
						page = int(value[0] - '0')
					}
					if page < tt.pages {
						w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?page=%d>; rel="next"`, r.Host, r.URL.Path, page+1))
					}
					runs = run(int64(page), page)
				case "schedule":
					runs = run(102, 2) + "," + run(110, 10)
				}
				if _, err := fmt.Fprintf(w, `{"workflow_runs":[%s]}`, runs); err != nil {
					t.Errorf("write reply: %v", err)
				}
			}))
			defer srv.Close()
			base := srv.URL + "/"
			client, err := github.NewClient(github.WithURLs(&base, &base))
			if err != nil {
				t.Fatal(err)
			}
			runs, err := getWorkflowRuns(context.Background(), client, Task{owner: "me", repo: "r", last: "30d"})
			if err != nil {
				t.Fatal(err)
			}
			got := make([]int64, 0, len(runs))
			for _, run := range runs {
				got = append(got, run.GetID())
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("runs = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCheckLogin(t *testing.T) {
	for _, tt := range []struct {
		name, reply string
		ok          bool
	}{
		{name: "same login", reply: `{"login":"Me"}`, ok: true},
		{name: "other login", reply: `{"login":"other"}`},
		{name: "unreadable", reply: `broken`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, _ := serveGitHub(t, map[string]string{"/user": tt.reply})
			if err := checkLogin(context.Background(), client, "me"); (err == nil) != tt.ok {
				t.Errorf("checkLogin = %v, want ok %t", err, tt.ok)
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
		{name: "pending review of head", createdBy: "me", headSHA: "abc", reviews: fmt.Sprintf(ownReview, "PENDING", "abc")},
		{name: "pending review of older commit", createdBy: "me", headSHA: "abc", reviews: fmt.Sprintf(ownReview, "PENDING", "old")},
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

func TestAutoApprovePullRequestsArchived(t *testing.T) {
	client, writes := serveGitHub(t, map[string]string{
		"/search/issues": `{"items":[{"number":7,"user":{"login":"me"},
			"repository_url":"https://api.github.com/repos/me/r",
			"pull_request":{"url":"https://api.github.com/repos/me/r/pulls/7"}}]}`,
		"/repos/me/r/pulls/7":         `{"number":7,"head":{"sha":"abc"},"base":{"repo":{"archived":true}}}`,
		"/repos/me/r/pulls/7/reviews": `[]`,
	})
	ctx := AddStringArgToContext(context.Background(), keyShouldAutoApproveIfCreatedBy, "me")
	AutoApprovePullRequests(ctx, client)
	if len(*writes) != 0 {
		t.Errorf("writes = %q, want none", *writes)
	}
}

func TestGetWorkflowsStatus(t *testing.T) {
	const (
		enable     = "PUT /repos/me/r/actions/workflows/1/enable"
		rerun      = "POST /repos/me/r/actions/runs/10/rerun"
		rerunOrg   = "POST /repos/acme/o/actions/runs/20/rerun"
		noneListed = `{}`
	)
	run := func(id, workflowID int, name, branch, conclusion string, age time.Duration) string {
		return fmt.Sprintf(`{"id":%d,"workflow_id":%d,"name":%q,"head_branch":%q,"conclusion":%q,"created_at":%q,"run_attempt":1}`,
			id, workflowID, name, branch, conclusion, time.Now().Add(-age).Format(time.RFC3339))
	}
	replies := map[string]string{
		// "broken" has no workflow endpoints, so its requests fail; the other repositories must still be processed.
		"/user/repos": `[{"name":"broken","owner":{"login":"me"}},
			{"name":"r","owner":{"login":"me"},"permissions":{"push":true}},
			{"name":"old","owner":{"login":"me"},"archived":true,"permissions":{"push":true}}]`,
		"/user/orgs":                         `[{"login":"acme"}]`,
		"/orgs/acme/repos":                   `[{"name":"o","permissions":{"push":true}}]`,
		"/repos/me/r/actions/runs/10/jobs":   `{"total_count":1}`,
		"/repos/acme/o/actions/runs/20/jobs": `{"total_count":1}`,
		"/repos/me/r/actions/workflows": `{"workflows":[{"id":1,"state":"disabled_inactivity"},
			{"id":2,"state":"active"},{"id":3,"state":"disabled_manually"},{"id":6,"state":"active"}]}`,
		"/repos/me/r/actions/workflows/6":   `{"id":6,"state":"active"}`,
		"/repos/acme/o/actions/workflows/1": `{"id":1,"state":"active"}`,
		"/repos/me/r/actions/runs": `{"workflow_runs":[` + strings.Join([]string{
			run(9, 6, "ci", "main", "failure", 2*time.Hour),
			run(10, 6, "ci", "main", "failure", time.Hour),
			run(11, 2, "lint", "main", "success", time.Hour),
			run(12, 2, "lint", "main", "failure", 2*time.Hour),
			run(13, 3, "pr", "feature", "failure", time.Hour),
			strings.Replace(run(14, 4, "exhausted", "main", "failure", time.Hour), `"run_attempt":1`, `"run_attempt":3`, 1),
			strings.Replace(run(15, 5, "unknown attempt", "main", "failure", time.Hour), `,"run_attempt":1`, "", 1),
		}, ",") + `]}`,
		"/repos/me/r":                     `{"name":"r","owner":{"login":"me"},"permissions":{"push":true}}`,
		"/repos/me/old":                   `{"name":"old","owner":{"login":"me"},"archived":true,"permissions":{"push":true}}`,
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
		{name: "archived included", reactivate: true, includeArchive: true, want: []string{enable}},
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

func TestGetWorkflowsStatusQuiet(t *testing.T) {
	failed := fmt.Sprintf(`{"workflow_runs":[{"id":10,"workflow_id":2,"head_branch":"main","conclusion":"failure",
		"created_at":%q,"run_attempt":1}]}`, time.Now().Add(-time.Hour).Format(time.RFC3339))
	tests := []struct {
		name, runs          string
		restart, reactivate bool
		want                []string
	}{
		{name: "reactivate only skips runs", runs: unexpected, reactivate: true, want: []string{"PUT /repos/me/r/actions/workflows/1/enable"}},
		{name: "restart", runs: failed, restart: true, want: []string{"POST /repos/me/r/actions/runs/10/rerun"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, writes := serveGitHub(t, map[string]string{
				"/repos/me/r":                      `{"name":"r","owner":{"login":"me"},"permissions":{"push":true}}`,
				"/repos/me/r/actions/workflows":    `{"workflows":[{"id":1,"state":"disabled_inactivity"}]}`,
				"/repos/me/r/actions/runs":         tt.runs,
				"/repos/me/r/actions/runs/10/jobs": `{"total_count":1}`,
				"/repos/me/r/actions/workflows/2":  `{"id":2,"state":"active"}`,
			})
			ctx := AddBoolArgToContext(context.Background(), keyShouldRestartFailed, tt.restart)
			ctx = AddBoolArgToContext(ctx, keyShouldReactivateSuspendedWorkflows, tt.reactivate)
			ctx = AddStringArgToContext(ctx, keyLast, "30d")
			ctx = AddAnyArgToContext(ctx, keyRepos, []string{"me/r"})
			GetWorkflowsStatus(ctx, client, "me")
			if !slices.Equal(*writes, tt.want) {
				t.Errorf("writes = %q, want %q", *writes, tt.want)
			}
		})
	}
}

func TestGetWorkflowsStatusNoRestart(t *testing.T) {
	const active = `{"state":"active"}`
	// A case with its own repo reply also asks for reactivation.
	tests := []struct {
		name, workflow, jobs, repo string
		age                        time.Duration
	}{
		{name: "manually disabled workflow", workflow: `{"state":"disabled_manually"}`, age: time.Hour},
		{name: "unreadable workflow state", workflow: `broken`, age: time.Hour},
		{name: "run older than 30 days", workflow: active, age: 31 * 24 * time.Hour},
		{name: "run without jobs", workflow: active, jobs: `{"total_count":0}`, age: time.Hour},
		{name: "unreadable jobs", workflow: active, jobs: `broken`, age: time.Hour},
		{name: "no push permission", workflow: active, repo: `{"name":"r","owner":{"login":"me"},"permissions":{"push":false}}`, age: time.Hour},
		{name: "unknown permissions", workflow: active, repo: `{"name":"r","owner":{"login":"me"}}`, age: time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, writes := serveGitHub(t, map[string]string{
				"/repos/me/r": cmp.Or(tt.repo, `{"name":"r","owner":{"login":"me"},"permissions":{"push":true}}`),
				"/repos/me/r/actions/runs": fmt.Sprintf(`{"workflow_runs":[{"id":10,"workflow_id":2,"head_branch":"main",
					"conclusion":"failure","created_at":%q,"run_attempt":1}]}`, time.Now().Add(-tt.age).Format(time.RFC3339)),
				"/repos/me/r/actions/runs/10/jobs": cmp.Or(tt.jobs, `{"total_count":1}`),
				"/repos/me/r/actions/workflows":    `{"workflows":[{"id":1,"state":"disabled_inactivity"}]}`,
				"/repos/me/r/actions/workflows/2":  tt.workflow,
			})
			ctx := AddBoolArgToContext(context.Background(), keyShouldRestartFailed, true)
			ctx = AddBoolArgToContext(ctx, keyShouldReactivateSuspendedWorkflows, tt.repo != "")
			ctx = AddStringArgToContext(ctx, keyLast, "60d")
			ctx = AddAnyArgToContext(ctx, keyRepos, []string{"me/r"})
			GetWorkflowsStatus(ctx, client, "me")
			if len(*writes) != 0 {
				t.Errorf("writes = %q, want none", *writes)
			}
		})
	}
}

func TestGetWorkflowsStatusAllOff(t *testing.T) {
	client, _ := serveGitHub(t, map[string]string{"/user/repos": unexpected, "/user/orgs": unexpected})
	GetWorkflowsStatus(context.Background(), client, "me")
}

func TestAutoApprovePullRequestsSkipsWithoutRequests(t *testing.T) {
	tests := []struct {
		name, author, login, createdBy, reviewedBy string
	}{
		{name: "other author", author: "stranger", createdBy: "me"},
		{name: "own pull request", author: "me", login: "Me", reviewedBy: "trusted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, writes := serveGitHub(t, map[string]string{
				"/search/issues": fmt.Sprintf(`{"items":[{"number":7,"user":{"login":%q},
					"repository_url":"https://api.github.com/repos/me/r",
					"pull_request":{"url":"https://api.github.com/repos/me/r/pulls/7"}}]}`, tt.author),
				"/repos/me/r/pulls/7":         unexpected,
				"/repos/me/r/pulls/7/reviews": unexpected,
			})
			ctx := AddStringArgToContext(context.Background(), keyLogin, tt.login)
			ctx = AddStringArgToContext(ctx, keyShouldAutoApproveIfCreatedBy, tt.createdBy)
			ctx = AddStringArgToContext(ctx, keyShouldAutoApproveIfReviewedBy, tt.reviewedBy)
			AutoApprovePullRequests(ctx, client)
			if len(*writes) != 0 {
				t.Errorf("writes = %q, want none", *writes)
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
		{name: "workflows with merge", config: Config{Workflows: workflows(true, true)}, want: []string{mergeWrite}},
		{name: "workflows without merge", config: Config{Workflows: workflows(true, false)}},
		{name: "inactive workflows", config: Config{Workflows: workflows(false, true)}},
		// GitHub does not let the operator approve their own pull request, so someone else searches.
		{name: "search", config: Config{GithubLogin: "operator", Searches: searches(true)}, want: []string{approveWrite}},
		{name: "inactive search", config: Config{Searches: searches(false)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, writes := fakeGitHub(t, "me", "clean", "abc", `[]`)
			tt.config.GithubLogin = cmp.Or(tt.config.GithubLogin, "me")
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
