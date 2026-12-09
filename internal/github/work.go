package github

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// Work is the work behind an issue: its sub-issues, one level deep, and the
// pull requests that close it. It includes work in every repository the
// installation can see, private ones too: callers keep only public work.
type Work struct {
	// Ref is where GitHub answered from: another place than asked for when
	// the issue was transferred.
	Ref IssueRef
	// SubIssues are in the order GitHub keeps them, at most
	// MaxSubIssues.
	SubIssues []SubIssue
	// PullRequests close the issue itself, at most MaxPullRequests.
	PullRequests []PullRequest
}

// SubIssue is one sub-issue of an issue. It can be in any repository, in
// any org.
type SubIssue struct {
	// ID is the GraphQL node ID.
	ID    string
	Ref   IssueRef
	URL   string
	Title string
	// State is "open" or "closed".
	State string
	// StateReason is as for Issue.
	StateReason string
	// Visibility is the repository's: "public", "private" or "internal".
	Visibility   string
	ProjectItems []ProjectItem
	// PullRequests close the sub-issue, at most MaxPullRequests.
	PullRequests []PullRequest
}

// PullRequest is a pull request that closes an issue.
type PullRequest struct {
	Ref   IssueRef
	URL   string
	Title string
	// State is "open", "closed" or "merged".
	State string
	// Visibility is the repository's.
	Visibility string
}

// Bounds on what Work reads, which keep its cost down: GitHub charges for
// every node a query could return. GitHub allows at most 100 sub-issues per
// issue; more than MaxSubIssues are logged and left out.
const (
	MaxSubIssues    = 50
	MaxPullRequests = 10
)

// workQuery reads an issue's work. A sub-issue's project items are read as
// Issue reads them, so its status maps the same way.
var workQuery = `query($owner: String!, $repo: String!, $number: Int!, $statusField: String!, $subIssues: Boolean!) {
  repository(owner: $owner, name: $repo) { issue(number: $number) {
    number url repository { name owner { login } }
    closedByPullRequestsReferences(first: ` + strconv.Itoa(MaxPullRequests) + `, includeClosedPrs: true) { totalCount nodes { ...pullRequestFields } }
    subIssues(first: ` + strconv.Itoa(MaxSubIssues) + `) @include(if: $subIssues) { totalCount nodes {
      id number url title state stateReason
      repository { name visibility owner { login } }
      projectItems(first: 10, includeArchived: false) { totalCount nodes { ...projectItemFields } }
      closedByPullRequestsReferences(first: ` + strconv.Itoa(MaxPullRequests) + `, includeClosedPrs: true) { totalCount nodes { ...pullRequestFields } }
    } }
  } }
}
fragment pullRequestFields on PullRequest {
  number url title state
  repository { name visibility owner { login } }
}
fragment projectItemFields on ProjectV2Item {
  project { number owner { ... on Organization { login } ... on User { login } } }
  status: fieldValueByName(name: $statusField) {
    ... on ProjectV2ItemFieldSingleSelectValue { name }
  }
}`

type repositoryNode struct {
	Name       string `json:"name"`
	Visibility string `json:"visibility"`
	Owner      struct {
		Login string `json:"login"`
	} `json:"owner"`
}

type pullRequestNodes struct {
	TotalCount int `json:"totalCount"`
	// Nodes are pointers: one the installation can't see is null.
	Nodes []*struct {
		Number     int32          `json:"number"`
		URL        string         `json:"url"`
		Title      string         `json:"title"`
		State      string         `json:"state"`
		Repository repositoryNode `json:"repository"`
	} `json:"nodes"`
}

func (p pullRequestNodes) pullRequests() []PullRequest {
	var out []PullRequest
	for _, n := range p.Nodes {
		if n == nil || n.Number == 0 {
			continue
		}
		out = append(out, PullRequest{
			Ref:        IssueRef{Org: n.Repository.Owner.Login, Repo: n.Repository.Name, Number: n.Number},
			URL:        n.URL,
			Title:      n.Title,
			State:      strings.ToLower(n.State),
			Visibility: strings.ToLower(n.Repository.Visibility),
		})
	}
	return out
}

// Work reads the work behind one issue. Its sub-issues cost most of the
// read, so they are read only when subIssues is set: a caller that knows
// the issue has none (Issue.SubIssues) leaves it unset. It returns
// ErrNotFound as Issue does. Sub-issues and pull requests GitHub refuses or nulls are left out,
// as are another org's project items the installation can't see: callers
// read those through that org's installation, as for Issue.
func (c *Client) Work(ctx context.Context, owner, repo string, number int32, statusField string, subIssues bool) (*Work, error) {
	var out struct {
		Repository *struct {
			Issue *struct {
				Number     int32            `json:"number"`
				URL        string           `json:"url"`
				Repository repositoryNode   `json:"repository"`
				ClosedBy   pullRequestNodes `json:"closedByPullRequestsReferences"`
				SubIssues  struct {
					TotalCount int `json:"totalCount"`
					Nodes      []*struct {
						ID           string           `json:"id"`
						Number       int32            `json:"number"`
						URL          string           `json:"url"`
						Title        string           `json:"title"`
						State        string           `json:"state"`
						StateReason  string           `json:"stateReason"`
						Repository   repositoryNode   `json:"repository"`
						ProjectItems projectItems     `json:"projectItems"`
						ClosedBy     pullRequestNodes `json:"closedByPullRequestsReferences"`
					} `json:"nodes"`
				} `json:"subIssues"`
			} `json:"issue"`
		} `json:"repository"`
	}
	err := c.query(ctx, workQuery, map[string]any{
		"owner": owner, "repo": repo, "number": number, "statusField": statusFieldOrDefault(statusField), "subIssues": subIssues,
	}, &out)
	errs, isErrs := errors.AsType[Errors](err)
	if err != nil && !(isErrs && errs.workIgnorable()) {
		return nil, err
	}
	if out.Repository == nil || out.Repository.Issue == nil {
		if isErrs && !errs.notFound() {
			return nil, errs
		}
		return nil, ErrNotFound
	}
	is := out.Repository.Issue
	logTruncated(ctx, is.URL, "sub-issues", len(is.SubIssues.Nodes), is.SubIssues.TotalCount)
	logTruncated(ctx, is.URL, "closing pull requests", len(is.ClosedBy.Nodes), is.ClosedBy.TotalCount)
	w := &Work{
		Ref:          IssueRef{Org: is.Repository.Owner.Login, Repo: is.Repository.Name, Number: is.Number},
		PullRequests: is.ClosedBy.pullRequests(),
	}
	for _, n := range is.SubIssues.Nodes {
		if n == nil || n.ID == "" {
			continue
		}
		n.ProjectItems.logTruncated(ctx, n.URL)
		w.SubIssues = append(w.SubIssues, SubIssue{
			ID:           n.ID,
			Ref:          IssueRef{Org: n.Repository.Owner.Login, Repo: n.Repository.Name, Number: n.Number},
			URL:          n.URL,
			Title:        n.Title,
			State:        strings.ToLower(n.State),
			StateReason:  strings.ToLower(n.StateReason),
			Visibility:   strings.ToLower(n.Repository.Visibility),
			ProjectItems: n.ProjectItems.items(),
			PullRequests: n.ClosedBy.pullRequests(),
		})
	}
	return w, nil
}

// workIgnorable reports whether the data that came with a Work read's
// errors can be used: each is ignorable as for Issue, so pull requests
// GitHub refuses are left out, or refuses one sub-issue, which comes back
// null and is left out. GitHub refuses, rather than nulls, work in a
// repository the installation can't see. Any other error, such as a
// timeout on one sub-issue, isn't ignorable: leaving the sub-issue out
// would change the post's totals and could move its stage back. Nor is an
// error about the whole list of sub-issues: an empty list would read as no
// work.
func (e Errors) workIgnorable() bool {
	for _, x := range e {
		if x.Type == "NOT_FOUND" || slices.Contains(x.Path, any("projectItems")) || x.refusedPullRequests() || (x.refused() && aboutOneNode(x.Path)) {
			continue
		}
		return false
	}
	return len(e) > 0
}

// aboutOneNode reports whether path points into one sub-issue: "subIssues",
// then "nodes" and an index.
func aboutOneNode(path []any) bool {
	for i, p := range path {
		if p == any("subIssues") && i+2 < len(path) && path[i+1] == any("nodes") {
			if _, ok := path[i+2].(float64); ok {
				return true
			}
		}
	}
	return false
}
