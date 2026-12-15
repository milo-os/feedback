package github

import (
	"context"
	"errors"
	"fmt"
)

// IssueRepository is a public repository that can be given issues.
type IssueRepository struct {
	Name string
	// IssueTypes are the names of the issue types turned on in it.
	IssueTypes []string
}

// IssueRepositories lists org's public repositories that aren't archived and
// have issues turned on, by name. It returns ErrNotFound when the org
// doesn't exist.
func (c *Client) IssueRepositories(ctx context.Context, org string) ([]IssueRepository, error) {
	const q = `query($org: String!, $after: String) {
  organization(login: $org) {
    repositories(first: 100, after: $after, privacy: PUBLIC, isArchived: false, orderBy: {field: NAME, direction: ASC}) {
      pageInfo { hasNextPage endCursor }
      nodes { name visibility isArchived hasIssuesEnabled issueTypes(first: 50) { nodes { name isEnabled } } }
    }
  }
}`
	var out []IssueRepository
	var after *string
	for {
		var resp struct {
			Organization *struct {
				Repositories struct {
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
					Nodes []*struct {
						Name             string `json:"name"`
						Visibility       string `json:"visibility"`
						IsArchived       bool   `json:"isArchived"`
						HasIssuesEnabled bool   `json:"hasIssuesEnabled"`
						IssueTypes       *struct {
							Nodes []*struct {
								Name      string `json:"name"`
								IsEnabled bool   `json:"isEnabled"`
							} `json:"nodes"`
						} `json:"issueTypes"`
					} `json:"nodes"`
				} `json:"repositories"`
			} `json:"organization"`
		}
		err := c.query(ctx, q, map[string]any{"org": org, "after": after}, &resp)
		if errs, ok := errors.AsType[Errors](err); ok && errs.notFound() {
			return nil, fmt.Errorf("organization %s: %w", org, ErrNotFound)
		}
		if err != nil {
			return nil, err
		}
		if resp.Organization == nil {
			return nil, fmt.Errorf("organization %s: %w", org, ErrNotFound)
		}
		page := resp.Organization.Repositories
		for _, n := range page.Nodes {
			if n == nil || n.Visibility != "PUBLIC" || n.IsArchived || !n.HasIssuesEnabled {
				continue
			}
			r := IssueRepository{Name: n.Name}
			if n.IssueTypes != nil {
				for _, t := range n.IssueTypes.Nodes {
					if t != nil && t.IsEnabled {
						r.IssueTypes = append(r.IssueTypes, t.Name)
					}
				}
			}
			out = append(out, r)
		}
		if !page.PageInfo.HasNextPage {
			return out, nil
		}
		after = &page.PageInfo.EndCursor
	}
}
