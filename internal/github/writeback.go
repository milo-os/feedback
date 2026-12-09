package github

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The two writes feedback-sync makes to GitHub: creating the issue for an
// approved submission, and setting the project's votes field.

// IssueTarget is where an approved submission's issue is created.
type IssueTarget struct {
	// RepositoryID is the repository's GraphQL node ID.
	RepositoryID string
	// IssueTypeID is the node ID of the issue type the issue gets.
	IssueTypeID string
}

// CreatedIssue is an issue as write-back reads it back.
type CreatedIssue struct {
	// ID is the GraphQL node ID.
	ID        string
	Number    int32
	URL       string
	Body      string
	CreatedAt time.Time
	// ByBot is set when a GitHub App, not a person, opened the issue.
	ByBot bool
}

// Project is a ProjectV2 and its votes field.
type Project struct {
	ID string
	// VotesFieldID is the node ID of the number field votes go to.
	VotesFieldID string
}

// ProjectVotes is an issue's item on a project and its votes value.
type ProjectVotes struct {
	ProjectID string
	ItemID    string
	// Votes is the field's value, or nil when it has none.
	Votes *float64
}

// IssueTarget looks up a repository and the issue type its approved issues
// get. It returns ErrNotFound when either is missing.
func (c *Client) IssueTarget(ctx context.Context, owner, repo, issueType string) (*IssueTarget, error) {
	const q = `query($owner: String!, $repo: String!) {
  repository(owner: $owner, name: $repo) { id issueTypes(first: 50) { nodes { id name } } }
}`
	var out struct {
		Repository *struct {
			ID         string `json:"id"`
			IssueTypes struct {
				Nodes []*struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"nodes"`
			} `json:"issueTypes"`
		} `json:"repository"`
	}
	if err := c.query(ctx, q, map[string]any{"owner": owner, "repo": repo}, &out); err != nil {
		if errs, ok := errors.AsType[Errors](err); ok && errs.notFound() {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if out.Repository == nil {
		return nil, ErrNotFound
	}
	for _, t := range out.Repository.IssueTypes.Nodes {
		if t != nil && strings.EqualFold(t.Name, issueType) {
			return &IssueTarget{RepositoryID: out.Repository.ID, IssueTypeID: t.ID}, nil
		}
	}
	return nil, fmt.Errorf("issue type %q in %s/%s: %w", issueType, owner, repo, ErrNotFound)
}

// maxRecentPages bounds RecentIssues: 10 pages of 50 issues.
const maxRecentPages = 10

// RecentIssues lists a repository's issues created since since, newest
// first. Unlike search, the listing is up to date as soon as an issue is
// created, so write-back can use it to find an issue it created before a
// retry. It stops after maxRecentPages pages.
func (c *Client) RecentIssues(ctx context.Context, owner, repo string, since time.Time) ([]CreatedIssue, error) {
	const q = `query($owner: String!, $repo: String!, $after: String) {
  repository(owner: $owner, name: $repo) {
    issues(first: 50, after: $after, orderBy: {field: CREATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes { id number url body createdAt author { __typename } }
    }
  }
}`
	var out []CreatedIssue
	var after *string
	for page := 0; page < maxRecentPages; page++ {
		var resp struct {
			Repository *struct {
				Issues struct {
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
					Nodes []*struct {
						ID        string    `json:"id"`
						Number    int32     `json:"number"`
						URL       string    `json:"url"`
						Body      string    `json:"body"`
						CreatedAt time.Time `json:"createdAt"`
						Author    *struct {
							Typename string `json:"__typename"`
						} `json:"author"`
					} `json:"nodes"`
				} `json:"issues"`
			} `json:"repository"`
		}
		if err := c.query(ctx, q, map[string]any{"owner": owner, "repo": repo, "after": after}, &resp); err != nil {
			return nil, err
		}
		if resp.Repository == nil {
			return nil, ErrNotFound
		}
		for _, n := range resp.Repository.Issues.Nodes {
			if n == nil {
				continue
			}
			if n.CreatedAt.Before(since) {
				return out, nil
			}
			out = append(out, CreatedIssue{
				ID: n.ID, Number: n.Number, URL: n.URL, Body: n.Body, CreatedAt: n.CreatedAt,
				ByBot: n.Author != nil && n.Author.Typename == "Bot",
			})
		}
		if !resp.Repository.Issues.PageInfo.HasNextPage {
			return out, nil
		}
		cursor := resp.Repository.Issues.PageInfo.EndCursor
		after = &cursor
	}
	return out, fmt.Errorf("more than %d issues created in %s/%s since %s", maxRecentPages*50, owner, repo, since.UTC().Format(time.RFC3339))
}

// CreateIssue creates an issue of the target's type.
func (c *Client) CreateIssue(ctx context.Context, t *IssueTarget, title, body string) (*CreatedIssue, error) {
	const q = `mutation($repo: ID!, $title: String!, $body: String!, $type: ID!) {
  createIssue(input: {repositoryId: $repo, title: $title, body: $body, issueTypeId: $type}) {
    issue { id number url createdAt }
  }
}`
	var out struct {
		CreateIssue *struct {
			Issue *struct {
				ID        string    `json:"id"`
				Number    int32     `json:"number"`
				URL       string    `json:"url"`
				CreatedAt time.Time `json:"createdAt"`
			} `json:"issue"`
		} `json:"createIssue"`
	}
	if err := c.query(ctx, q, map[string]any{"repo": t.RepositoryID, "title": title, "body": body, "type": t.IssueTypeID}, &out); err != nil {
		return nil, err
	}
	if out.CreateIssue == nil || out.CreateIssue.Issue == nil {
		return nil, errors.New("GitHub created no issue")
	}
	is := out.CreateIssue.Issue
	return &CreatedIssue{ID: is.ID, Number: is.Number, URL: is.URL, Body: body, CreatedAt: is.CreatedAt, ByBot: true}, nil
}

// Project looks up an org's project and, unless votesField is empty, its
// number field votesField. It returns ErrNotFound when either is missing.
func (c *Client) Project(ctx context.Context, owner string, number int32, votesField string) (*Project, error) {
	const q = `query($owner: String!, $number: Int!, $field: String!) {
  organization(login: $owner) { projectV2(number: $number) {
    id
    field(name: $field) { ... on ProjectV2Field { id dataType } }
  } }
}`
	var out struct {
		Organization *struct {
			ProjectV2 *struct {
				ID    string `json:"id"`
				Field *struct {
					ID       string `json:"id"`
					DataType string `json:"dataType"`
				} `json:"field"`
			} `json:"projectV2"`
		} `json:"organization"`
	}
	field := votesField
	if field == "" {
		// The query needs a name; any will do.
		field = "Title"
	}
	err := c.query(ctx, q, map[string]any{"owner": owner, "number": number, "field": field}, &out)
	if errs, ok := errors.AsType[Errors](err); ok && errs.notFound() {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if out.Organization == nil || out.Organization.ProjectV2 == nil {
		return nil, ErrNotFound
	}
	p := out.Organization.ProjectV2
	if votesField == "" {
		return &Project{ID: p.ID}, nil
	}
	if p.Field == nil || p.Field.ID == "" || p.Field.DataType != "NUMBER" {
		return nil, fmt.Errorf("number field %q on project %s/%d: %w", votesField, owner, number, ErrNotFound)
	}
	return &Project{ID: p.ID, VotesFieldID: p.Field.ID}, nil
}

// AddToProject adds an issue to a project, with no field values, and
// returns its item ID. Adding an issue that is already there returns its
// item.
func (c *Client) AddToProject(ctx context.Context, projectID, issueID string) (string, error) {
	const q = `mutation($project: ID!, $content: ID!) {
  addProjectV2ItemById(input: {projectId: $project, contentId: $content}) { item { id } }
}`
	var out struct {
		Add *struct {
			Item *struct {
				ID string `json:"id"`
			} `json:"item"`
		} `json:"addProjectV2ItemById"`
	}
	if err := c.query(ctx, q, map[string]any{"project": projectID, "content": issueID}, &out); err != nil {
		return "", err
	}
	if out.Add == nil || out.Add.Item == nil {
		return "", errors.New("GitHub added no project item")
	}
	return out.Add.Item.ID, nil
}

// ProjectVotes reads an issue's item on a project and the item's
// votesField value. It returns nil when the issue isn't on the project,
// and ErrNotFound when the issue is gone.
func (c *Client) ProjectVotes(ctx context.Context, owner, repo string, number int32, projectOwner string, projectNumber int32, votesField string) (*ProjectVotes, error) {
	const q = `query($owner: String!, $repo: String!, $number: Int!, $field: String!) {
  repository(owner: $owner, name: $repo) { issue(number: $number) {
    projectItems(first: 20, includeArchived: true) { nodes {
      id
      project { id number owner { ... on Organization { login } ... on User { login } } }
      votes: fieldValueByName(name: $field) { ... on ProjectV2ItemFieldNumberValue { number } }
    } }
  } }
}`
	var out struct {
		Repository *struct {
			Issue *struct {
				ProjectItems struct {
					Nodes []*struct {
						ID      string `json:"id"`
						Project struct {
							ID     string `json:"id"`
							Number int32  `json:"number"`
							Owner  struct {
								Login string `json:"login"`
							} `json:"owner"`
						} `json:"project"`
						Votes *struct {
							Number *float64 `json:"number"`
						} `json:"votes"`
					} `json:"nodes"`
				} `json:"projectItems"`
			} `json:"issue"`
		} `json:"repository"`
	}
	err := c.query(ctx, q, map[string]any{"owner": owner, "repo": repo, "number": number, "field": votesField}, &out)
	errs, isErrs := errors.AsType[Errors](err)
	if err != nil && !(isErrs && errs.ignorable()) {
		return nil, err
	}
	if out.Repository == nil || out.Repository.Issue == nil {
		if isErrs && !errs.notFound() {
			return nil, errs
		}
		return nil, ErrNotFound
	}
	for _, n := range out.Repository.Issue.ProjectItems.Nodes {
		if n == nil || n.Project.Number != projectNumber || !strings.EqualFold(n.Project.Owner.Login, projectOwner) {
			continue
		}
		pv := &ProjectVotes{ProjectID: n.Project.ID, ItemID: n.ID}
		if n.Votes != nil {
			pv.Votes = n.Votes.Number
		}
		return pv, nil
	}
	if isErrs {
		// The item may be among those GitHub refused.
		return nil, errs
	}
	return nil, nil
}

// SetVotes sets a project item's number field.
func (c *Client) SetVotes(ctx context.Context, projectID, itemID, fieldID string, votes float64) error {
	const q = `mutation($project: ID!, $item: ID!, $field: ID!, $votes: Float!) {
  updateProjectV2ItemFieldValue(input: {projectId: $project, itemId: $item, fieldId: $field, value: {number: $votes}}) {
    projectV2Item { id }
  }
}`
	var out struct {
		Update *struct {
			Item *struct {
				ID string `json:"id"`
			} `json:"projectV2Item"`
		} `json:"updateProjectV2ItemFieldValue"`
	}
	if err := c.query(ctx, q, map[string]any{"project": projectID, "item": itemID, "field": fieldID, "votes": votes}, &out); err != nil {
		return err
	}
	if out.Update == nil || out.Update.Item == nil {
		return errors.New("GitHub updated no project item")
	}
	return nil
}
