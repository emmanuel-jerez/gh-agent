package cli

import (
	"context"
	"fmt"

	"gh-agent/internal/github"
)

type prSummary struct {
	Stack  *github.PullRequestStack `json:"stack,omitempty"`
	Number int                      `json:"number"`
	Title  string                   `json:"title"`
	URL    string                   `json:"url"`
	State  string                   `json:"state"`
	Draft  bool                     `json:"draft"`
}

func summarize(pr *github.PullRequest) *prSummary {
	if pr == nil {
		return nil
	}
	return &prSummary{Number: pr.Number, Title: pr.Title, URL: pr.HTMLURL, State: pr.State, Draft: pr.Draft, Stack: pr.Stack}
}

func stackText(s *github.PullRequestStack) string {
	text := "Stack"
	if s.Number > 0 {
		text += fmt.Sprintf(" #%d", s.Number)
	}
	if s.Position > 0 && s.Size > 0 {
		text += fmt.Sprintf(" (%d of %d)", s.Position, s.Size)
	}
	return text + " targets " + s.Base.Ref
}

// findPR returns the open pull request whose head is branch, if any.
func (a *app) findPR(ctx context.Context, gh *github.Client, owner, repo, branch string) *github.PullRequest {
	prs, err := gh.ListPulls(ctx, owner, repo, "open", owner+":"+branch, 5)
	if err != nil || len(prs) == 0 {
		return nil
	}
	return &prs[0]
}
