package github

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestIssueTarget(t *testing.T) {
	f, app := newFake(t)
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		if vars["repo"] == "gone" {
			respond(w, map[string]any{"data": map[string]any{"repository": nil},
				"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []any{"repository"}, "message": "Could not resolve to a Repository"}}})
			return
		}
		respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{
			"id": "R_1", "issueTypes": map[string]any{"nodes": []any{
				map[string]any{"id": "IT_bug", "name": "Bug"}, map[string]any{"id": "IT_fb", "name": "Feedback"},
			}},
		}}})
	}
	c := app.Client(7)
	ctx := context.Background()
	got, err := c.IssueTarget(ctx, "datum-cloud", "enhancements", "feedback")
	if err != nil || got.RepositoryID != "R_1" || got.IssueTypeID != "IT_fb" {
		t.Errorf("IssueTarget() = %+v, %v", got, err)
	}
	if _, err := c.IssueTarget(ctx, "datum-cloud", "enhancements", "Task"); !errors.Is(err, ErrNotFound) {
		t.Errorf("IssueTarget(missing type) = %v, want ErrNotFound", err)
	}
	if _, err := c.IssueTarget(ctx, "datum-cloud", "gone", "Feedback"); !errors.Is(err, ErrNotFound) {
		t.Errorf("IssueTarget(gone) = %v, want ErrNotFound", err)
	}
}

// TestRecentIssues pages newest first and stops at the first issue older
// than since.
func TestRecentIssues(t *testing.T) {
	f, app := newFake(t)
	since := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	issue := func(n int, at time.Time, author any) map[string]any {
		return map[string]any{"id": "I_" + string(rune('0'+n)), "number": n, "url": "u", "body": "b", "createdAt": at.Format(time.RFC3339), "author": author}
	}
	bot, person := map[string]any{"__typename": "Bot"}, map[string]any{"__typename": "User"}
	var pages int
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		if !strings.Contains(q, "orderBy: {field: CREATED_AT, direction: DESC}") {
			t.Errorf("query doesn't list newest first: %s", q)
		}
		pages++
		if vars["after"] == nil {
			respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issues": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c1"},
				"nodes":    []any{issue(4, since.Add(3*time.Minute), bot), issue(3, since.Add(2*time.Minute), person)},
			}}}})
			return
		}
		respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issues": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c2"},
			"nodes":    []any{issue(2, since.Add(time.Minute), nil), issue(1, since.Add(-time.Minute), bot)},
		}}}})
	}
	got, err := app.Client(7).RecentIssues(context.Background(), "datum-cloud", "enhancements", since)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Number != 4 || !got[0].ByBot || got[1].ByBot || got[2].ByBot || pages != 2 {
		t.Errorf("RecentIssues() = %+v after %d pages; want 4 (a bot's), 3 and 2, in two pages", got, pages)
	}
}

func TestCreateIssue(t *testing.T) {
	f, app := newFake(t)
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		if !strings.Contains(q, "createIssue(") || vars["repo"] != "R_1" || vars["type"] != "IT_fb" || vars["title"] != "Region selection" || vars["body"] != "body" {
			t.Errorf("mutation %s with %v", q, vars)
		}
		respond(w, map[string]any{"data": map[string]any{"createIssue": map[string]any{"issue": map[string]any{
			"id": "I_9", "number": 931, "url": "https://github.com/datum-cloud/enhancements/issues/931", "createdAt": "2026-12-09T12:00:00Z",
		}}}})
	}
	got, err := app.Client(7).CreateIssue(context.Background(), &IssueTarget{RepositoryID: "R_1", IssueTypeID: "IT_fb"}, "Region selection", "body")
	if err != nil || got.ID != "I_9" || got.Number != 931 || got.Body != "body" || !got.ByBot {
		t.Errorf("CreateIssue() = %+v, %v", got, err)
	}
}

func TestProject(t *testing.T) {
	f, app := newFake(t)
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		field := map[string]any{"id": "F_votes", "dataType": "NUMBER"}
		switch vars["field"] {
		case "Status":
			field = map[string]any{"id": "F_status", "dataType": "SINGLE_SELECT"}
		case "Missing":
			field = nil
		}
		respond(w, map[string]any{"data": map[string]any{"organization": map[string]any{"projectV2": map[string]any{"id": "P_22", "field": field}}}})
	}
	c := app.Client(7)
	ctx := context.Background()
	if got, err := c.Project(ctx, "datum-cloud", 22, "Votes"); err != nil || got.ID != "P_22" || got.VotesFieldID != "F_votes" {
		t.Errorf("Project(Votes) = %+v, %v", got, err)
	}
	if got, err := c.Project(ctx, "datum-cloud", 22, ""); err != nil || got.ID != "P_22" || got.VotesFieldID != "" {
		t.Errorf("Project(no field) = %+v, %v", got, err)
	}
	for _, field := range []string{"Status", "Missing"} {
		if _, err := c.Project(ctx, "datum-cloud", 22, field); !errors.Is(err, ErrNotFound) {
			t.Errorf("Project(%s) = %v, want ErrNotFound: it isn't a number field", field, err)
		}
	}
}

func TestProjectVotes(t *testing.T) {
	f, app := newFake(t)
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		if vars["field"] != "Votes" {
			t.Errorf("field = %v", vars["field"])
		}
		item := func(id, owner string, number int, votes any) map[string]any {
			return map[string]any{"id": id, "project": map[string]any{"id": "P_" + id, "number": number, "owner": map[string]any{"login": owner}}, "votes": votes}
		}
		var nodes []any
		switch vars["number"] {
		case float64(1):
			nodes = []any{item("other", "milo-os", 22, nil), item("ours", "Datum-Cloud", 22, map[string]any{"number": 12.0})}
		case float64(2):
			nodes = []any{item("empty", "datum-cloud", 22, map[string]any{})}
		case float64(3):
			nodes = []any{item("other", "datum-cloud", 5, nil)}
		default:
			respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issue": nil}},
				"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []any{"repository", "issue"}, "message": "Could not resolve to an Issue"}}})
			return
		}
		respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issue": map[string]any{"projectItems": map[string]any{"nodes": nodes}}}}})
	}
	c := app.Client(7)
	ctx := context.Background()
	got, err := c.ProjectVotes(ctx, "datum-cloud", "enhancements", 1, "datum-cloud", 22, "Votes")
	if err != nil || got.ItemID != "ours" || got.ProjectID != "P_ours" || got.Votes == nil || *got.Votes != 12 {
		t.Errorf("ProjectVotes(1) = %+v, %v", got, err)
	}
	if got, err := c.ProjectVotes(ctx, "datum-cloud", "enhancements", 2, "datum-cloud", 22, "Votes"); err != nil || got.ItemID != "empty" || got.Votes != nil {
		t.Errorf("ProjectVotes(2) = %+v, %v; want an item with no votes", got, err)
	}
	if got, err := c.ProjectVotes(ctx, "datum-cloud", "enhancements", 3, "datum-cloud", 22, "Votes"); err != nil || got != nil {
		t.Errorf("ProjectVotes(3) = %+v, %v; want nil, as it isn't on the project", got, err)
	}
	if _, err := c.ProjectVotes(ctx, "datum-cloud", "enhancements", 4, "datum-cloud", 22, "Votes"); !errors.Is(err, ErrNotFound) {
		t.Errorf("ProjectVotes(4) = %v, want ErrNotFound", err)
	}
}

func TestProjectWrites(t *testing.T) {
	f, app := newFake(t)
	var got []map[string]any
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		got = append(got, vars)
		switch {
		case strings.Contains(q, "addProjectV2ItemById("):
			respond(w, map[string]any{"data": map[string]any{"addProjectV2ItemById": map[string]any{"item": map[string]any{"id": "PVTI_1"}}}})
		case strings.Contains(q, "updateProjectV2ItemFieldValue(") && strings.Contains(q, "value: {number: $votes}"):
			respond(w, map[string]any{"data": map[string]any{"updateProjectV2ItemFieldValue": map[string]any{"projectV2Item": map[string]any{"id": "PVTI_1"}}}})
		default:
			t.Errorf("unexpected query %s", q)
		}
	}
	c := app.Client(7)
	ctx := context.Background()
	if id, err := c.AddToProject(ctx, "P_22", "I_9"); err != nil || id != "PVTI_1" {
		t.Errorf("AddToProject() = %q, %v", id, err)
	}
	if err := c.SetVotes(ctx, "P_22", "PVTI_1", "F_votes", 7); err != nil {
		t.Errorf("SetVotes() = %v", err)
	}
	if len(got) != 2 || got[0]["project"] != "P_22" || got[0]["content"] != "I_9" ||
		got[1]["project"] != "P_22" || got[1]["item"] != "PVTI_1" || got[1]["field"] != "F_votes" || got[1]["votes"] != 7.0 {
		t.Errorf("variables = %v", got)
	}
}
