package github

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestFile(t *testing.T) {
	f, app := newFake(t)
	at := time.Date(2026, 12, 11, 13, 7, 56, 0, time.UTC)
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		if vars["expr"] != "HEAD:"+vars["path"].(string) {
			t.Errorf("expression %v for path %v", vars["expr"], vars["path"])
		}
		repo := map[string]any{"name": "docs", "visibility": "PUBLIC", "owner": map[string]any{"login": "datum-cloud"},
			"defaultBranchRef": map[string]any{"name": "main", "target": map[string]any{"history": map[string]any{"nodes": []any{map[string]any{"oid": "c1", "committedDate": at.Format(time.RFC3339)}}}}}}
		switch vars["path"] {
		case "changelog.mdx":
			repo["object"] = map[string]any{"oid": "b1", "text": "<Update>", "byteSize": 8, "isBinary": false, "isTruncated": false}
		case "logo.png":
			repo["object"] = map[string]any{"oid": "b2", "text": nil, "byteSize": 8, "isBinary": true, "isTruncated": false}
		case "huge.mdx":
			repo["object"] = map[string]any{"oid": "b3", "text": nil, "byteSize": MaxFileSize + 1, "isBinary": false, "isTruncated": true}
		case "images":
			repo["object"] = map[string]any{}
		case "missing.mdx":
			repo["object"] = nil
		}
		if vars["repo"] == "gone" {
			respond(w, map[string]any{"data": map[string]any{"repository": nil},
				"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []any{"repository"}, "message": "Could not resolve to a Repository"}}})
			return
		}
		respond(w, map[string]any{"data": map[string]any{"repository": repo}})
	}
	c := app.Client(7)
	ctx := context.Background()
	got, err := c.File(ctx, "datum-cloud", "docs", "changelog.mdx")
	if err != nil || got.Text != "<Update>" || got.OID != "b1" || got.Branch != "main" || got.Visibility != "public" ||
		got.Commit != "c1" || !got.CommittedAt.Equal(at) || got.Org != "datum-cloud" || got.Repo != "docs" {
		t.Errorf("File() = %+v, %v", got, err)
	}
	for _, path := range []string{"images", "missing.mdx"} {
		if _, err := c.File(ctx, "datum-cloud", "docs", path); !errors.Is(err, ErrNotFound) {
			t.Errorf("File(%s) = %v, want ErrNotFound", path, err)
		}
	}
	if _, err := c.File(ctx, "datum-cloud", "gone", "changelog.mdx"); !errors.Is(err, ErrNotFound) {
		t.Errorf("File(gone repository) = %v, want ErrNotFound", err)
	}
	for _, path := range []string{"logo.png", "huge.mdx"} {
		if _, err := c.File(ctx, "datum-cloud", "docs", path); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("File(%s) = %v, want an error that isn't ErrNotFound", path, err)
		}
	}
}

func TestClosingIssues(t *testing.T) {
	f, app := newFake(t)
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		if !strings.Contains(q, "p0: repository(owner: $o0, name: $r0) { pullRequest(number: $n0) { closingIssuesReferences(first: 25)") {
			t.Errorf("query %s", q)
		}
		issue := func(repo string, n int) map[string]any {
			return map[string]any{"number": n, "repository": map[string]any{"name": repo, "owner": map[string]any{"login": "datum-cloud"}}}
		}
		respond(w, map[string]any{
			"data": map[string]any{
				"p0": map[string]any{"pullRequest": map[string]any{"closingIssuesReferences": map[string]any{"totalCount": 2, "nodes": []any{issue("dns", 620), issue("enhancements", 9)}}}},
				"p1": map[string]any{"pullRequest": nil},
				"p2": map[string]any{"pullRequest": map[string]any{"closingIssuesReferences": map[string]any{"totalCount": 0, "nodes": []any{}}}},
			},
			"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []any{"p1", "pullRequest"}, "message": "Could not resolve to a PullRequest"}},
		})
	}
	got, err := app.Client(7).ClosingIssues(context.Background(), []PullRequestRef{
		{Org: "datum-cloud", Repo: "dns", Number: 621}, {Org: "datum-cloud", Repo: "dns", Number: 1}, {Org: "datum-cloud", Repo: "dns", Number: 2},
	})
	if err != nil || len(got) != 3 || len(got[0]) != 2 || got[0][0] != (IssueRef{Org: "datum-cloud", Repo: "dns", Number: 620}) ||
		got[0][1].Repo != "enhancements" || got[1] != nil || len(got[2]) != 0 {
		t.Errorf("ClosingIssues() = %v, %v", got, err)
	}
}
