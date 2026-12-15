package github

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// File is a text file read from a repository's default branch.
type File struct {
	Org  string
	Repo string
	Path string
	// Visibility is the repository's: "public", "private" or "internal".
	Visibility string
	// Branch is the default branch the file was read from.
	Branch string
	// Text is the file's content.
	Text string
	// OID is the blob's object ID: it changes exactly when Text does.
	OID string
	// CommittedAt is when the last commit to the file was made, and Commit
	// its object ID. CommittedAt is zero when GitHub didn't say.
	CommittedAt time.Time
	Commit      string
}

// MaxFileSize bounds the files File reads. GitHub returns no text for a
// blob it has truncated, and a larger changelog is a sign of a mistake.
const MaxFileSize = 4 << 20

// File reads a text file from a repository's default branch. It returns
// ErrNotFound when the repository or file doesn't exist, the path is a
// directory, or the installation can't see the repository, and an error
// when the file is binary or larger than MaxFileSize.
func (c *Client) File(ctx context.Context, owner, repo, path string) (*File, error) {
	const q = `query($owner: String!, $repo: String!, $expr: String!, $path: String!) {
  repository(owner: $owner, name: $repo) {
    name visibility owner { login }
    defaultBranchRef {
      name
      target { ... on Commit { history(first: 1, path: $path) { nodes { oid committedDate } } } }
    }
    object(expression: $expr) { ... on Blob { oid text byteSize isBinary isTruncated } }
  }
}`
	var out struct {
		Repository *struct {
			Name       string `json:"name"`
			Visibility string `json:"visibility"`
			Owner      struct {
				Login string `json:"login"`
			} `json:"owner"`
			DefaultBranchRef *struct {
				Name   string `json:"name"`
				Target *struct {
					History *struct {
						Nodes []struct {
							OID           string    `json:"oid"`
							CommittedDate time.Time `json:"committedDate"`
						} `json:"nodes"`
					} `json:"history"`
				} `json:"target"`
			} `json:"defaultBranchRef"`
			Object *struct {
				OID         string  `json:"oid"`
				Text        *string `json:"text"`
				ByteSize    int     `json:"byteSize"`
				IsBinary    bool    `json:"isBinary"`
				IsTruncated bool    `json:"isTruncated"`
			} `json:"object"`
		} `json:"repository"`
	}
	vars := map[string]any{"owner": owner, "repo": repo, "expr": "HEAD:" + path, "path": path}
	err := c.query(ctx, q, vars, &out)
	errs, isErrs := errors.AsType[Errors](err)
	if err != nil && !(isErrs && errs.notFound()) {
		return nil, err
	}
	r := out.Repository
	// A path to a directory resolves to a Tree, which has none of the
	// Blob's fields.
	if r == nil || r.DefaultBranchRef == nil || r.Object == nil || r.Object.OID == "" {
		return nil, fmt.Errorf("reading %s in %s/%s: %w", path, owner, repo, ErrNotFound)
	}
	o := r.Object
	switch {
	case o.IsBinary:
		return nil, fmt.Errorf("%s in %s/%s is binary", path, owner, repo)
	case o.ByteSize > MaxFileSize || o.IsTruncated || o.Text == nil:
		return nil, fmt.Errorf("%s in %s/%s is %d bytes, more than the %d read", path, owner, repo, o.ByteSize, MaxFileSize)
	}
	f := &File{
		Org: r.Owner.Login, Repo: r.Name, Path: path,
		Visibility: strings.ToLower(r.Visibility), Branch: r.DefaultBranchRef.Name,
		Text: *o.Text, OID: o.OID,
	}
	if t := r.DefaultBranchRef.Target; t != nil && t.History != nil && len(t.History.Nodes) > 0 {
		f.Commit, f.CommittedAt = t.History.Nodes[0].OID, t.History.Nodes[0].CommittedDate
	}
	return f, nil
}

// PullRequestRef names a pull request.
type PullRequestRef struct {
	Org    string
	Repo   string
	Number int32
}

// maxClosingIssues is how many issues ClosingIssues reads per pull request.
// GitHub counts each against the query's cost, and a pull request that
// closes more is rare.
const maxClosingIssues = 25

// ClosingIssues reads the issues each pull request closes when it merges,
// summaryBatch pull requests per query, in the order of refs. A pull
// request GitHub didn't return (it, or its repository, is gone or can't be
// seen) closes nothing. Issues in repositories that aren't public are
// included: the caller decides what to keep.
func (c *Client) ClosingIssues(ctx context.Context, refs []PullRequestRef) ([][]IssueRef, error) {
	out := make([][]IssueRef, len(refs))
	for start := 0; start < len(refs); start += summaryBatch {
		batch := refs[start:min(start+summaryBatch, len(refs))]
		var params, fields strings.Builder
		vars := make(map[string]any, 3*len(batch))
		for i, r := range batch {
			n := strconv.Itoa(i)
			fmt.Fprintf(&params, "$o%s: String!, $r%s: String!, $n%s: Int!, ", n, n, n)
			fmt.Fprintf(&fields, "  p%s: repository(owner: $o%s, name: $r%s) { pullRequest(number: $n%s) { closingIssuesReferences(first: %d) { totalCount nodes { number repository { name owner { login } } } } } }\n",
				n, n, n, n, maxClosingIssues)
			vars["o"+n], vars["r"+n], vars["n"+n] = r.Org, r.Repo, r.Number
		}
		q := "query(" + strings.TrimSuffix(params.String(), ", ") + ") {\n" + fields.String() + "}"
		var resp map[string]*struct {
			PullRequest *struct {
				Closing struct {
					TotalCount int `json:"totalCount"`
					Nodes      []struct {
						Number     int32           `json:"number"`
						Repository repositoryOwner `json:"repository"`
					} `json:"nodes"`
				} `json:"closingIssuesReferences"`
			} `json:"pullRequest"`
		}
		err := c.query(ctx, q, vars, &resp)
		if errs, ok := errors.AsType[Errors](err); ok && errs.aboutAliases("p") {
			err = nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading the issues pull requests close: %w", err)
		}
		for i, r := range batch {
			p := resp["p"+strconv.Itoa(i)]
			if p == nil || p.PullRequest == nil {
				continue
			}
			logTruncated(ctx, fmt.Sprintf("%s/%s#%d", r.Org, r.Repo, r.Number), "closing issues", len(p.PullRequest.Closing.Nodes), p.PullRequest.Closing.TotalCount)
			for _, is := range p.PullRequest.Closing.Nodes {
				out[start+i] = append(out[start+i], IssueRef{Org: is.Repository.Owner.Login, Repo: is.Repository.Name, Number: is.Number})
			}
		}
	}
	return out, nil
}
