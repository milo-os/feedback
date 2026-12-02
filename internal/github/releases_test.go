package github

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func issueNodes(from, to int) []any {
	var out []any
	for n := from; n <= to; n++ {
		out = append(out, map[string]any{"number": n})
	}
	return out
}

func milestoneJSON(n int, issues []any, more bool) map[string]any {
	return map[string]any{
		"number": n, "url": "https://github.com/datum-cloud/enhancements/milestone/" + strconv.Itoa(n),
		"title": `October 2026 - "Hedy"`, "description": "Ships **this**", "state": "OPEN",
		"dueOn": "2026-10-30T07:00:00Z", "updatedAt": "2026-10-01T10:00:00Z",
		"issues": map[string]any{"pageInfo": map[string]any{"hasNextPage": more, "endCursor": "c1"}, "nodes": issues},
	}
}

var enhancementsRepo = map[string]any{"name": "enhancements", "visibility": "PUBLIC", "owner": map[string]any{"login": "datum-cloud"}}

func withRepo(fields map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range enhancementsRepo {
		out[k] = v
	}
	for k, v := range fields {
		out[k] = v
	}
	return out
}

func TestMilestone(t *testing.T) {
	f, app := newFake(t)
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		switch {
		case strings.Contains(q, "issues(first: 100, after: $after)"):
			// The rest of milestone 14's issues.
			respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"milestone": map[string]any{
				"issues": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": issueNodes(101, 102)},
			}}}})
		case vars["number"] == float64(14):
			respond(w, map[string]any{"data": map[string]any{"repository": withRepo(map[string]any{"milestone": milestoneJSON(14, issueNodes(1, 100), true)})}})
		case vars["number"] == float64(15):
			m := milestoneJSON(15, nil, false)
			m["dueOn"], m["description"] = nil, nil
			respond(w, map[string]any{"data": map[string]any{"repository": withRepo(map[string]any{"milestone": m})}})
		case vars["number"] == float64(16):
			respond(w, map[string]any{"data": map[string]any{"repository": withRepo(map[string]any{"milestone": nil})}})
		case vars["repo"] == "gone":
			respond(w, map[string]any{
				"data":   map[string]any{"repository": nil},
				"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []any{"repository"}, "message": "Could not resolve to a Repository"}},
			})
		default:
			respond(w, map[string]any{"data": nil, "errors": []any{map[string]any{"type": "FORBIDDEN", "message": "nope"}}})
		}
	}
	ctx := context.Background()
	c := app.Client(7)
	m, err := c.Milestone(ctx, "datum-cloud", "enhancements", 14)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Issues) != 102 || m.Issues[101] != 102 {
		t.Errorf("issues = %d, want all 102 across pages", len(m.Issues))
	}
	if m.Org != "datum-cloud" || m.Repo != "enhancements" || m.Visibility != "public" || m.State != "open" ||
		!m.DueOn.Equal(time.Date(2026, 10, 30, 7, 0, 0, 0, time.UTC)) || m.Description != "Ships **this**" {
		t.Errorf("Milestone() = %+v", m)
	}
	m, err = c.Milestone(ctx, "datum-cloud", "enhancements", 15)
	if err != nil || !m.DueOn.IsZero() || m.Description != "" || m.Issues != nil {
		t.Errorf("Milestone(15) = %+v, %v; want no due date, description or issues", m, err)
	}
	if _, err := c.Milestone(ctx, "datum-cloud", "enhancements", 16); !errors.Is(err, ErrNotFound) {
		t.Errorf("Milestone(16) error = %v, want ErrNotFound", err)
	}
	if _, err := c.Milestone(ctx, "datum-cloud", "gone", 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("Milestone(gone) error = %v, want ErrNotFound", err)
	}
	if _, err := c.Milestone(ctx, "datum-cloud", "forbidden", 1); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Milestone(forbidden) error = %v, want a non-NotFound error", err)
	}
}

func TestMilestones(t *testing.T) {
	f, app := newFake(t)
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		switch {
		case strings.Contains(q, "issues(first: 100, after: $after)"):
			respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"milestone": map[string]any{
				"issues": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": issueNodes(101, 101)},
			}}}})
		case vars["after"] == nil:
			respond(w, map[string]any{"data": map[string]any{"repository": withRepo(map[string]any{"milestones": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "p2"},
				"nodes":    []any{milestoneJSON(1, issueNodes(1, 100), true), nil},
			}})}})
		default:
			respond(w, map[string]any{"data": map[string]any{"repository": withRepo(map[string]any{"milestones": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": false},
				"nodes":    []any{milestoneJSON(2, issueNodes(5, 6), false)},
			}})}})
		}
	}
	ms, err := app.Client(7).Milestones(context.Background(), "datum-cloud", "enhancements")
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0].Number != 1 || len(ms[0].Issues) != 101 || !slices.Equal(ms[1].Issues, []int32{5, 6}) {
		t.Errorf("Milestones() = %+v", ms)
	}
}

func discussionJSON(category string, published any) map[string]any {
	return map[string]any{
		"number": 303, "url": "https://github.com/datum-cloud/datum/discussions/303", "title": "Wildcards",
		"bodyHTML": "<p>x</p>", "createdAt": "2026-10-07T13:23:39Z", "updatedAt": "2026-10-07T18:28:46Z", "publishedAt": published,
		"category":   map[string]any{"slug": category, "name": strings.ToUpper(category[:1]) + category[1:]},
		"labels":     map[string]any{"totalCount": 1, "nodes": []any{map[string]any{"name": "Deliver"}}},
		"reactions":  map[string]any{"totalCount": 4},
		"repository": map[string]any{"name": "datum", "visibility": "PUBLIC", "owner": map[string]any{"login": "datum-cloud"}},
	}
}

func TestDiscussion(t *testing.T) {
	f, app := newFake(t)
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		switch vars["number"] {
		case float64(303):
			respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"discussion": discussionJSON("changelog", "2026-10-07T13:30:00Z")}}})
		case float64(304):
			respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"discussion": discussionJSON("general", nil)}}})
		default:
			respond(w, map[string]any{
				"data":   map[string]any{"repository": map[string]any{"discussion": nil}},
				"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []any{"repository", "discussion"}, "message": "Could not resolve to a Discussion"}},
			})
		}
	}
	ctx := context.Background()
	c := app.Client(7)
	d, err := c.Discussion(ctx, "datum-cloud", "datum", 303)
	if err != nil {
		t.Fatal(err)
	}
	want := Discussion{
		Org: "datum-cloud", Repo: "datum", Number: 303, URL: "https://github.com/datum-cloud/datum/discussions/303",
		Title: "Wildcards", BodyHTML: "<p>x</p>", Category: "changelog", CategoryName: "Changelog",
		Labels: []string{"Deliver"}, ThumbsUp: 4, Visibility: "public",
		CreatedAt:   time.Date(2026, 10, 7, 13, 23, 39, 0, time.UTC),
		UpdatedAt:   time.Date(2026, 10, 7, 18, 28, 46, 0, time.UTC),
		PublishedAt: time.Date(2026, 10, 7, 13, 30, 0, 0, time.UTC),
	}
	if d.Org != want.Org || d.Repo != want.Repo || d.Number != want.Number || d.URL != want.URL || d.Title != want.Title ||
		d.BodyHTML != want.BodyHTML || d.Category != want.Category || d.CategoryName != want.CategoryName ||
		!slices.Equal(d.Labels, want.Labels) || d.ThumbsUp != want.ThumbsUp || d.Visibility != want.Visibility ||
		!d.CreatedAt.Equal(want.CreatedAt) || !d.UpdatedAt.Equal(want.UpdatedAt) || !d.PublishedAt.Equal(want.PublishedAt) {
		t.Errorf("Discussion() = %+v, want %+v", d, want)
	}
	// An unpublished discussion's publishedAt is its creation.
	d, err = c.Discussion(ctx, "datum-cloud", "datum", 304)
	if err != nil || !d.PublishedAt.Equal(want.CreatedAt) {
		t.Errorf("Discussion(304) = %+v, %v; want published when created", d, err)
	}
	if _, err := c.Discussion(ctx, "datum-cloud", "datum", 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("Discussion(1) error = %v, want ErrNotFound", err)
	}
}

func TestDiscussionCategory(t *testing.T) {
	f, app := newFake(t)
	var listed []any
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		switch {
		case strings.Contains(q, "discussionCategories"):
			respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"visibility": "PUBLIC", "discussionCategories": map[string]any{"nodes": []any{
				map[string]any{"id": "DIC_general", "slug": "general", "name": "General"},
				map[string]any{"id": "DIC_changelog", "slug": "changelog", "name": "Changelog"},
			}}}}})
		default:
			listed = append(listed, vars["category"])
			more := vars["after"] == nil
			n := 1
			if !more {
				n = 2
			}
			respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"discussions": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": more, "endCursor": "p2"},
				"nodes":    []any{map[string]any{"number": n, "updatedAt": "2026-10-07T18:28:46Z", "reactions": map[string]any{"totalCount": n * 2}}},
			}}}})
		}
	}
	ctx := context.Background()
	c := app.Client(7)
	cat, err := c.DiscussionCategory(ctx, "datum-cloud", "datum", "CHANGELOG")
	if err != nil {
		t.Fatal(err)
	}
	if !cat.Found || cat.Visibility != "public" || len(cat.Discussions) != 2 || cat.Discussions[1] != (DiscussionSummary{Number: 2, UpdatedAt: time.Date(2026, 10, 7, 18, 28, 46, 0, time.UTC), ThumbsUp: 4}) {
		t.Errorf("DiscussionCategory() = %+v", cat)
	}
	if !slices.Equal(listed, []any{"DIC_changelog", "DIC_changelog"}) {
		t.Errorf("listed categories %v", listed)
	}
	listed = nil
	cat, err = c.DiscussionCategory(ctx, "datum-cloud", "datum", "announcements")
	if err != nil || cat.Found || len(cat.Discussions) != 0 || len(listed) != 0 {
		t.Errorf("DiscussionCategory(announcements) = %+v, %v; want not found, without listing", cat, err)
	}
}

func TestPublicRepositories(t *testing.T) {
	f, app := newFake(t)
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		data := map[string]any{}
		var errs []any
		for i := 0; ; i++ {
			name, ok := vars["n"+strconv.Itoa(i)].(string)
			if !ok {
				break
			}
			alias := "r" + strconv.Itoa(i)
			switch strings.ToLower(name) {
			case "enhancements":
				data[alias] = map[string]any{"visibility": "PUBLIC"}
			case "infra":
				data[alias] = map[string]any{"visibility": "PRIVATE"}
			default:
				data[alias] = nil
				errs = append(errs, map[string]any{"type": "NOT_FOUND", "path": []any{alias}, "message": "Could not resolve to a Repository"})
			}
		}
		respond(w, map[string]any{"data": data, "errors": errs})
	}
	got, err := app.Client(7).PublicRepositories(context.Background(), []RepoRef{
		{Org: "Datum-Cloud", Repo: "Enhancements"}, {Org: "datum-cloud", Repo: "infra"}, {Org: "datum-cloud", Repo: "gone"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got["datum-cloud/enhancements"] {
		t.Errorf("PublicRepositories() = %v, want only enhancements", got)
	}
}
