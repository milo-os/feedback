package githubsync

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.miloapis.com/feedback/internal/ghwebhook"
	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// sweepRequests records the sources WebhookHandler asks to sweep.
type sweepRequests struct {
	mu    sync.Mutex
	names []string
}

func (s *sweepRequests) sweep(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.names = append(s.names, name)
	return nil
}

func (s *sweepRequests) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.names)
}

func newWebhookHandler(c client.Client, gh GitHub) (*WebhookHandler, *sweepRequests) {
	sweeps := &sweepRequests{}
	return &WebhookHandler{Client: c, Syncer: newSyncer(c, gh), Sweep: sweeps.sweep}, sweeps
}

func handle(t *testing.T, h *WebhookHandler, ev *ghwebhook.Event, want Outcome) {
	t.Helper()
	got, err := h.Handle(context.Background(), ev)
	if err != nil {
		t.Fatalf("Handle(%s %s): %v", ev.Name, ev.Action, err)
	}
	if got != want {
		t.Fatalf("Handle(%s %s) = %s, want %s", ev.Name, ev.Action, got, want)
	}
}

func getSource(t *testing.T, c client.Client, name string) *v1.FeedbackSource {
	t.Helper()
	var src v1.FeedbackSource
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, &src); err != nil {
		t.Fatal(err)
	}
	return &src
}

func issueEvent(is *github.Issue, action string) *ghwebhook.Event {
	return &ghwebhook.Event{Delivery: "d-" + action, Name: "issues", Action: action, InstallationID: 185055315,
		Kind: ghwebhook.KindIssue, Org: is.Org, Repo: is.Repo, Number: is.Number}
}

func TestWebhookSyncsTheIssue(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	h, _ := newWebhookHandler(c, gh)
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)

	// The event is only a pointer: the post comes from GitHub's answer.
	handle(t, h, issueEvent(is, "opened"), OutcomeSynced)
	name := v1.PostName(is.Org, is.Repo, is.Number)
	if p := getPost(t, c, name); p.Status.Title != is.Title || p.Status.State != v1.PostStatePlanning {
		t.Errorf("post status = %+v", p.Status)
	}

	// The label that included it is removed.
	is.Labels, is.IssueType = []string{"question"}, ""
	is.UpdatedAt = is.UpdatedAt.Add(time.Minute)
	gh.put(is)
	handle(t, h, issueEvent(is, "unlabeled"), OutcomeSynced)
	wantGone(t, c, name)

	// The issue is deleted: GitHub no longer has it.
	is2 := sweepIssue(t, src, "enhancements", 2)
	gh.put(is2)
	handle(t, h, issueEvent(is2, "opened"), OutcomeSynced)
	gh.mu.Lock()
	delete(gh.issues, key(is2.Org, is2.Repo, is2.Number))
	gh.mu.Unlock()
	handle(t, h, issueEvent(is2, "deleted"), OutcomeSynced)
	wantGone(t, c, v1.PostName(is2.Org, is2.Repo, is2.Number))

	got := getSource(t, c, src.Name)
	if got.Status.LastWebhookAt == nil || !got.Status.LastWebhookAt.Time.Equal(time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("lastWebhookAt = %v", got.Status.LastWebhookAt)
	}
	var managers []string
	for _, f := range got.ManagedFields {
		if f.Subresource == "status" {
			managers = append(managers, f.Manager)
		}
	}
	if !slices.Contains(managers, WebhookFieldManager) {
		t.Errorf("status managers = %v, want %s", managers, WebhookFieldManager)
	}
}

func TestWebhookIgnores(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	h, sweeps := newWebhookHandler(c, gh)

	// No source for the org.
	other := &ghwebhook.Event{Name: "issues", Action: "opened", Kind: ghwebhook.KindIssue, Org: "no-source-" + src.Name, Repo: "x", Number: 1}
	handle(t, h, other, OutcomeIgnored)

	// A repository the source excludes, with no post: GitHub isn't asked.
	is := sweepIssue(t, src, "infra", 3)
	gh.put(is)
	gh.fail[key(is.Org, is.Repo, is.Number)] = errors.New("GitHub mustn't be read")
	handle(t, h, issueEvent(is, "opened"), OutcomeIgnored)

	// Discussions and milestones aren't synced yet; a new label changes
	// nothing.
	for _, ev := range []*ghwebhook.Event{
		{Name: "discussion", Action: "created", Kind: ghwebhook.KindDiscussion, Org: src.Spec.GitHub.Org, Repo: "x", Number: 1},
		{Name: "milestone", Action: "closed", Kind: ghwebhook.KindRepository, Org: src.Spec.GitHub.Org, Repo: "x"},
		{Name: "label", Action: "created", Kind: ghwebhook.KindRepository, Org: src.Spec.GitHub.Org, Repo: "x"},
		{Name: "repository", Action: "edited", Kind: ghwebhook.KindRepository, Org: src.Spec.GitHub.Org, Repo: "x"},
	} {
		handle(t, h, ev, OutcomeIgnored)
	}
	if got := sweeps.got(); len(got) != 0 {
		t.Errorf("sweeps = %v, want none", got)
	}
	// They are still webhooks for the source.
	if got := getSource(t, c, src.Name); got.Status.LastWebhookAt == nil {
		t.Error("lastWebhookAt not set")
	}
}

func TestWebhookExcludedRepo(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	h, _ := newWebhookHandler(c, gh)
	is := sweepIssue(t, src, "enhancements", 4)
	gh.put(is)
	handle(t, h, issueEvent(is, "opened"), OutcomeSynced)

	// The source stops including the repository; until the next sweep, the
	// post is still there, so an event for it re-reads and deletes it.
	src = getSource(t, c, src.Name)
	src.Spec.GitHub.Repositories.Exclude = append(src.Spec.GitHub.Repositories.Exclude, "enhancements")
	if err := c.Update(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	handle(t, h, issueEvent(is, "edited"), OutcomeSynced)
	wantGone(t, c, v1.PostName(is.Org, is.Repo, is.Number))
}

func TestWebhookRepositoryChangesSweep(t *testing.T) {
	c := milo(t)
	src := sweepSource(t, c)
	h, sweeps := newWebhookHandler(c, newFakeGitHub())
	for _, ev := range []*ghwebhook.Event{
		{Name: "repository", Action: "privatized", Kind: ghwebhook.KindRepository, Org: src.Spec.GitHub.Org, Repo: "x"},
		{Name: "repository", Action: "renamed", Kind: ghwebhook.KindRepository, Org: strings.ToUpper(src.Spec.GitHub.Org), Repo: "x"},
		{Name: "label", Action: "deleted", Kind: ghwebhook.KindRepository, Org: src.Spec.GitHub.Org, Repo: "x"},
	} {
		handle(t, h, ev, OutcomeSweep)
	}
	if got := sweeps.got(); !slices.Equal(got, []string{src.Name, src.Name, src.Name}) {
		t.Errorf("sweeps = %v", got)
	}
}

// TestWebhookProjectItem follows a project item event, which
// the project owner's installation sends, to an issue in another source's
// org that only that org's installation can see.
func TestWebhookProjectItem(t *testing.T) {
	c := milo(t)
	ctx := context.Background()
	gh := newFakeGitHub()
	owner := uniq(t)
	mk := func(org string, id int64) *v1.FeedbackSource {
		s := testSource()
		s.Name, s.Spec.GitHub.Org, s.Spec.GitHub.InstallationID = org, org, id
		s.Spec.GitHub.Project.Owner = owner
		if err := c.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	mk(owner, 1001)
	other := mk(owner+"-b", 1002)
	gh.installations = map[string]int64{owner: 1001, other.Name: 1002}

	is := sweepIssue(t, other, "milo", 7)
	is.ID = "I_" + other.Name
	gh.put(is)
	gh.projects[is.ID] = []github.ProjectItem{{Owner: owner, Number: 22, Status: "Done"}}
	h, _ := newWebhookHandler(c, gh)
	handle(t, h, &ghwebhook.Event{Name: "projects_v2_item", Action: "edited", InstallationID: 1001,
		Kind: ghwebhook.KindProjectItem, Org: owner, NodeID: is.ID}, OutcomeSynced)
	if p := getPost(t, c, v1.PostName(is.Org, is.Repo, is.Number)); p.Status.State != v1.PostStateShipped {
		t.Errorf("post state = %s, want shipped from the project", p.Status.State)
	}
	gh.mu.Lock()
	reads := slices.Clone(gh.nodeReads)
	gh.mu.Unlock()
	if len(reads) < 2 || reads[0] != 1001 || reads[len(reads)-1] != 1002 {
		t.Errorf("installations asked = %v, want the sender's first and the issue's org's last", reads)
	}
	if got := getSource(t, c, other.Name); got.Status.LastWebhookAt == nil {
		t.Error("the issue's source should record the webhook")
	}

	// Content no installation can see is ignored.
	handle(t, h, &ghwebhook.Event{Name: "projects_v2_item", Action: "edited", InstallationID: 1001,
		Kind: ghwebhook.KindProjectItem, Org: owner, NodeID: "I_private"}, OutcomeIgnored)
}

func TestWebhookErrorsAreRetried(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	h, _ := newWebhookHandler(c, gh)
	is := sweepIssue(t, src, "enhancements", 5)
	gh.put(is)
	retryAt := time.Date(2026, 10, 8, 13, 0, 0, 0, time.UTC)
	gh.fail[key(is.Org, is.Repo, is.Number)] = &github.RateLimitError{RetryAt: retryAt, Message: "API rate limit exceeded"}
	_, err := h.Handle(context.Background(), issueEvent(is, "edited"))
	if _, ok := errors.AsType[*github.RateLimitError](err); !ok {
		t.Fatalf("Handle error = %v, want a rate limit", err)
	}
	if got := getSource(t, c, src.Name); got.Status.LastWebhookAt != nil {
		t.Error("lastWebhookAt set for an event that failed")
	}
}

func TestLastWebhookAt(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	h, _ := newWebhookHandler(c, gh)
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	h.Syncer.Now = func() time.Time { return now }
	ev := &ghwebhook.Event{Name: "discussion", Kind: ghwebhook.KindDiscussion, Org: src.Spec.GitHub.Org, Repo: "x", Number: 1}
	handle(t, h, ev, OutcomeIgnored)
	first := getSource(t, c, src.Name)

	now = now.Add(30 * time.Second)
	handle(t, h, ev, OutcomeIgnored)
	if got := getSource(t, c, src.Name); got.ResourceVersion != first.ResourceVersion {
		t.Error("lastWebhookAt written again within StatusInterval")
	}

	// A sweep's status write keeps it.
	r := &SourceReconciler{Client: c, Syncer: newSyncer(c, gh), Interval: time.Hour}
	reconcileSource(t, r, first)
	if got := getSource(t, c, src.Name); got.Status.LastWebhookAt == nil || got.Status.LastReconcile == nil {
		t.Errorf("after a sweep: lastWebhookAt %v, lastReconcile %v", got.Status.LastWebhookAt, got.Status.LastReconcile)
	}

	now = now.Add(time.Minute)
	handle(t, h, ev, OutcomeIgnored)
	got := getSource(t, c, src.Name)
	if want := metav1.NewTime(now); got.Status.LastWebhookAt == nil || !got.Status.LastWebhookAt.Equal(&want) {
		t.Errorf("lastWebhookAt = %v, want %v", got.Status.LastWebhookAt, now)
	}
	if got.Status.LastReconcile == nil {
		t.Error("writing lastWebhookAt dropped lastReconcile")
	}
}
