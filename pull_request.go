package main

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"

	"github.com/google/go-github/v94/github"
)

// maxSearchPages - upper bound on the number of search result pages fetched per query
const maxSearchPages = 5

// maxReviewPages - upper bound on the number of review pages fetched per pull request
const maxReviewPages = 10

// ApprovePullRequest - approve pull request; when commitID is not empty the review is
// recorded against that commit. GitHub only rejects a commit id that is not part of the
// pull request, so pinning does not by itself invalidate the approval after a later push:
// whether a new head dismisses it depends on the branch protection setting
// "dismiss stale pull request approvals when new commits are pushed"
func ApprovePullRequest(ctx context.Context, client *github.Client, owner, repo string, prNumber int, commitID string) error {
	review := github.PullRequestReviewRequest{
		Event: new("APPROVE"),
	}
	if commitID != "" {
		review.CommitID = new(commitID)
	}
	_, _, err := client.PullRequests.CreateReview(ctx, owner, repo, prNumber, review)
	if err != nil {
		return fmt.Errorf("create review: %w", err)
	}
	return nil
}

// getOwnerAndRepoFromURL - take owner and repo from the last two segments of a
// repository API URL; both are empty when the URL does not carry them
func getOwnerAndRepoFromURL(url string) (owner, repo string) {
	parts := strings.Split(strings.Trim(url, "/"), "/")
	if len(parts) < 2 {
		return "", ""
	}
	owner, repo = parts[len(parts)-2], parts[len(parts)-1]
	if owner == "" || repo == "" {
		return "", ""
	}
	return owner, repo
}

// searchPullRequestIssues - run a search query and collect up to maxSearchPages pages of results
func searchPullRequestIssues(ctx context.Context, client *github.Client, query string) ([]*github.Issue, error) {
	opts := &github.SearchOptions{
		ListOptions: github.ListOptions{PerPage: 100},
	}
	var issues []*github.Issue
	nextPage := 0
	for range maxSearchPages {
		result, resp, err := client.Search.Issues(ctx, query, opts)
		if err != nil {
			return nil, fmt.Errorf("search issues: %w", err)
		}
		issues = append(issues, result.Issues...)
		nextPage = resp.NextPage
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	if nextPage != 0 {
		log.Printf("search %q truncated after %d pages", query, maxSearchPages)
	}
	return issues, nil
}

// listPullRequestReviews - collect every page of reviews of a pull request, oldest first;
// judging the last state changing review needs the complete list, so a run truncated by
// maxReviewPages fails closed with an error instead of returning a partial list
func listPullRequestReviews(ctx context.Context, client *github.Client, owner, repo string, prNumber int) ([]*github.PullRequestReview, error) {
	opts := &github.ListOptions{PerPage: 100}
	var reviews []*github.PullRequestReview
	for range maxReviewPages {
		pageReviews, resp, err := client.PullRequests.ListReviews(ctx, owner, repo, prNumber, opts)
		if err != nil {
			return nil, fmt.Errorf("list reviews: %w", err)
		}
		reviews = append(reviews, pageReviews...)
		if resp.NextPage == 0 {
			return reviews, nil
		}
		opts.Page = resp.NextPage
	}
	return nil, fmt.Errorf("review list longer than %d pages", maxReviewPages)
}

// hasCurrentHeadApprovalBy - report whether the last state changing review of login
// approves headSHA; COMMENTED reviews do not change state and are ignored, a later
// CHANGES_REQUESTED or DISMISSED review revokes an earlier approval
func hasCurrentHeadApprovalBy(reviews []*github.PullRequestReview, login, headSHA string) bool {
	if login == "" || headSHA == "" {
		return false
	}
	var last *github.PullRequestReview
	for _, review := range reviews {
		if review.GetUser().GetLogin() != login {
			continue
		}
		if strings.ToUpper(review.GetState()) == "COMMENTED" {
			continue
		}
		last = review
	}
	if last == nil {
		return false
	}
	return strings.ToUpper(last.GetState()) == "APPROVED" && last.GetCommitID() == headSHA
}

// hasReviewedHead - report whether login already gave a verdict on headSHA, or has a pending review of any commit:
// GitHub allows one pending review per user and refuses the approval until it is submitted or deleted. A dismissed
// approval and requested changes count too: repeating the approval would override a human decision
func hasReviewedHead(reviews []*github.PullRequestReview, login, headSHA string) bool {
	return slices.ContainsFunc(reviews, func(review *github.PullRequestReview) bool {
		state := strings.ToUpper(review.GetState())
		return strings.EqualFold(review.GetUser().GetLogin(), login) &&
			(state == "PENDING" || state != "COMMENTED" && review.GetCommitID() == headSHA)
	})
}

// searchSkipReason - why a search result is left alone without any request, "" when it must be looked at.
// GitHub refuses an approval of one's own pull request and records no review, so -watch would send it on every pass
func searchSkipReason(pr *github.Issue, login, createdBy, reviewedBy string) string {
	author := pr.GetUser().GetLogin()
	switch {
	case login != "" && strings.EqualFold(author, login):
		return "GitHub does not allow approving your own pull request"
	// Without a trusted reviewer only the author can qualify.
	case reviewedBy == "" && author != createdBy:
		return "no approval criterion met"
	}
	return ""
}

// autoApprovePullRequest - approve one search result when it meets a configured criterion
func autoApprovePullRequest(ctx context.Context, client *github.Client, pr *github.Issue) {
	verbose := GetBoolArgFromContext(ctx, keyVerbose)
	dry := GetBoolArgFromContext(ctx, keyDry)
	shouldAutoApproveIfReviewedBy := GetStringArgFromContext(ctx, keyShouldAutoApproveIfReviewedBy)
	shouldAutoApproveIfCreatedBy := GetStringArgFromContext(ctx, keyShouldAutoApproveIfCreatedBy)

	if pr == nil || pr.GetDraft() || !pr.IsPullRequest() {
		return
	}
	owner, repo := getOwnerAndRepoFromURL(pr.GetRepositoryURL())
	if owner == "" || repo == "" {
		if verbose {
			log.Printf("skipping %s: cannot read owner and repo from %q", pr.GetHTMLURL(), pr.GetRepositoryURL())
		}
		return
	}

	pull, _, err := client.PullRequests.Get(ctx, owner, repo, pr.GetNumber())
	if err != nil {
		log.Printf("get pull request %s/%s#%d: %v", owner, repo, pr.GetNumber(), err)
		return
	}
	headSHA := pull.GetHead().GetSHA()
	if headSHA == "" {
		if verbose {
			log.Printf("skipping %s: head SHA is unknown", pr.GetHTMLURL())
		}
		return
	}

	reviews, err := listPullRequestReviews(ctx, client, owner, repo, pr.GetNumber())
	if err != nil {
		log.Printf("list reviews of %s/%s#%d: %v", owner, repo, pr.GetNumber(), err)
		return
	}
	reason := ""
	switch {
	case pull.GetBase().GetRepo().GetArchived():
		reason = "the repository is archived"
	case hasReviewedHead(reviews, GetStringArgFromContext(ctx, keyLogin), headSHA):
		reason = "own review of this head, or a pending one, exists"
	case shouldAutoApproveIfCreatedBy != "" && pr.GetUser().GetLogin() == shouldAutoApproveIfCreatedBy:
	case !hasCurrentHeadApprovalBy(reviews, shouldAutoApproveIfReviewedBy, headSHA):
		reason = "no approval criterion met"
	}
	if reason != "" {
		if verbose {
			log.Printf("skipping %s (head %s): %s", pr.GetHTMLURL(), headSHA, reason)
		}
		return
	}

	if dry {
		log.Printf("[dry] would approve %s at %s", pr.GetHTMLURL(), headSHA)
		return
	}
	if err := ApprovePullRequest(ctx, client, owner, repo, pr.GetNumber(), headSHA); err != nil {
		log.Printf("approve %s/%s#%d: %v", owner, repo, pr.GetNumber(), err)
		return
	}
	PrintPullRequestApproveStatus(pr)
	SendTelegramMessage(ctx, fmt.Sprintf("Approved PR: %s\n%s", pr.GetHTMLURL(), pr.GetTitle()))
}

// AutoApprovePullRequests - auto approve pull requests
func AutoApprovePullRequests(ctx context.Context, client *github.Client) {
	verbose := GetBoolArgFromContext(ctx, keyVerbose)
	query := GetStringArgFromContext(ctx, keyQuery)
	shouldAutoApproveIfReviewedBy := GetStringArgFromContext(ctx, keyShouldAutoApproveIfReviewedBy)
	shouldAutoApproveIfCreatedBy := GetStringArgFromContext(ctx, keyShouldAutoApproveIfCreatedBy)

	if shouldAutoApproveIfCreatedBy == "" && shouldAutoApproveIfReviewedBy == "" {
		if verbose {
			log.Printf("skipping search %q: no auto approve criterion configured", query)
		}
		return
	}

	issues, err := searchPullRequestIssues(ctx, client, query)
	if err != nil {
		log.Printf("search %q: %v", query, err)
		return
	}

	login := GetStringArgFromContext(ctx, keyLogin)
	for _, pr := range issues {
		if reason := searchSkipReason(pr, login, shouldAutoApproveIfCreatedBy, shouldAutoApproveIfReviewedBy); reason != "" {
			if verbose {
				log.Printf("skipping %s: %s", pr.GetHTMLURL(), reason)
			}
			continue
		}
		autoApprovePullRequest(ctx, client, pr)
	}
}
