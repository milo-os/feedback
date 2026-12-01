package github

import (
	"context"
	"errors"
	"fmt"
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
	// ThumbsUp is how many 👍 reactions the issue has.
	ThumbsUp int
}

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
  repository { name owner { login } }
  reactions(content: THUMBS_UP) { totalCount }
}`
	var resp map[string]*struct {
		Issue *struct {
			ID         string    `json:"id"`
			Number     int32     `json:"number"`
			State      string    `json:"state"`
			UpdatedAt  time.Time `json:"updatedAt"`
			Repository struct {
				Name  string `json:"name"`
				Owner struct {
					Login string `json:"login"`
				} `json:"owner"`
			} `json:"repository"`
			Reactions struct {
				TotalCount int `json:"totalCount"`
			} `json:"reactions"`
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
		out[i] = &IssueSummary{
			ID:        is.ID,
			Ref:       IssueRef{Org: is.Repository.Owner.Login, Repo: is.Repository.Name, Number: is.Number},
			State:     strings.ToLower(is.State),
			UpdatedAt: is.UpdatedAt,
			ThumbsUp:  is.Reactions.TotalCount,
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
	// Users are the reactions, oldest first, at most MaxReactions.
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
    reactions(content: THUMBS_UP, first: 100, after: $after, orderBy: {field: CREATED_AT, direction: ASC}) {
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
			return out, nil
		}
		cursor := is.Reactions.PageInfo.EndCursor
		after = &cursor
	}
}
