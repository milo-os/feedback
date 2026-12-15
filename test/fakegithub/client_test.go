package fakegithub_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.miloapis.com/feedback/internal/github"
	"go.miloapis.com/feedback/internal/githubsync"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
	"go.miloapis.com/feedback/test/fakegithub"
)

// These tests run the real GitHub client in internal/github against the
// fake, so the fake answers every query feedback-sync makes as it expects.

const appID = 42

var (
	keyOnce sync.Once
	keyPEM  []byte
)

func privateKey(t *testing.T) []byte {
	t.Helper()
	keyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	})
	return keyPEM
}

type env struct {
	fake *fakegithub.Server
	url  string
	app  *github.App
	// dc is the datum-cloud installation's client, milo milo-os's.
	dc, milo *github.Client
}

var (
	created = time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	updated = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
)

func newEnv(t *testing.T, o fakegithub.Options) *env {
	t.Helper()
	o.AppID = appID
	fake := fakegithub.New(o)
	hs := httptest.NewServer(fake)
	t.Cleanup(func() { hs.Close(); fake.Close() })
	app, err := github.NewApp(appID, privateKey(t), github.WithBaseURL(hs.URL))
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.Apply(seed()); err != nil {
		t.Fatal(err)
	}
	return &env{fake: fake, url: hs.URL, app: app, dc: app.Client(7), milo: app.Client(8)}
}

func ref(org, repo string, n int32) fakegithub.IssueRef {
	return fakegithub.IssueRef{Org: org, Repo: repo, Number: n}
}

func ptr[T any](v T) *T { return &v }

// seed is a small GitHub: datum-cloud (installation 7) and milo-os
// (installation 8), each with public and private repositories, a project
// each, and work that crosses between them.
func seed() fakegithub.Seed {
	at := func(d int) *time.Time { t := created.Add(time.Duration(d) * time.Hour); return &t }
	return fakegithub.Seed{
		Orgs: []fakegithub.OrgInput{
			{Login: "datum-cloud", InstallationID: ptr(int64(7)), IssueTypes: []string{"Bug", "Feature", "Enhancement"}},
			{Login: "milo-os", InstallationID: ptr(int64(8)), IssueTypes: []string{"Task"}},
		},
		Repos: []fakegithub.RepoInput{
			{Org: "datum-cloud", Name: "enhancements", Labels: []fakegithub.LabelInput{{Name: "Build"}, {Name: "feedback:hide"}}},
			{Org: "datum-cloud", Name: "compute"},
			{Org: "datum-cloud", Name: "secret", Visibility: "PRIVATE"},
			{Org: "datum-cloud", Name: "inner", Visibility: "INTERNAL"},
			{Org: "datum-cloud", Name: "changelog", DiscussionCategories: []fakegithub.CategoryInput{{Name: "Changelog"}, {Name: "General"}}},
			{Org: "milo-os", Name: "milo"},
			{Org: "milo-os", Name: "hidden", Visibility: "PRIVATE"},
		},
		Milestones: []fakegithub.MilestoneInput{
			{Org: "datum-cloud", Repo: "enhancements", Number: 1, Title: ptr("v1.0"), Description: ptr("The first one"), DueOn: ptr(time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC))},
			{Org: "datum-cloud", Repo: "enhancements", Number: 2, Title: ptr("v2.0"), State: ptr("CLOSED")},
		},
		PullRequests: []fakegithub.PullRequestInput{
			{Org: "datum-cloud", Repo: "compute", Number: 50, Title: "Make it fast", State: "MERGED"},
			{Org: "datum-cloud", Repo: "compute", Number: 51, Title: "Abandoned", State: "CLOSED"},
			{Org: "datum-cloud", Repo: "compute", Number: 52, Title: "Still going"},
			{Org: "milo-os", Repo: "hidden", Number: 3, Title: "Secret fix"},
		},
		Issues: []fakegithub.IssueInput{
			{
				Org: "datum-cloud", Repo: "enhancements", Number: 1, Title: ptr("Faster builds"), Body: ptr("Builds are slow.\n\nMake them <fast>."),
				Labels: &[]string{"Build"}, Type: ptr("Feature"), Milestone: ptr(int32(1)), CreatedAt: at(0), UpdatedAt: &updated,
				Reactions:           &[]fakegithub.ReactionInput{{Login: "alice", At: at(2)}, {Login: "bob", At: at(1)}, {Login: "", At: at(3)}, {Login: "carol", Content: "HEART", At: at(1)}},
				SubIssues:           &[]fakegithub.IssueRef{ref("datum-cloud", "compute", 1), ref("milo-os", "hidden", 1)},
				ClosingPullRequests: &[]fakegithub.IssueRef{ref("datum-cloud", "compute", 50), ref("datum-cloud", "compute", 51), ref("milo-os", "hidden", 3)},
			},
			{Org: "datum-cloud", Repo: "enhancements", Number: 2, Title: ptr("Hide me"), Labels: &[]string{"Build", "feedback:hide"}, Type: ptr("Bug"), State: ptr("CLOSED"), StateReason: ptr("NOT_PLANNED"), CreatedAt: at(1)},
			{Org: "datum-cloud", Repo: "enhancements", Number: 3, Title: ptr("Untyped"), CreatedAt: at(2)},
			{Org: "datum-cloud", Repo: "compute", Number: 1, Title: ptr("Sub task"), Type: ptr("Feature"), CreatedAt: at(3),
				ClosingPullRequests: &[]fakegithub.IssueRef{ref("datum-cloud", "compute", 52)}},
			{Org: "datum-cloud", Repo: "secret", Number: 1, Title: ptr("Private"), Type: ptr("Feature"), CreatedAt: at(4)},
			{Org: "milo-os", Repo: "milo", Number: 1, Title: ptr("Milo thing"), Labels: &[]string{"Build"}, CreatedAt: at(5)},
			{Org: "milo-os", Repo: "hidden", Number: 1, Title: ptr("Hidden sub task"), CreatedAt: at(6)},
		},
		Projects: []fakegithub.ProjectInput{
			{Org: "datum-cloud", Number: 22, Title: "Roadmap", Fields: []fakegithub.FieldInput{
				{Name: "Status", DataType: "SINGLE_SELECT", Options: []string{"Todo", "In progress", "Done"}},
				{Name: "Votes", DataType: "NUMBER"},
			}},
			{Org: "milo-os", Number: 5, Title: "Milo", Fields: []fakegithub.FieldInput{
				{Name: "Status", DataType: "SINGLE_SELECT", Options: []string{"Todo", "Done"}},
			}},
		},
		ProjectItems: []fakegithub.ProjectItemInput{
			{Org: "datum-cloud", Project: 22, Issue: ref("datum-cloud", "enhancements", 1), Values: map[string]any{"Status": "Done", "Votes": 3}},
			{Org: "milo-os", Project: 5, Issue: ref("datum-cloud", "enhancements", 1), Values: map[string]any{"Status": "Todo"}},
			{Org: "datum-cloud", Project: 22, Issue: ref("datum-cloud", "compute", 1), Values: map[string]any{"Status": "In progress"}},
		},
		Discussions: []fakegithub.DiscussionInput{
			{Org: "datum-cloud", Repo: "changelog", Number: 10, Title: ptr("Release 1"), Body: ptr("Shipped."), Category: ptr("changelog"),
				Labels: &[]string{"compute"}, ThumbsUp: ptr(4), CreatedAt: at(0), PublishedAt: at(1), UpdatedAt: &updated},
			{Org: "datum-cloud", Repo: "changelog", Number: 11, Title: ptr("Chat"), Category: ptr("General"), CreatedAt: at(2)},
		},
	}
}

func TestInstallationID(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	if id, err := e.app.InstallationID(ctx, "Datum-Cloud"); err != nil || id != 7 {
		t.Fatalf("InstallationID(Datum-Cloud) = %d, %v", id, err)
	}
	if _, err := e.app.InstallationID(ctx, "nobody"); err == nil {
		t.Error("InstallationID(nobody): want an error")
	}
	if _, err := e.app.Token(ctx, 99); err == nil {
		t.Error("Token(99): want an error for an unknown installation")
	}
	// A wrong app ID is refused.
	other, _ := github.NewApp(43, privateKey(t), github.WithBaseURL(e.url))
	if _, err := other.InstallationID(ctx, "datum-cloud"); err == nil {
		t.Error("InstallationID as app 43: want an error")
	}
}

func TestIssue(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	if e.dc.RateLimit() != nil {
		t.Error("RateLimit() before a request should be nil")
	}
	is, err := e.dc.Issue(ctx, "datum-cloud", "enhancements", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	want := github.Issue{
		ID: is.ID, Org: "datum-cloud", Repo: "enhancements", Number: 1, URL: "https://github.com/datum-cloud/enhancements/issues/1",
		Title: "Faster builds", BodyHTML: "<p>Builds are slow.</p>\n<p>Make them &lt;fast&gt;.</p>", BodyText: "Builds are slow.\n\nMake them <fast>.",
		State: "open", IssueType: "Feature", Labels: []string{"Build"}, Visibility: "public",
		CreatedAt: created, UpdatedAt: updated,
		// milo-os's project is refused to datum-cloud's installation.
		ProjectItems: []github.ProjectItem{{Owner: "datum-cloud", Number: 22, Status: "Done"}},
		SubIssues:    2, PullRequests: 3,
	}
	if fmt.Sprint(*is) != fmt.Sprint(want) {
		t.Errorf("Issue() =\n%+v\nwant\n%+v", *is, want)
	}
	if !strings.HasPrefix(is.ID, "I_") {
		t.Errorf("ID = %q, want an issue node ID", is.ID)
	}
	rl := e.dc.RateLimit()
	if rl == nil || rl.Limit != 5000 || rl.Remaining != 4999 || rl.ResetAt.Before(time.Now()) {
		t.Errorf("RateLimit() = %+v", rl)
	}

	// Through milo-os's installation, the issue has milo-os's project item.
	is, err = e.milo.Issue(ctx, "datum-cloud", "enhancements", 1, "Status")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(is.ProjectItems, []github.ProjectItem{{Owner: "milo-os", Number: 5, Status: "Todo"}}) {
		t.Errorf("ProjectItems through milo-os = %+v", is.ProjectItems)
	}

	closed, err := e.dc.Issue(ctx, "datum-cloud", "enhancements", 2, "")
	if err != nil || closed.State != "closed" || closed.StateReason != "not_planned" || closed.IssueType != "Bug" {
		t.Errorf("closed issue = %+v, %v", closed, err)
	}
	if is, err := e.dc.Issue(ctx, "datum-cloud", "secret", 1, ""); err != nil || is.Visibility != "private" {
		t.Errorf("own private issue = %+v, %v", is, err)
	}
	if is, err := e.dc.Issue(ctx, "datum-cloud", "inner", 1, ""); !errors.Is(err, github.ErrNotFound) {
		t.Errorf("missing issue in an internal repo = %+v, %v; want ErrNotFound", is, err)
	}
	for _, c := range []struct {
		client          *github.Client
		org, repo, what string
		n               int32
	}{
		{e.dc, "datum-cloud", "enhancements", "missing issue", 99},
		{e.dc, "datum-cloud", "nope", "missing repository", 1},
		{e.dc, "nobody", "nope", "missing org", 1},
		{e.dc, "datum-cloud", "compute", "pull request", 50},
		{e.milo, "datum-cloud", "secret", "another org's private repository", 1},
		{e.dc, "milo-os", "hidden", "another org's private repository", 1},
	} {
		if _, err := c.client.Issue(ctx, c.org, c.repo, c.n, ""); !errors.Is(err, github.ErrNotFound) {
			t.Errorf("Issue(%s) error = %v, want ErrNotFound", c.what, err)
		}
	}
}

func TestIssueFollowsTransfersAndRenames(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	call(t, e, "POST", "/_fake/repos/datum-cloud/enhancements/issues/3/transfer", `{"repo": "compute"}`, nil)
	is, err := e.dc.Issue(ctx, "datum-cloud", "enhancements", 3, "")
	if err != nil || is.Repo != "compute" || is.Number != 53 {
		t.Errorf("transferred issue = %+v, %v; want compute#53", is, err)
	}
	call(t, e, "POST", "/_fake/repos/datum-cloud/compute/rename", `{"name": "compute-api"}`, nil)
	is, err = e.dc.Issue(ctx, "datum-cloud", "compute", 1, "")
	if err != nil || is.Repo != "compute-api" {
		t.Errorf("issue in a renamed repository = %+v, %v", is, err)
	}
	repos, err := e.dc.Repositories(ctx, []github.RepositoryRef{{Org: "datum-cloud", Repo: "compute"}})
	if err != nil || repos[0] == nil || repos[0].Ref.Repo != "compute-api" {
		t.Errorf("Repositories(renamed) = %+v, %v", repos, err)
	}
}

func TestSearchIssues(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	src := &v1.GitHubSource{
		Org:          "datum-cloud",
		Repositories: v1.RepositorySelector{Exclude: []string{"compute", "secr*"}},
		Issues:       v1.IssueSelector{IssueTypes: []string{"Feature", "Bug"}, Labels: []string{"Build"}, ExcludeLabels: []string{"feedback:hide"}},
	}
	numbers := func(issues []github.Issue) []string {
		var out []string
		for _, is := range issues {
			out = append(out, fmt.Sprintf("%s/%s#%d", is.Org, is.Repo, is.Number))
		}
		return out
	}
	queries := githubsync.SearchQueries(src)
	if len(queries) != 2 {
		t.Fatalf("SearchQueries() = %q", queries)
	}
	for _, q := range queries {
		found, err := e.dc.SearchIssues(ctx, q, "", time.Now())
		if err != nil {
			t.Fatalf("SearchIssues(%q): %v", q, err)
		}
		// Not #2 (excluded label), compute (excluded repo), secret
		// (private), nor milo-os's.
		if got := numbers(found); !slices.Equal(got, []string{"datum-cloud/enhancements#1"}) {
			t.Errorf("SearchIssues(%q) = %v", q, got)
		}
		if found[0].ProjectItems[0].Status != "Done" {
			t.Errorf("search result's project items = %+v", found[0].ProjectItems)
		}
	}

	// The incremental sweep's query.
	q := githubsync.UpdatedQuery(&v1.GitHubSource{Org: "datum-cloud", Repositories: v1.RepositorySelector{Exclude: []string{"compute"}}}, updated)
	found, err := e.dc.SearchIssues(ctx, q, "", time.Now())
	if err != nil || !slices.Equal(numbers(found), []string{"datum-cloud/enhancements#1"}) {
		t.Errorf("SearchIssues(%q) = %v, %v", q, numbers(found), err)
	}
	q = githubsync.UpdatedQuery(&v1.GitHubSource{Org: "datum-cloud"}, created)
	found, err = e.dc.SearchIssues(ctx, q, "", time.Now())
	want := []string{"datum-cloud/enhancements#1", "datum-cloud/enhancements#2", "datum-cloud/enhancements#3", "datum-cloud/compute#1"}
	if err != nil || !slices.Equal(numbers(found), want) {
		t.Errorf("SearchIssues(%q) = %v, %v; want %v", q, numbers(found), err, want)
	}

	// Private repositories of the installation's own org are found without
	// is:public; another org's aren't.
	found, err = e.dc.SearchIssues(ctx, `org:datum-cloud is:issue type:"Feature" -repo:datum-cloud/compute`, "", time.Now())
	if err != nil || !slices.Equal(numbers(found), []string{"datum-cloud/enhancements#1", "datum-cloud/secret#1"}) {
		t.Errorf("search with private = %v, %v", numbers(found), err)
	}
	if found, _ := e.milo.SearchIssues(ctx, `org:datum-cloud is:issue type:"Feature"`, "", time.Now()); len(found) != 2 {
		t.Errorf("milo-os searching datum-cloud = %v, want the 2 public Features", numbers(found))
	}

	// A hidden issue is left out, as a lagging index would.
	call(t, e, "PATCH", "/_fake/repos/datum-cloud/enhancements/issues/1", `{"searchHidden": true}`, nil)
	if found, _ := e.dc.SearchIssues(ctx, queries[0], "", time.Now()); len(found) != 0 {
		t.Errorf("searchHidden issue was found: %v", numbers(found))
	}

	if _, err := e.dc.SearchIssues(ctx, "org:datum-cloud reactions:>5", "", time.Now()); err == nil || !strings.Contains(err.Error(), "reactions") {
		t.Errorf("unsupported qualifier error = %v, want one naming it", err)
	}
}

func TestSearchIssuesPagesAndSplits(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	var issues []fakegithub.IssueInput
	for i := range 1100 {
		at := created.Add(time.Duration(i) * time.Hour)
		issues = append(issues, fakegithub.IssueInput{Org: "milo-os", Repo: "milo", Title: ptr(fmt.Sprint("bulk ", i)), Labels: &[]string{"bulk"}, CreatedAt: &at})
	}
	if err := e.fake.Apply(fakegithub.Seed{Issues: issues}); err != nil {
		t.Fatal(err)
	}
	// More than search returns for one query: SearchIssues splits by
	// creation date.
	found, err := e.dc.SearchIssues(ctx, `org:milo-os is:issue label:"bulk"`, "", time.Now())
	if err != nil || len(found) != 1100 {
		t.Fatalf("SearchIssues(1100 issues) = %d, %v", len(found), err)
	}
	for i := 1; i < len(found); i++ {
		if found[i].CreatedAt.Before(found[i-1].CreatedAt) {
			t.Fatal("results aren't sorted by creation")
		}
	}
}

func TestProjectItems(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	enh := issueID(t, e, "datum-cloud", "enhancements", 1)
	sub := issueID(t, e, "datum-cloud", "compute", 1)
	got, err := e.milo.ProjectItems(ctx, []string{enh, sub, "I_gone"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got[enh], []github.ProjectItem{{Owner: "milo-os", Number: 5, Status: "Todo"}}) || len(got[sub]) != 0 || len(got) != 2 {
		t.Errorf("ProjectItems() = %+v", got)
	}

	// An error on projectItems itself nulls the issue: it's refused, not
	// gone.
	e.addFailure(t, fakegithub.Failure{Match: "projectItems", Mode: "field", NullParent: true})
	got, err = e.dc.ProjectItems(ctx, []string{enh}, "")
	inc, ok := errors.AsType[*github.IncompleteError](err)
	if !ok || !slices.Equal(inc.IDs, []string{enh}) || len(got) != 0 {
		t.Errorf("ProjectItems() with a refusal = %+v, %v", got, err)
	}
}

func TestIssueByNodeID(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	got, err := e.dc.IssueByNodeID(ctx, issueID(t, e, "milo-os", "milo", 1))
	if err != nil || *got != (github.IssueRef{Org: "milo-os", Repo: "milo", Number: 1}) {
		t.Errorf("IssueByNodeID() = %+v, %v", got, err)
	}
	for _, id := range []string{"I_gone", issueID(t, e, "milo-os", "hidden", 1)} {
		if _, err := e.dc.IssueByNodeID(ctx, id); !errors.Is(err, github.ErrNotFound) {
			t.Errorf("IssueByNodeID(%s) error = %v, want ErrNotFound", id, err)
		}
	}
}

func TestIssueSummaries(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	refs := []github.IssueRef{
		{Org: "datum-cloud", Repo: "enhancements", Number: 1},
		{Org: "datum-cloud", Repo: "enhancements", Number: 99},
		{Org: "datum-cloud", Repo: "secret", Number: 1},
		{Org: "milo-os", Repo: "milo", Number: 1},
	}
	got, err := e.milo.IssueSummaries(context.Background(), refs)
	if err != nil {
		t.Fatal(err)
	}
	if got[1] != nil || got[2] != nil {
		t.Errorf("missing and private issues = %+v, %+v; want nil", got[1], got[2])
	}
	s := got[0]
	if s == nil || s.Ref != refs[0] || s.State != "open" || !s.UpdatedAt.Equal(updated) || s.Visibility != "public" ||
		!slices.Equal(s.Labels, []string{"Build"}) || s.LabelCount != 1 || s.ThumbsUp != 3 || s.SubIssues != 2 || s.PullRequests != 3 {
		t.Errorf("summary = %+v", s)
	}
	if got[3] == nil || got[3].Ref != refs[3] {
		t.Errorf("summary = %+v", got[3])
	}
}

func TestRepositories(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	got, err := e.dc.Repositories(context.Background(), []github.RepositoryRef{
		{Org: "datum-cloud", Repo: "secret"}, {Org: "milo-os", Repo: "hidden"}, {Org: "milo-os", Repo: "milo"}, {Org: "datum-cloud", Repo: "inner"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got[0] == nil || got[0].Visibility != "private" || got[1] != nil || got[2] == nil || got[2].Visibility != "public" || got[3].Visibility != "internal" {
		t.Errorf("Repositories() = %+v %+v %+v %+v", got[0], got[1], got[2], got[3])
	}
}

func TestIssueRepositories(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	// Private, internal and archived repositories are left out, and pages
	// are followed.
	call(t, e, "PUT", "/_fake/repos/datum-cloud/old", `{"archived": true}`, nil)
	for i := range 101 {
		call(t, e, "PUT", fmt.Sprintf("/_fake/repos/datum-cloud/many-%03d", i), `{}`, nil)
	}
	got, err := e.dc.IssueRepositories(ctx, "datum-cloud")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, r := range got {
		names[r.Name] = true
		if !slices.Equal(r.IssueTypes, []string{"Bug", "Feature", "Enhancement"}) {
			t.Errorf("%s has issue types %v", r.Name, r.IssueTypes)
		}
	}
	if len(got) != 104 || !names["enhancements"] || !names["compute"] || !names["changelog"] || !names["many-100"] {
		t.Errorf("IssueRepositories() = %d: %v", len(got), names)
	}
	if _, err := e.dc.IssueRepositories(ctx, "nobody"); !errors.Is(err, github.ErrNotFound) {
		t.Errorf("IssueRepositories(missing org) = %v, want ErrNotFound", err)
	}
}

func TestThumbsUp(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	r, err := e.dc.ThumbsUp(ctx, "datum-cloud", "enhancements", 1)
	if err != nil {
		t.Fatal(err)
	}
	// The deleted account's 👍 counts but has no user; carol's ❤️ isn't
	// a 👍.
	if r.Total != 3 || len(r.Users) != 2 || r.Users[0].Login != "bob" || r.Users[1].Login != "alice" || !r.Users[0].At.Equal(created.Add(time.Hour)) {
		t.Errorf("ThumbsUp() = %+v", r)
	}
	// More than a page.
	call(t, e, "POST", "/_fake/repos/milo-os/milo/issues/1/reactions", `{"login": "fan", "count": 250}`, nil)
	r, err = e.dc.ThumbsUp(ctx, "milo-os", "milo", 1)
	if err != nil || r.Total != 250 || len(r.Users) != 250 {
		t.Fatalf("ThumbsUp() of 250 = %d/%d, %v", len(r.Users), r.Total, err)
	}
	if _, err := e.dc.ThumbsUp(ctx, "milo-os", "hidden", 1); !errors.Is(err, github.ErrNotFound) {
		t.Errorf("ThumbsUp(private) error = %v", err)
	}
}

func TestMilestones(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	m, err := e.dc.Milestone(ctx, "datum-cloud", "enhancements", 1)
	if err != nil {
		t.Fatal(err)
	}
	if m.Title != "v1.0" || m.Description != "The first one" || m.State != "open" || !m.DueOn.Equal(time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)) ||
		m.Visibility != "public" || !slices.Equal(m.Issues, []int32{1}) || m.URL != "https://github.com/datum-cloud/enhancements/milestone/1" {
		t.Errorf("Milestone() = %+v", m)
	}
	if _, err := e.dc.Milestone(ctx, "datum-cloud", "enhancements", 9); !errors.Is(err, github.ErrNotFound) {
		t.Errorf("Milestone(missing) error = %v", err)
	}
	// More issues than one page.
	var issues []fakegithub.IssueInput
	for range 130 {
		issues = append(issues, fakegithub.IssueInput{Org: "datum-cloud", Repo: "enhancements", Title: ptr("x"), Milestone: ptr(int32(2))})
	}
	if err := e.fake.Apply(fakegithub.Seed{Issues: issues}); err != nil {
		t.Fatal(err)
	}
	all, err := e.dc.Milestones(ctx, "datum-cloud", "enhancements")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].Number != 1 || all[1].Number != 2 || all[1].State != "closed" || len(all[1].Issues) != 130 {
		t.Errorf("Milestones() = %d milestones, second with %d issues", len(all), len(all[len(all)-1].Issues))
	}
	if _, err := e.milo.Milestones(ctx, "datum-cloud", "secret"); !errors.Is(err, github.ErrNotFound) {
		t.Errorf("Milestones(private) error = %v", err)
	}
}

func TestDiscussions(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	d, err := e.dc.Discussion(ctx, "datum-cloud", "changelog", 10)
	if err != nil {
		t.Fatal(err)
	}
	if d.Title != "Release 1" || d.BodyHTML != "<p>Shipped.</p>" || d.Category != "changelog" || d.CategoryName != "Changelog" ||
		!slices.Equal(d.Labels, []string{"compute"}) || d.ThumbsUp != 4 || d.Visibility != "public" ||
		!d.PublishedAt.Equal(created.Add(time.Hour)) || !d.UpdatedAt.Equal(updated) {
		t.Errorf("Discussion() = %+v", d)
	}
	if _, err := e.dc.Discussion(ctx, "datum-cloud", "changelog", 99); !errors.Is(err, github.ErrNotFound) {
		t.Errorf("Discussion(missing) error = %v", err)
	}
	cat, err := e.dc.DiscussionCategory(ctx, "datum-cloud", "changelog", "CHANGELOG")
	if err != nil || !cat.Found || len(cat.Discussions) != 1 || cat.Discussions[0].Number != 10 || cat.Discussions[0].ThumbsUp != 4 {
		t.Errorf("DiscussionCategory() = %+v, %v", cat, err)
	}
	cat, err = e.dc.DiscussionCategory(ctx, "datum-cloud", "changelog", "Announcements")
	if err != nil || cat.Found {
		t.Errorf("DiscussionCategory(missing) = %+v, %v", cat, err)
	}
}

func TestFilesAndClosingIssues(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	put := func(path, text string) {
		t.Helper()
		call(t, e, "PUT", "/_fake/repos/datum-cloud/enhancements/files/"+path, fmt.Sprintf(`{"text": %q}`, text), nil)
	}
	put("docs/changelog.mdx", "<Update label=\"December 11, 2026\">\n  ## One\n</Update>\n")
	f, err := e.dc.File(ctx, "datum-cloud", "enhancements", "docs/changelog.mdx")
	if err != nil || !strings.Contains(f.Text, "## One") || f.Branch != "main" || f.Visibility != "public" || f.OID == "" || f.Commit == "" || f.CommittedAt.IsZero() {
		t.Fatalf("File() = %+v, %v", f, err)
	}
	// Another commit moves the commit time and object IDs.
	put("docs/changelog.mdx", "<Update label=\"December 12, 2026\">\n  ## Two\n</Update>\n")
	g, err := e.dc.File(ctx, "datum-cloud", "enhancements", "docs/changelog.mdx")
	if err != nil || !g.CommittedAt.After(f.CommittedAt) || g.OID == f.OID || g.Commit == f.Commit {
		t.Errorf("File() after a commit = %+v, %v; was %+v", g, err, f)
	}
	for _, path := range []string{"missing.mdx", "docs"} {
		if _, err := e.dc.File(ctx, "datum-cloud", "enhancements", path); !errors.Is(err, github.ErrNotFound) {
			t.Errorf("File(%s) = %v, want ErrNotFound", path, err)
		}
	}

	got, err := e.dc.ClosingIssues(ctx, []github.PullRequestRef{
		{Org: "datum-cloud", Repo: "compute", Number: 50}, {Org: "datum-cloud", Repo: "compute", Number: 52}, {Org: "datum-cloud", Repo: "compute", Number: 99},
	})
	if err != nil || len(got) != 3 || !slices.Equal(got[0], []github.IssueRef{{Org: "datum-cloud", Repo: "enhancements", Number: 1}}) ||
		!slices.Equal(got[1], []github.IssueRef{{Org: "datum-cloud", Repo: "compute", Number: 1}}) || got[2] != nil {
		t.Errorf("ClosingIssues() = %v, %v", got, err)
	}
}

func TestWork(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	w, err := e.dc.Work(ctx, "datum-cloud", "enhancements", 1, "", true)
	if err != nil {
		t.Fatal(err)
	}
	// milo-os/hidden's sub-issue and pull request are refused to
	// datum-cloud's installation.
	if len(w.SubIssues) != 1 || len(w.PullRequests) != 2 {
		t.Fatalf("Work() = %+v", w)
	}
	sub := w.SubIssues[0]
	if sub.Ref != (github.IssueRef{Org: "datum-cloud", Repo: "compute", Number: 1}) || sub.State != "open" || sub.Visibility != "public" ||
		!slices.Equal(sub.ProjectItems, []github.ProjectItem{{Owner: "datum-cloud", Number: 22, Status: "In progress"}}) ||
		len(sub.PullRequests) != 1 || sub.PullRequests[0].State != "open" {
		t.Errorf("sub-issue = %+v", sub)
	}
	if pr := w.PullRequests[0]; pr.Ref.Number != 50 || pr.State != "merged" || pr.URL != "https://github.com/datum-cloud/compute/pull/50" {
		t.Errorf("pull request = %+v", pr)
	}
	// milo-os's installation sees its private work.
	w, err = e.milo.Work(ctx, "datum-cloud", "enhancements", 1, "", true)
	if err != nil || len(w.SubIssues) != 2 || len(w.PullRequests) != 3 || w.SubIssues[1].Visibility != "private" {
		t.Errorf("Work() through milo-os = %+v, %v", w, err)
	}
	// Without sub-issues, none are read.
	w, err = e.dc.Work(ctx, "datum-cloud", "enhancements", 1, "", false)
	if err != nil || len(w.SubIssues) != 0 || len(w.PullRequests) != 2 {
		t.Errorf("Work(no sub-issues) = %+v, %v", w, err)
	}
	if _, err := e.dc.Work(ctx, "datum-cloud", "enhancements", 99, "", true); !errors.Is(err, github.ErrNotFound) {
		t.Errorf("Work(missing) error = %v", err)
	}
}

func TestWriteBack(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	start := time.Now().Add(-time.Second)

	target, err := e.dc.IssueTarget(ctx, "datum-cloud", "enhancements", "enhancement")
	if err != nil || target.RepositoryID == "" || target.IssueTypeID == "" {
		t.Fatalf("IssueTarget() = %+v, %v", target, err)
	}
	if _, err := e.dc.IssueTarget(ctx, "datum-cloud", "enhancements", "Epic"); !errors.Is(err, github.ErrNotFound) {
		t.Errorf("IssueTarget(missing type) error = %v", err)
	}
	if _, err := e.dc.IssueTarget(ctx, "datum-cloud", "nope", "Bug"); !errors.Is(err, github.ErrNotFound) {
		t.Errorf("IssueTarget(missing repo) error = %v", err)
	}

	is, err := e.dc.CreateIssue(ctx, target, "From feedback", "Please.")
	if err != nil || is.Number != 4 || is.ID == "" || !is.ByBot || is.URL != "https://github.com/datum-cloud/enhancements/issues/4" {
		t.Fatalf("CreateIssue() = %+v, %v", is, err)
	}
	recent, err := e.dc.RecentIssues(ctx, "datum-cloud", "enhancements", start)
	if err != nil || len(recent) != 1 || recent[0].ID != is.ID || !recent[0].ByBot || recent[0].Body != "Please." {
		t.Errorf("RecentIssues() = %+v, %v", recent, err)
	}
	if read, err := e.dc.Issue(ctx, "datum-cloud", "enhancements", 4, ""); err != nil || read.IssueType != "Enhancement" {
		t.Errorf("created issue = %+v, %v", read, err)
	}

	// Another org's repository can be read but not written.
	other, err := e.dc.IssueTarget(ctx, "milo-os", "milo", "Task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.dc.CreateIssue(ctx, other, "x", "y"); err == nil || !strings.Contains(err.Error(), "not accessible") {
		t.Errorf("CreateIssue in another org = %v, want a refusal", err)
	}

	p, err := e.dc.Project(ctx, "datum-cloud", 22, "Votes")
	if err != nil || p.ID == "" || p.VotesFieldID == "" {
		t.Fatalf("Project() = %+v, %v", p, err)
	}
	if p, err := e.dc.Project(ctx, "datum-cloud", 22, ""); err != nil || p.VotesFieldID != "" {
		t.Errorf("Project(no votes field) = %+v, %v", p, err)
	}
	for _, field := range []string{"Status", "Nope"} {
		if _, err := e.dc.Project(ctx, "datum-cloud", 22, field); !errors.Is(err, github.ErrNotFound) {
			t.Errorf("Project(%s) error = %v, want ErrNotFound", field, err)
		}
	}
	if _, err := e.dc.Project(ctx, "datum-cloud", 23, "Votes"); !errors.Is(err, github.ErrNotFound) {
		t.Errorf("Project(missing) error = %v", err)
	}
	if _, err := e.dc.Project(ctx, "milo-os", 5, ""); err == nil || errors.Is(err, github.ErrNotFound) {
		t.Errorf("Project(another org's) error = %v, want a refusal", err)
	}

	item, err := e.dc.AddToProject(ctx, p.ID, is.ID)
	if err != nil || item == "" {
		t.Fatalf("AddToProject() = %q, %v", item, err)
	}
	if again, err := e.dc.AddToProject(ctx, p.ID, is.ID); err != nil || again != item {
		t.Errorf("AddToProject() again = %q, %v; want %q", again, err, item)
	}
	pv, err := e.dc.ProjectVotes(ctx, "datum-cloud", "enhancements", 4, "datum-cloud", 22, "Votes")
	if err != nil || pv == nil || pv.ItemID != item || pv.ProjectID != p.ID || pv.Votes != nil {
		t.Fatalf("ProjectVotes() = %+v, %v", pv, err)
	}
	if err := e.dc.SetVotes(ctx, p.ID, item, p.VotesFieldID, 12); err != nil {
		t.Fatal(err)
	}
	pv, err = e.dc.ProjectVotes(ctx, "datum-cloud", "enhancements", 4, "datum-cloud", 22, "Votes")
	if err != nil || pv.Votes == nil || *pv.Votes != 12 {
		t.Errorf("ProjectVotes() after SetVotes = %+v, %v", pv, err)
	}
	// Not on the project; and on one the installation can't read, which
	// GitHub may have refused.
	if pv, err := e.dc.ProjectVotes(ctx, "datum-cloud", "enhancements", 3, "datum-cloud", 22, "Votes"); err != nil || pv != nil {
		t.Errorf("ProjectVotes(not on the project) = %+v, %v", pv, err)
	}
	if _, err := e.dc.ProjectVotes(ctx, "datum-cloud", "enhancements", 1, "milo-os", 5, "Votes"); err == nil {
		t.Error("ProjectVotes(another org's project): want the refusal")
	}
	if err := e.dc.SetVotes(ctx, p.ID, item, "PVTF_nope", 1); err == nil {
		t.Error("SetVotes(missing field): want an error")
	}

	var writes []fakegithub.Write
	call(t, e, "GET", "/_fake/writes", "", &writes)
	var ops []string
	for _, w := range writes {
		ops = append(ops, w.Op)
	}
	if want := []string{"createIssue", "addProjectV2ItemById", "addProjectV2ItemById", "updateProjectV2ItemFieldValue"}; !slices.Equal(ops, want) {
		t.Errorf("writes = %v, want %v", ops, want)
	}
	if w := writes[0]; w.Repo != "datum-cloud/enhancements" || w.Title != "From feedback" || w.IssueType != "Enhancement" || w.InstallationID != 7 {
		t.Errorf("createIssue write = %+v", w)
	}
	if !writes[2].Existing || writes[3].Value != 12.0 || writes[3].Field != "Votes" {
		t.Errorf("project writes = %+v", writes[1:])
	}
}

func TestFailures(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	q := `org:datum-cloud is:issue`

	e.addFailure(t, fakegithub.Failure{Match: "search", Type: "SERVICE_UNAVAILABLE", Message: "timeout"})
	if _, err := e.dc.SearchIssues(ctx, q, "", time.Now()); err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Errorf("injected error = %v", err)
	}
	if _, err := e.dc.SearchIssues(ctx, q, "", time.Now()); err != nil {
		t.Errorf("after the failure ran out: %v", err)
	}

	for _, mode := range []string{"rateLimit", "secondaryRateLimit", "graphqlRateLimit"} {
		e.addFailure(t, fakegithub.Failure{Match: "repository", Mode: mode, RetryAfter: 120})
		_, err := e.dc.Issue(ctx, "datum-cloud", "enhancements", 1, "")
		rl, ok := errors.AsType[*github.RateLimitError](err)
		if !ok || rl.RetryAt.Before(time.Now().Add(100*time.Second)) {
			t.Errorf("%s: error = %v, want a RateLimitError about 2 minutes away", mode, err)
		}
	}

	e.addFailure(t, fakegithub.Failure{Match: "createIssue", Mode: "http", Status: 502})
	target, _ := e.dc.IssueTarget(ctx, "datum-cloud", "enhancements", "Bug")
	if _, err := e.dc.CreateIssue(ctx, target, "x", "y"); err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("HTTP failure = %v", err)
	}

	// A closing pull request refused as a whole: the issue reads without
	// them.
	e.addFailure(t, fakegithub.Failure{Match: "closedByPullRequestsReferences", Mode: "field", Count: -1})
	is, err := e.dc.Issue(ctx, "datum-cloud", "enhancements", 1, "")
	if err != nil || is.PullRequests != 0 {
		t.Errorf("Issue() without pull request access = %+v, %v", is, err)
	}
	call(t, e, "DELETE", "/_fake/failures", "", nil)

	// A revoked token is replaced.
	e.fake.RevokeTokens()
	if _, err := e.dc.Issue(ctx, "datum-cloud", "enhancements", 1, ""); err != nil {
		t.Errorf("after revoking tokens: %v", err)
	}

	// The app's own REST calls can fail too.
	e.addFailure(t, fakegithub.Failure{Match: "installation", Mode: "http", Status: 500})
	if _, err := e.app.InstallationID(ctx, "milo-os"); err == nil {
		t.Error("InstallationID with an injected failure: want an error")
	}
}

func issueID(t *testing.T, e *env, org, repo string, n int) string {
	t.Helper()
	var is struct {
		ID string `json:"id"`
	}
	call(t, e, "GET", fmt.Sprintf("/_fake/repos/%s/%s/issues/%d", org, repo, n), "", &is)
	return is.ID
}

func (e *env) addFailure(t *testing.T, f fakegithub.Failure) {
	t.Helper()
	if _, err := e.fake.AddFailure(f); err != nil {
		t.Fatal(err)
	}
}
