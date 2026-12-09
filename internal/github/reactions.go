package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// IssueSummary is the little the 👍 sweep reads about an issue to decide
// whether its post needs more.
type IssueSummary struct {
	// ID is the GraphQL node ID.
	ID string
	// Ref is where GitHub answered from: another place than asked for when
	// the issue was transferred.
	Ref       IssueRef
	State     string
	UpdatedAt time.Time
	// Visibility is the repository's: "public", "private" or "internal".
	Visibility string
	// Labels are the issue's first summaryLabels labels, and LabelCount
	// how many it has.
	Labels     []string
	LabelCount int
	// ThumbsUp is how many 👍 reactions the issue has.
	ThumbsUp int
	// SubIssues and PullRequests are as for Issue.
	SubIssues    int
	PullRequests int
}

// summaryLabels is how many labels IssueSummaries reads per issue. More
// would make each query cost more: GitHub charges for every label it could
// return.
const summaryLabels = 25

// summaryBatch is how many issues IssueSummaries reads per query.
const summaryBatch = 100

// IssueSummaries reads a summary of each issue, summaryBatch per query. The
// result is in the order of refs. An issue GitHub didn't return (it, or its
// repository, is gone or can't be seen, or GitHub refused it) is nil: the
// caller reads it on its own to find out which.
func (c *Client) IssueSummaries(ctx context.Context, refs []IssueRef) ([]*IssueSummary, error) {
	out := make([]*IssueSummary, len(refs))
	for start := 0; start < len(refs); start += summaryBatch {
		batch := refs[start:min(start+summaryBatch, len(refs))]
		got, err := c.issueSummaries(ctx, batch)
		if err != nil {
			return nil, err
		}
		copy(out[start:], got)
	}
	return out, nil
}

func (c *Client) issueSummaries(ctx context.Context, refs []IssueRef) ([]*IssueSummary, error) {
	var params, fields strings.Builder
	vars := make(map[string]any, 3*len(refs))
	for i, r := range refs {
		n := strconv.Itoa(i)
		fmt.Fprintf(&params, "$o%s: String!, $r%s: String!, $n%s: Int!, ", n, n, n)
		fmt.Fprintf(&fields, "  i%s: repository(owner: $o%s, name: $r%s) { issue(number: $n%s) { ...summary } }\n", n, n, n, n)
		vars["o"+n], vars["r"+n], vars["n"+n] = r.Org, r.Repo, r.Number
	}
	q := "query(" + strings.TrimSuffix(params.String(), ", ") + ") {\n" + fields.String() + `}
fragment summary on Issue {
  id number state updatedAt
  repository { name visibility owner { login } }
  labels(first: ` + strconv.Itoa(summaryLabels) + `) { totalCount nodes { name } }
  reactions(content: THUMBS_UP) { totalCount }
  subIssuesSummary { total }
  closedByPullRequestsReferences(first: 1, includeClosedPrs: true) { totalCount }
}`
	var resp map[string]*struct {
		Issue *struct {
			ID         string    `json:"id"`
			Number     int32     `json:"number"`
			State      string    `json:"state"`
			UpdatedAt  time.Time `json:"updatedAt"`
			Repository struct {
				Name       string `json:"name"`
				Visibility string `json:"visibility"`
				Owner      struct {
					Login string `json:"login"`
				} `json:"owner"`
			} `json:"repository"`
			Labels struct {
				TotalCount int `json:"totalCount"`
				Nodes      []struct {
					Name string `json:"name"`
				} `json:"nodes"`
			} `json:"labels"`
			Reactions struct {
				TotalCount int `json:"totalCount"`
			} `json:"reactions"`
			SubIssuesSummary struct {
				Total int `json:"total"`
			} `json:"subIssuesSummary"`
			ClosedBy struct {
				TotalCount int `json:"totalCount"`
			} `json:"closedByPullRequestsReferences"`
		} `json:"issue"`
	}
	err := c.query(ctx, q, vars, &resp)
	if errs, ok := errors.AsType[Errors](err); ok && errs.aboutAliases("i") {
		// Each error is about one issue, which comes back null; the rest
		// are good.
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading issue summaries: %w", err)
	}
	out := make([]*IssueSummary, len(refs))
	for i := range refs {
		r := resp["i"+strconv.Itoa(i)]
		if r == nil || r.Issue == nil || r.Issue.ID == "" {
			continue
		}
		is := r.Issue
		sum := &IssueSummary{
			ID:           is.ID,
			Ref:          IssueRef{Org: is.Repository.Owner.Login, Repo: is.Repository.Name, Number: is.Number},
			State:        strings.ToLower(is.State),
			UpdatedAt:    is.UpdatedAt,
			Visibility:   strings.ToLower(is.Repository.Visibility),
			LabelCount:   is.Labels.TotalCount,
			ThumbsUp:     is.Reactions.TotalCount,
			SubIssues:    is.SubIssuesSummary.Total,
			PullRequests: is.ClosedBy.TotalCount,
		}
		for _, l := range is.Labels.Nodes {
			sum.Labels = append(sum.Labels, l.Name)
		}
		out[i] = sum
	}
	return out, nil
}

// RepositoryRef names a repository.
type RepositoryRef struct {
	Org  string
	Repo string
}

// Repository is what Repositories reads about a repository.
type Repository struct {
	// Ref is where GitHub answered from: another name than asked for when
	// the repository was renamed or transferred and GitHub followed it.
	Ref RepositoryRef
	// Visibility is "public", "private" or "internal".
	Visibility string
}

// Repositories reads the name and visibility of repositories, 100 per
// query, in the order of refs. A repository GitHub didn't return (it's
// gone, can't be seen, or GitHub refused it) is nil.
func (c *Client) Repositories(ctx context.Context, refs []RepositoryRef) ([]*Repository, error) {
	out := make([]*Repository, len(refs))
	for start := 0; start < len(refs); start += summaryBatch {
		batch := refs[start:min(start+summaryBatch, len(refs))]
		var params, fields strings.Builder
		vars := make(map[string]any, 2*len(batch))
		for i, r := range batch {
			n := strconv.Itoa(i)
			fmt.Fprintf(&params, "$o%s: String!, $r%s: String!, ", n, n)
			fmt.Fprintf(&fields, "  r%s: repository(owner: $o%s, name: $r%s) { name visibility owner { login } }\n", n, n, n)
			vars["o"+n], vars["r"+n] = r.Org, r.Repo
		}
		q := "query(" + strings.TrimSuffix(params.String(), ", ") + ") {\n" + fields.String() + "}"
		var resp map[string]*struct {
			Name       string `json:"name"`
			Visibility string `json:"visibility"`
			Owner      struct {
				Login string `json:"login"`
			} `json:"owner"`
		}
		err := c.query(ctx, q, vars, &resp)
		if errs, ok := errors.AsType[Errors](err); ok && errs.aboutAliases("r") {
			err = nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading repositories: %w", err)
		}
		for i := range batch {
			r := resp["r"+strconv.Itoa(i)]
			if r == nil || r.Name == "" {
				continue
			}
			out[start+i] = &Repository{
				Ref:        RepositoryRef{Org: r.Owner.Login, Repo: r.Name},
				Visibility: strings.ToLower(r.Visibility),
			}
		}
	}
	return out, nil
}

// aboutAliases reports whether every error points into a field aliased
// prefix followed by a number, so it affects only that alias's result.
func (e Errors) aboutAliases(prefix string) bool {
	for _, x := range e {
		if len(x.Path) == 0 {
			return false
		}
		s, ok := x.Path[0].(string)
		if !ok {
			return false
		}
		n, ok := strings.CutPrefix(s, prefix)
		if _, err := strconv.Atoi(n); !ok || err != nil {
			return false
		}
	}
	return len(e) > 0
}

// Reaction is one reaction on an issue.
type Reaction struct {
	// Login is the reactor's username. GitHub returns no user for a deleted
	// account; those reactions are left out.
	Login string
	At    time.Time
}

// Reactions are an issue's 👍 reactions.
type Reactions struct {
	// Ref is where GitHub answered from, as for IssueSummary.
	Ref IssueRef
	// Total is how many there are, including any left out of Users.
	Total int
	// Users are the reactions, oldest first: the newest MaxReactions, as
	// trending weighs the newest most.
	Users []Reaction
}

// MaxReactions bounds the reactions ThumbsUp reads, so one very popular
// issue can't make its post too large to store. Total still counts them all.
const MaxReactions = 1000

// ThumbsUp reads who reacted 👍 to an issue, and when. It returns
// ErrNotFound as Issue does.
func (c *Client) ThumbsUp(ctx context.Context, owner, repo string, number int32) (*Reactions, error) {
	const q = `query($owner: String!, $repo: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $repo) { issue(number: $number) {
    number repository { name owner { login } }
    reactions(content: THUMBS_UP, first: 100, after: $after, orderBy: {field: CREATED_AT, direction: DESC}) {
      totalCount
      pageInfo { hasNextPage endCursor }
      nodes { createdAt user { login } }
    }
  } }
}`
	var out *Reactions
	var after *string
	for {
		var resp struct {
			Repository *struct {
				Issue *struct {
					Number     int32 `json:"number"`
					Repository struct {
						Name  string `json:"name"`
						Owner struct {
							Login string `json:"login"`
						} `json:"owner"`
					} `json:"repository"`
					Reactions struct {
						TotalCount int `json:"totalCount"`
						PageInfo   struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []struct {
							CreatedAt time.Time `json:"createdAt"`
							User      *struct {
								Login string `json:"login"`
							} `json:"user"`
						} `json:"nodes"`
					} `json:"reactions"`
				} `json:"issue"`
			} `json:"repository"`
		}
		err := c.query(ctx, q, map[string]any{"owner": owner, "repo": repo, "number": number, "after": after}, &resp)
		errs, isErrs := errors.AsType[Errors](err)
		if err != nil && !(isErrs && errs.notFound()) {
			return nil, fmt.Errorf("reading the reactions to %s/%s#%d: %w", owner, repo, number, err)
		}
		if resp.Repository == nil || resp.Repository.Issue == nil {
			return nil, ErrNotFound
		}
		is := resp.Repository.Issue
		if out == nil {
			out = &Reactions{Ref: IssueRef{Org: is.Repository.Owner.Login, Repo: is.Repository.Name, Number: is.Number}}
		}
		out.Total = is.Reactions.TotalCount
		for _, n := range is.Reactions.Nodes {
			if n.User != nil && n.User.Login != "" && len(out.Users) < MaxReactions {
				out.Users = append(out.Users, Reaction{Login: n.User.Login, At: n.CreatedAt})
			}
		}
		if !is.Reactions.PageInfo.HasNextPage || len(out.Users) >= MaxReactions {
			// Read newest first, kept oldest first, so a post's stored
			// reactions don't change order.
			slices.Reverse(out.Users)
			return out, nil
		}
		cursor := is.Reactions.PageInfo.EndCursor
		after = &cursor
	}
}
