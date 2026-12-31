package main

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/go-github/v94/github"
	"github.com/thoas/go-funk"
)

const (
	// listPerPage is the maximum page size the GitHub REST API accepts.
	listPerPage = 100
	// maxWorkflowRunPages bounds the number of workflow run pages fetched per event.
	maxWorkflowRunPages = 5
	// maxConcurrentRepos bounds parallel repository workers to stay below GitHub secondary rate limits.
	maxConcurrentRepos = 8
	// maxRunAttempts is the attempt after which a failed run is left alone, so a broken workflow is not restarted forever.
	maxRunAttempts = 3
	// maxRunAge is how long after its creation GitHub still accepts a re-run of a run.
	maxRunAge = 30 * 24 * time.Hour
)

// Task - struct of a task
type Task struct {
	owner                              string
	repo                               string
	dry                                bool
	shouldRestartFailed                bool
	shouldReactivateSuspendedWorkflows bool
	verbose                            bool
	last                               string
}

func reactivateSuspendedWorkflows(ctx context.Context, client *github.Client, task Task) error {
	opt := &github.ListOptions{PerPage: listPerPage}
	for {
		workflows, resp, err := client.Actions.ListWorkflows(ctx, task.owner, task.repo, opt)
		if err != nil {
			return fmt.Errorf("list workflows: %w", err)
		}
		for _, workflow := range workflows.Workflows {
			if workflow.GetState() != "disabled_inactivity" {
				continue
			}
			if task.dry {
				if task.verbose {
					log.Printf("[dry] %s/%s - %q would be reactivated", task.owner, task.repo, workflow.GetName())
				}
				continue
			}
			if _, err := client.Actions.EnableWorkflowByID(ctx, task.owner, task.repo, workflow.GetID()); err != nil {
				log.Println(err.Error())
				continue
			}
			PrintReactivateWorkflowsStatus(task, workflow)
		}
		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}
	return nil
}

func getWorkflowRuns(ctx context.Context, client *github.Client, task Task) ([]*github.WorkflowRun, error) {
	daysNumber, err := parseDaysNumberFlag(task.last)
	if err != nil {
		return nil, err
	}
	created := ">=" + time.Now().AddDate(0, 0, -daysNumber).Format("2006-01-02")
	var runs []*github.WorkflowRun
	var truncatedAt time.Time
	for _, event := range []string{"push", "schedule", "workflow_dispatch"} {
		eventRuns, eventTruncatedAt, err := listEventRuns(ctx, client, task, event, created)
		if err != nil {
			return nil, err
		}
		runs = append(runs, eventRuns...)
		if eventTruncatedAt.After(truncatedAt) {
			truncatedAt = eventTruncatedAt
		}
	}
	if truncatedAt.IsZero() {
		return runs, nil
	}
	// A newer run of the same workflow may be missing, so an older run must not pass for the latest one.
	log.Printf("%s/%s - too many workflow runs: ignoring those created up to %s", task.owner, task.repo, truncatedAt.Format(time.RFC3339))
	return slices.DeleteFunc(runs, func(run *github.WorkflowRun) bool {
		return !run.GetCreatedAt().After(truncatedAt)
	}), nil
}

// listEventRuns returns up to maxWorkflowRunPages pages of runs, newest first. When there are more, truncatedAt is the
// creation time up to which runs may be missing; otherwise it is zero.
func listEventRuns(ctx context.Context, client *github.Client, task Task, event, created string) (runs []*github.WorkflowRun, truncatedAt time.Time, err error) {
	opt := &github.ListWorkflowRunsOptions{
		Event:       event,
		Created:     created,
		ListOptions: github.ListOptions{PerPage: listPerPage},
		// Never read, and can be more than half of a page.
		ExcludePullRequests: true,
	}
	oldest := time.Now()
	for range maxWorkflowRunPages {
		page, resp, err := client.Actions.ListRepositoryWorkflowRuns(ctx, task.owner, task.repo, opt)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("list workflow runs: %w", err)
		}
		runs = append(runs, page.WorkflowRuns...)
		if resp.NextPage == 0 {
			return runs, time.Time{}, nil
		}
		if len(runs) > 0 {
			oldest = runs[len(runs)-1].GetCreatedAt().Time
		}
		opt.Page = resp.NextPage
	}
	return runs, oldest, nil
}

// restartRefusal returns why a failed run must not be restarted, "" when it may. GitHub refuses some re-runs without
// raising the run attempt, so sending them would repeat on every -watch pass.
func restartRefusal(ctx context.Context, client *github.Client, task Task, run *github.WorkflowRun) (string, error) {
	if attempt := run.GetRunAttempt(); attempt < 1 || attempt >= maxRunAttempts {
		return fmt.Sprintf("attempt %d of %d", attempt, maxRunAttempts), nil
	}
	if time.Since(run.GetCreatedAt().Time) > maxRunAge {
		return "created more than 30 days ago", nil
	}
	workflow, _, err := client.Actions.GetWorkflowByID(ctx, task.owner, task.repo, run.GetWorkflowID())
	if err != nil {
		return "", fmt.Errorf("get workflow: %w", err)
	}
	state := workflow.GetState()
	// A real run would have reactivated the workflow before getting here.
	reactivated := task.dry && task.shouldReactivateSuspendedWorkflows && state == "disabled_inactivity"
	if state != "active" && !reactivated {
		return fmt.Sprintf("workflow state %q", state), nil
	}
	// GitHub refuses to re-run a run without jobs, as left by an invalid workflow file.
	jobs, _, err := client.Actions.ListWorkflowJobs(ctx, task.owner, task.repo, run.GetID(),
		&github.ListWorkflowJobsOptions{ListOptions: github.ListOptions{PerPage: 1}})
	if err != nil {
		return "", fmt.Errorf("list workflow jobs: %w", err)
	}
	if jobs.GetTotalCount() == 0 {
		return "run has no jobs", nil
	}
	return "", nil
}

func restartFailedRuns(ctx context.Context, client *github.Client, task Task, runs []*github.WorkflowRun) {
	for _, run := range runs {
		if run.GetConclusion() != "failure" {
			continue
		}
		reason, err := restartRefusal(ctx, client, task, run)
		if err != nil {
			log.Printf("%s/%s - not restarting run %q (%d): %v", task.owner, task.repo, run.GetName(), run.GetID(), err)
			continue
		}
		if reason != "" {
			if task.verbose {
				log.Printf("%s/%s - not restarting run %q (%d): %s", task.owner, task.repo, run.GetName(), run.GetID(), reason)
			}
			continue
		}
		if task.dry {
			log.Printf("[dry] %s/%s - run %q (%d) would be restarted", task.owner, task.repo, run.GetName(), run.GetID())
			continue
		}
		if _, err := client.Actions.RerunWorkflowByID(ctx, task.owner, task.repo, run.GetID()); err != nil {
			log.Printf("%s/%s: %v", task.owner, task.repo, err)
			continue
		}
		log.Printf("%s/%s - run %q (%d) was restarted after attempt %d", task.owner, task.repo, run.GetName(), run.GetID(), run.GetRunAttempt())
	}
}

func worker(ctx context.Context, client *github.Client, task Task, wg *sync.WaitGroup, semaphore chan struct{}) {
	defer wg.Done()
	semaphore <- struct{}{}
	defer func() { <-semaphore }()

	if task.shouldReactivateSuspendedWorkflows {
		if err := reactivateSuspendedWorkflows(ctx, client, task); err != nil {
			log.Printf("%s/%s: reactivating workflows: %v", task.owner, task.repo, err)
		}
	}
	// Without a report or a restart nothing would use the runs.
	if !task.verbose && !task.shouldRestartFailed {
		return
	}
	runs, err := getWorkflowRuns(ctx, client, task)
	if err != nil {
		log.Printf("%s/%s: %v", task.owner, task.repo, err)
		return
	}
	filteredRuns, err := ProcessingWorkflowRuns(task, runs)
	if err != nil {
		log.Printf("%s/%s: %v", task.owner, task.repo, err)
		return
	}
	if len(filteredRuns) == 0 {
		return
	}
	if task.verbose {
		PrintRunnersStatus(task, filteredRuns)
	}
	if task.shouldRestartFailed {
		restartFailedRuns(ctx, client, task, filteredRuns)
	}
}

func listOrgRepositories(ctx context.Context, client *github.Client, org string) ([]*github.Repository, error) {
	var repos []*github.Repository
	opt := &github.RepositoryListByOrgOptions{ListOptions: github.ListOptions{PerPage: listPerPage}}
	for {
		pageRepos, resp, err := client.Repositories.ListByOrg(ctx, org, opt)
		if err != nil {
			return nil, fmt.Errorf("list organization repositories: %w", err)
		}
		repos = append(repos, pageRepos...)
		if resp.NextPage == 0 {
			return repos, nil
		}
		opt.Page = resp.NextPage
	}
}

func listOwnRepositories(ctx context.Context, client *github.Client) ([]*github.Repository, error) {
	var repos []*github.Repository
	opt := &github.RepositoryListByAuthenticatedUserOptions{
		Affiliation: "owner",
		ListOptions: github.ListOptions{PerPage: listPerPage},
	}
	for {
		pageRepos, resp, err := client.Repositories.ListByAuthenticatedUser(ctx, opt)
		if err != nil {
			return nil, fmt.Errorf("list own repositories: %w", err)
		}
		repos = append(repos, pageRepos...)
		if resp.NextPage == 0 {
			return repos, nil
		}
		opt.Page = resp.NextPage
	}
}

func listOrganizations(ctx context.Context, client *github.Client) ([]*github.Organization, error) {
	var orgs []*github.Organization
	opt := &github.ListOptions{PerPage: listPerPage}
	for {
		pageOrgs, resp, err := client.Organizations.List(ctx, "", opt)
		if err != nil {
			return nil, fmt.Errorf("list organizations: %w", err)
		}
		orgs = append(orgs, pageOrgs...)
		if resp.NextPage == 0 {
			return orgs, nil
		}
		opt.Page = resp.NextPage
	}
}

// splitRepo splits an "owner/repo" config entry; ok is false for any other format.
func splitRepo(fullName string) (owner, repo string, ok bool) {
	owner, repo, ok = strings.Cut(fullName, "/")
	return owner, repo, ok && owner != "" && repo != "" && !strings.Contains(repo, "/")
}

// listConfiguredRepositories fetches the repositories named in the config; one that fails is logged and left out.
func listConfiguredRepositories(ctx context.Context, client *github.Client, fullNames []string) []*github.Repository {
	// Results are written by index to keep the config order; a failed entry stays nil.
	repos := make([]*github.Repository, len(fullNames))
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, maxConcurrentRepos)
	for i, fullName := range fullNames {
		owner, name, ok := splitRepo(fullName)
		if !ok {
			log.Printf("skipping repository %q: want owner/repo", fullName)
			continue
		}
		semaphore <- struct{}{}
		wg.Go(func() {
			defer func() { <-semaphore }()
			repo, _, err := client.Repositories.Get(ctx, owner, name)
			if err != nil {
				log.Printf("%s: %v", fullName, err)
				return
			}
			repos[i] = repo
		})
	}
	wg.Wait()
	return slices.DeleteFunc(repos, func(repo *github.Repository) bool { return repo == nil })
}

func addTasksForLogin(ctx context.Context, client *github.Client, tasks *[]Task, userLogin, org string) error {
	var repos []*github.Repository
	var err error
	fallbackOwner := org
	if userLogin == "" {
		repos, err = listOrgRepositories(ctx, client, org)
	} else {
		fallbackOwner = userLogin
		repos, err = listOwnRepositories(ctx, client)
	}
	if err != nil {
		return err
	}
	appendTasks(ctx, tasks, repos, fallbackOwner)
	return nil
}

// writeRefusal returns why GitHub refuses workflow enables and re-runs in repo, "" when it accepts them.
func writeRefusal(repo *github.Repository) string {
	switch {
	case repo.GetArchived():
		return "the repository is archived"
	case !repo.GetPermissions().GetPush():
		return "no write access to the repository"
	}
	return ""
}

// appendTasks adds a task for every repository, leaving out archived ones when configured.
func appendTasks(ctx context.Context, tasks *[]Task, repos []*github.Repository, fallbackOwner string) {
	if GetBoolArgFromContext(ctx, keySkipArchive) {
		repos = funk.Filter(repos, func(repo *github.Repository) bool {
			return !repo.GetArchived()
		}).([]*github.Repository)
	}
	dry := GetBoolArgFromContext(ctx, keyDry)
	shouldRestartFailed := GetBoolArgFromContext(ctx, keyShouldRestartFailed)
	shouldReactivateSuspendedWorkflows := GetBoolArgFromContext(ctx, keyShouldReactivateSuspendedWorkflows)
	verbose := GetBoolArgFromContext(ctx, keyVerbose)
	last := GetStringArgFromContext(ctx, keyLast)
	for _, repo := range repos {
		owner := repo.GetOwner().GetLogin()
		if owner == "" {
			owner = fallbackOwner
		}
		task := Task{
			owner:                              owner,
			repo:                               repo.GetName(),
			dry:                                dry,
			shouldRestartFailed:                shouldRestartFailed,
			shouldReactivateSuspendedWorkflows: shouldReactivateSuspendedWorkflows,
			verbose:                            verbose,
			last:                               last,
		}
		if reason := writeRefusal(repo); reason != "" && (shouldRestartFailed || shouldReactivateSuspendedWorkflows) {
			if verbose {
				log.Printf("%s/%s - not restarting or reactivating: %s", task.owner, task.repo, reason)
			}
			task.shouldRestartFailed, task.shouldReactivateSuspendedWorkflows = false, false
		}
		*tasks = append(*tasks, task)
	}
}

// listTasks returns the tasks of the configured repositories or, when none are configured, of every repository owned by
// the user and their organizations.
func listTasks(ctx context.Context, client *github.Client, userLogin string) []Task {
	tasks := []Task{}
	if fullNames, _ := GetAnyArgFromContext(ctx, keyRepos).([]string); len(fullNames) > 0 {
		appendTasks(ctx, &tasks, listConfiguredRepositories(ctx, client, fullNames), "")
		return tasks
	}
	if err := addTasksForLogin(ctx, client, &tasks, userLogin, ""); err != nil {
		log.Printf("%s: %v", userLogin, err)
	}
	orgs, err := listOrganizations(ctx, client)
	if err != nil {
		log.Println(err)
	}
	for _, org := range orgs {
		if err := addTasksForLogin(ctx, client, &tasks, "", org.GetLogin()); err != nil {
			log.Printf("%s: %v", org.GetLogin(), err)
		}
	}
	return tasks
}

// GetWorkflowsStatus - get workflows status
func GetWorkflowsStatus(ctx context.Context, client *github.Client, userLogin string) {
	// Without a report, a restart or a reactivation no worker would do anything.
	if !GetBoolArgFromContext(ctx, keyVerbose) && !GetBoolArgFromContext(ctx, keyShouldRestartFailed) &&
		!GetBoolArgFromContext(ctx, keyShouldReactivateSuspendedWorkflows) {
		return
	}
	tasks := listTasks(ctx, client, userLogin)
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, maxConcurrentRepos)
	for _, task := range tasks {
		wg.Add(1)
		go worker(ctx, client, task, &wg, semaphore)
	}
	wg.Wait()
}
