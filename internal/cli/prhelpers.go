package cli

import (
	"context"

	"gh-agent/internal/github"
)

type prSummary struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	State  string `json:"state"`
	Draft  bool   `json:"draft"`
}

func summarize(pr *github.PullRequest) *prSummary {
	if pr == nil {
		return nil
	}
	return &prSummary{Number: pr.Number, Title: pr.Title, URL: pr.HTMLURL, State: pr.State, Draft: pr.Draft}
}

// findPR returns the open pull request whose head is branch, if any.
func (a *app) findPR(ctx context.Context, gh *github.Client, owner, repo, branch string) *github.PullRequest {
	prs, err := gh.ListPulls(ctx, owner, repo, "open", owner+":"+branch, 5)
	if err != nil || len(prs) == 0 {
		return nil
	}
	return &prs[0]
}
