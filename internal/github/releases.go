package github

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Milestone is what feedback-sync reads about a GitHub milestone.
type Milestone struct {
	Org    string
	Repo   string
	Number int32
	URL    string
	Title  string
	// Description is the milestone's description, as markdown: GitHub
	// doesn't render milestone descriptions.
	Description string
	// State is "open" or "closed".
	State string
	// DueOn is the due date, or zero when it has none.
	DueOn     time.Time
	UpdatedAt time.Time
	// Visibility is the repository's: "public", "private" or "internal".
	Visibility string
	// Issues are the numbers of the issues on the milestone, all in its
	// repository.
	Issues []int32
}

const milestoneFields = `
fragment milestoneFields on Milestone {
  number url title description state dueOn updatedAt
  issues(first: 100) { pageInfo { hasNextPage endCursor } nodes { number } }
}`

type pageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type milestoneIssues struct {
	PageInfo pageInfo `json:"pageInfo"`
	Nodes    []*struct {
		Number int32 `json:"number"`
	} `json:"nodes"`
}

func (m milestoneIssues) numbers() []int32 {
	var out []int32
	for _, n := range m.Nodes {
		if n != nil && n.Number > 0 {
			out = append(out, n.Number)
		}
	}
	return out
}

type milestoneNode struct {
	Number      int32           `json:"number"`
	URL         string          `json:"url"`
	Title       string          `json:"title"`
	Description *string         `json:"description"`
	State       string          `json:"state"`
	DueOn       *time.Time      `json:"dueOn"`
	UpdatedAt   time.Time       `json:"updatedAt"`
	Issues      milestoneIssues `json:"issues"`
}

func (n *milestoneNode) milestone(org, repo, visibility string) Milestone {
	m := Milestone{
		Org: org, Repo: repo, Number: n.Number, URL: n.URL, Title: n.Title,
		State: strings.ToLower(n.State), UpdatedAt: n.UpdatedAt,
		Visibility: strings.ToLower(visibility), Issues: n.Issues.numbers(),
	}
	if n.Description != nil {
		m.Description = *n.Description
	}
	if n.DueOn != nil {
		m.DueOn = *n.DueOn
	}
	return m
}

type repositoryOwner struct {
	Name       string `json:"name"`
	Visibility string `json:"visibility"`
	Owner      struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// Milestone reads one milestone and every issue on it. It returns
// ErrNotFound when the repository or milestone doesn't exist, was deleted,
// or the installation can't see it.
func (c *Client) Milestone(ctx context.Context, owner, repo string, number int32) (*Milestone, error) {
	const q = `query($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) {
    name visibility owner { login }
    milestone(number: $number) { ...milestoneFields }
  }
}` + milestoneFields
	var out struct {
		Repository *struct {
			repositoryOwner
			Milestone *milestoneNode `json:"milestone"`
		} `json:"repository"`
	}
	err := c.query(ctx, q, map[string]any{"owner": owner, "repo": repo, "number": number}, &out)
	errs, isErrs := errors.AsType[Errors](err)
	if err != nil && !(isErrs && errs.notFound()) {
		return nil, err
	}
	if out.Repository == nil || out.Repository.Milestone == nil {
		return nil, ErrNotFound
	}
	r := out.Repository
	n := r.Milestone
	if err := c.milestoneIssues(ctx, r.Owner.Login, r.Name, n); err != nil {
		return nil, err
	}
	m := n.milestone(r.Owner.Login, r.Name, r.Visibility)
	return &m, nil
}

// Milestones reads every milestone in a repository, open and closed, with
// the issues on each. It returns ErrNotFound when the repository doesn't
// exist or the installation can't see it.
func (c *Client) Milestones(ctx context.Context, owner, repo string) ([]Milestone, error) {
	const q = `query($owner: String!, $repo: String!, $after: String) {
  repository(owner: $owner, name: $repo) {
    name visibility owner { login }
    milestones(first: 50, after: $after, states: [OPEN, CLOSED], orderBy: {field: NUMBER, direction: ASC}) {
      pageInfo { hasNextPage endCursor }
      nodes { ...milestoneFields }
    }
  }
}` + milestoneFields
	var out []Milestone
	var after *string
	for {
		var resp struct {
			Repository *struct {
				repositoryOwner
				Milestones struct {
					PageInfo pageInfo         `json:"pageInfo"`
					Nodes    []*milestoneNode `json:"nodes"`
				} `json:"milestones"`
			} `json:"repository"`
		}
		err := c.query(ctx, q, map[string]any{"owner": owner, "repo": repo, "after": after}, &resp)
		errs, isErrs := errors.AsType[Errors](err)
		if err != nil && !(isErrs && errs.notFound()) {
			return nil, fmt.Errorf("listing the milestones of %s/%s: %w", owner, repo, err)
		}
		r := resp.Repository
		if r == nil {
			return nil, ErrNotFound
		}
		for _, n := range r.Milestones.Nodes {
			if n == nil || n.Number <= 0 {
				continue
			}
			if err := c.milestoneIssues(ctx, r.Owner.Login, r.Name, n); err != nil {
				return nil, err
			}
			out = append(out, n.milestone(r.Owner.Login, r.Name, r.Visibility))
		}
		if !r.Milestones.PageInfo.HasNextPage {
			return out, nil
		}
		cursor := r.Milestones.PageInfo.EndCursor
		after = &cursor
	}
}

// milestoneIssues reads the rest of a milestone's issues when they didn't
// fit in the first page.
func (c *Client) milestoneIssues(ctx context.Context, owner, repo string, n *milestoneNode) error {
	const q = `query($owner: String!, $repo: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $repo) {
    milestone(number: $number) { issues(first: 100, after: $after) { pageInfo { hasNextPage endCursor } nodes { number } } }
  }
}`
	page := n.Issues.PageInfo
	for page.HasNextPage {
		var resp struct {
			Repository *struct {
				Milestone *struct {
					Issues milestoneIssues `json:"issues"`
				} `json:"milestone"`
			} `json:"repository"`
		}
		err := c.query(ctx, q, map[string]any{"owner": owner, "repo": repo, "number": n.Number, "after": page.EndCursor}, &resp)
		if err != nil {
			return fmt.Errorf("reading the issues of milestone %d in %s/%s: %w", n.Number, owner, repo, err)
		}
		if resp.Repository == nil || resp.Repository.Milestone == nil {
			return fmt.Errorf("reading the issues of milestone %d in %s/%s: %w", n.Number, owner, repo, ErrNotFound)
		}
		got := resp.Repository.Milestone.Issues
		n.Issues.Nodes = append(n.Issues.Nodes, got.Nodes...)
		page = got.PageInfo
	}
	n.Issues.PageInfo = page
	return nil
}

// Discussion is what feedback-sync reads about a GitHub discussion.
type Discussion struct {
	Org    string
	Repo   string
	Number int32
	URL    string
	Title  string
	// BodyHTML is the body as GitHub renders it, before sanitising.
	BodyHTML string
	// Category is the slug of the discussion's category, and CategoryName
	// its name.
	Category     string
	CategoryName string
	Labels       []string
	ThumbsUp     int
	// Visibility is the repository's: "public", "private" or "internal".
	Visibility  string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	PublishedAt time.Time
}

// Discussion reads one discussion. It returns ErrNotFound when the
// repository or discussion doesn't exist, was deleted, or the installation
// can't see it. A transferred discussion may come back from its new
// repository, so callers compare Org and Repo.
func (c *Client) Discussion(ctx context.Context, owner, repo string, number int32) (*Discussion, error) {
	const q = `query($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) {
    discussion(number: $number) {
      number url title bodyHTML createdAt updatedAt publishedAt
      category { slug name }
      labels(first: 100) { totalCount nodes { name } }
      reactions(content: THUMBS_UP) { totalCount }
      repository { name visibility owner { login } }
    }
  }
}`
	var out struct {
		Repository *struct {
			Discussion *struct {
				Number      int32      `json:"number"`
				URL         string     `json:"url"`
				Title       string     `json:"title"`
				BodyHTML    string     `json:"bodyHTML"`
				CreatedAt   time.Time  `json:"createdAt"`
				UpdatedAt   time.Time  `json:"updatedAt"`
				PublishedAt *time.Time `json:"publishedAt"`
				Category    *struct {
					Slug string `json:"slug"`
					Name string `json:"name"`
				} `json:"category"`
				Labels *struct {
					TotalCount int `json:"totalCount"`
					Nodes      []struct {
						Name string `json:"name"`
					} `json:"nodes"`
				} `json:"labels"`
				Reactions struct {
					TotalCount int `json:"totalCount"`
				} `json:"reactions"`
				Repository repositoryOwner `json:"repository"`
			} `json:"discussion"`
		} `json:"repository"`
	}
	err := c.query(ctx, q, map[string]any{"owner": owner, "repo": repo, "number": number}, &out)
	errs, isErrs := errors.AsType[Errors](err)
	if err != nil && !(isErrs && errs.notFound()) {
		return nil, err
	}
	if out.Repository == nil || out.Repository.Discussion == nil {
		return nil, ErrNotFound
	}
	n := out.Repository.Discussion
	d := &Discussion{
		Org: n.Repository.Owner.Login, Repo: n.Repository.Name, Number: n.Number, URL: n.URL,
		Title: n.Title, BodyHTML: n.BodyHTML, ThumbsUp: n.Reactions.TotalCount,
		Visibility: strings.ToLower(n.Repository.Visibility),
		CreatedAt:  n.CreatedAt, UpdatedAt: n.UpdatedAt, PublishedAt: n.CreatedAt,
	}
	if n.PublishedAt != nil {
		d.PublishedAt = *n.PublishedAt
	}
	if n.Category != nil {
		d.Category, d.CategoryName = n.Category.Slug, n.Category.Name
	}
	if n.Labels != nil {
		logTruncated(ctx, n.URL, "labels", len(n.Labels.Nodes), n.Labels.TotalCount)
		for _, l := range n.Labels.Nodes {
			d.Labels = append(d.Labels, l.Name)
		}
	}
	return d, nil
}

// DiscussionSummary is what a listing of a category says about a
// discussion: enough to tell whether its entry is out of date.
type DiscussionSummary struct {
	Number    int32
	UpdatedAt time.Time
	ThumbsUp  int
}

// DiscussionCategory is a repository's discussion category and what is in
// it.
type DiscussionCategory struct {
	// Visibility is the repository's: "public", "private" or "internal".
	Visibility string
	// Found is false when the repository has no such category, and so no
	// discussions in it.
	Found       bool
	Discussions []DiscussionSummary
}

// DiscussionCategory lists the discussions in a repository's category,
// named by its slug or name, ignoring case. It returns ErrNotFound when the
// repository doesn't exist or the installation can't see it.
func (c *Client) DiscussionCategory(ctx context.Context, owner, repo, category string) (*DiscussionCategory, error) {
	const cq = `query($owner: String!, $repo: String!) {
  repository(owner: $owner, name: $repo) { visibility discussionCategories(first: 100) { nodes { id slug name } } }
}`
	var cats struct {
		Repository *struct {
			Visibility           string `json:"visibility"`
			DiscussionCategories struct {
				Nodes []*struct {
					ID   string `json:"id"`
					Slug string `json:"slug"`
					Name string `json:"name"`
				} `json:"nodes"`
			} `json:"discussionCategories"`
		} `json:"repository"`
	}
	err := c.query(ctx, cq, map[string]any{"owner": owner, "repo": repo}, &cats)
	errs, isErrs := errors.AsType[Errors](err)
	if err != nil && !(isErrs && errs.notFound()) {
		return nil, fmt.Errorf("reading the discussion categories of %s/%s: %w", owner, repo, err)
	}
	if cats.Repository == nil {
		return nil, ErrNotFound
	}
	out := &DiscussionCategory{Visibility: strings.ToLower(cats.Repository.Visibility)}
	var id string
	for _, n := range cats.Repository.DiscussionCategories.Nodes {
		if n != nil && (strings.EqualFold(n.Slug, category) || strings.EqualFold(n.Name, category)) {
			id = n.ID
			break
		}
	}
	if id == "" {
		return out, nil
	}
	out.Found = true

	const q = `query($owner: String!, $repo: String!, $category: ID!, $after: String) {
  repository(owner: $owner, name: $repo) {
    discussions(first: 100, after: $after, categoryId: $category) {
      pageInfo { hasNextPage endCursor }
      nodes { number updatedAt reactions(content: THUMBS_UP) { totalCount } }
    }
  }
}`
	var after *string
	for {
		var resp struct {
			Repository *struct {
				Discussions struct {
					PageInfo pageInfo `json:"pageInfo"`
					Nodes    []*struct {
						Number    int32     `json:"number"`
						UpdatedAt time.Time `json:"updatedAt"`
						Reactions struct {
							TotalCount int `json:"totalCount"`
						} `json:"reactions"`
					} `json:"nodes"`
				} `json:"discussions"`
			} `json:"repository"`
		}
		if err := c.query(ctx, q, map[string]any{"owner": owner, "repo": repo, "category": id, "after": after}, &resp); err != nil {
			return nil, fmt.Errorf("listing the discussions in %s/%s %q: %w", owner, repo, category, err)
		}
		if resp.Repository == nil {
			return nil, ErrNotFound
		}
		for _, n := range resp.Repository.Discussions.Nodes {
			if n != nil && n.Number > 0 {
				out.Discussions = append(out.Discussions, DiscussionSummary{Number: n.Number, UpdatedAt: n.UpdatedAt, ThumbsUp: n.Reactions.TotalCount})
			}
		}
		if !resp.Repository.Discussions.PageInfo.HasNextPage {
			return out, nil
		}
		cursor := resp.Repository.Discussions.PageInfo.EndCursor
		after = &cursor
	}
}

// RepoRef names a repository.
type RepoRef struct {
	Org  string
	Repo string
}

// PublicRepositories returns which of repos are public, as "org/repo" in
// lower case. A repository that doesn't exist, or that the installation
// can't see, isn't.
func (c *Client) PublicRepositories(ctx context.Context, repos []RepoRef) (map[string]bool, error) {
	out := map[string]bool{}
	for start := 0; start < len(repos); start += 50 {
		batch := repos[start:min(start+50, len(repos))]
		var params, fields []string
		vars := map[string]any{}
		for i, r := range batch {
			params = append(params, fmt.Sprintf("$o%d: String!, $n%d: String!", i, i))
			fields = append(fields, fmt.Sprintf("r%d: repository(owner: $o%d, name: $n%d) { visibility }", i, i, i))
			vars[fmt.Sprintf("o%d", i)], vars[fmt.Sprintf("n%d", i)] = r.Org, r.Repo
		}
		q := "query(" + strings.Join(params, ", ") + ") {\n  " + strings.Join(fields, "\n  ") + "\n}"
		var resp map[string]*struct {
			Visibility string `json:"visibility"`
		}
		err := c.query(ctx, q, vars, &resp)
		errs, isErrs := errors.AsType[Errors](err)
		if err != nil && !(isErrs && errs.notFound()) {
			return nil, fmt.Errorf("reading repository visibility: %w", err)
		}
		for i, r := range batch {
			if v := resp[fmt.Sprintf("r%d", i)]; v != nil && strings.EqualFold(v.Visibility, "public") {
				out[strings.ToLower(r.Org+"/"+r.Repo)] = true
			}
		}
	}
	return out, nil
}
