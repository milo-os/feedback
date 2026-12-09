package githubsync

import (
	"context"
	"errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

func (f *fakeGitHub) setReactions(is *github.Issue, logins ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var rs []github.Reaction
	for i, l := range logins {
		rs = append(rs, github.Reaction{Login: l, At: time.Date(2026, 10, 1, 9, i, 0, 0, time.UTC)})
	}
	f.reactions[key(is.Org, is.Repo, is.Number)] = rs
}

func (f *fakeGitHub) takeThumbsUpReads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.thumbsUpReads
	f.thumbsUpReads = nil
	slices.Sort(out)
	return out
}

// applyOperatorVotes writes the operator's vote fields, as feedback-operator.
func applyOperatorVotes(t *testing.T, c client.Client, name string, datum int64) {
	t.Helper()
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "Post",
		"metadata":   map[string]any{"name": name},
		"status":     map[string]any{"votes": map[string]any{"datum": datum, "total": datum}},
	}}
	if err := c.Status().Apply(context.Background(), client.ApplyConfigurationFromUnstructured(u), client.FieldOwner("feedback-operator"), client.ForceOwnership); err != nil {
		t.Fatal(err)
	}
}

// TestReactionsSweep checks the 👍 sweep reads reactors only for posts
// whose count changed, applies them as its own field manager, re-syncs
// posts it finds out of date, and refreshes the project Status of planned
// and picked-up posts only.
func TestReactionsSweep(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	org := src.Spec.GitHub.Org
	onProject := func(is *github.Issue, status string) {
		is.ProjectItems = []github.ProjectItem{{Owner: org, Number: 22, Status: status}}
	}
	name := func(is *github.Issue) string { return v1.PostName(is.Org, is.Repo, is.Number) }

	liked := sweepIssue(t, src, "enhancements", 1)
	onProject(liked, "Backlog")
	unliked := sweepIssue(t, src, "enhancements", 2)
	onProject(unliked, "Backlog")
	closed := sweepIssue(t, src, "enhancements", 3)
	closed.State, closed.StateReason = "closed", "completed"
	planned := sweepIssue(t, src, "enhancements", 4)
	onProject(planned, "Planning")
	backlog := sweepIssue(t, src, "enhancements", 5)
	onProject(backlog, "Backlog")
	stale := sweepIssue(t, src, "enhancements", 6)
	onProject(stale, "Backlog")
	issues := []*github.Issue{liked, unliked, closed, planned, backlog, stale}
	for _, is := range issues {
		gh.put(is)
		syncIssue(t, s, src, is, Created)
	}
	gh.setReactions(liked, "ada", "grace")
	gh.setReactions(closed, "linus")
	applyOperatorVotes(t, c, name(liked), 3)

	// Behind the webhooks' back: the planned and backlog issues move on the
	// project, which doesn't change their update time, and the stale one
	// is renamed.
	onProject(planned, "In progress")
	onProject(backlog, "Planning")
	stale.Title, stale.UpdatedAt = "Renamed", stale.UpdatedAt.Add(time.Minute)
	for _, is := range []*github.Issue{planned, backlog, stale} {
		gh.put(is)
	}
	gh.mu.Lock()
	gh.projectReads = nil
	gh.mu.Unlock()

	checked, err := r.SweepReactions(context.Background(), src)
	if err != nil || checked != 5 {
		t.Fatalf("SweepReactions() = %d, %v; want the 5 open posts checked", checked, err)
	}
	if got := gh.takeThumbsUpReads(); !slices.Equal(got, []string{key(org, liked.Repo, 1)}) {
		t.Errorf("reactors read for %v, want only the post whose count changed", got)
	}
	p := getPost(t, c, name(liked))
	want := []v1.GitHubReaction{
		{Login: "ada", At: metav1.NewTime(time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC))},
		{Login: "grace", At: metav1.NewTime(time.Date(2026, 10, 1, 9, 1, 0, 0, time.UTC))},
	}
	if p.Status.Votes.GitHub != 2 || !slices.EqualFunc(p.Status.Votes.GitHubReactions, want, func(a, b v1.GitHubReaction) bool { return a.Login == b.Login && a.At.Equal(&b.At) }) {
		t.Errorf("votes = %+v, want 2 and %v", p.Status.Votes, want)
	}
	if p.Status.Votes.Datum != 3 || p.Status.Votes.Total != 3 {
		t.Errorf("the operator's vote fields changed: %+v", p.Status.Votes)
	}
	managers := map[string]bool{}
	for _, m := range p.ManagedFields {
		if m.Subresource == "status" {
			managers[m.Manager] = true
		}
	}
	if !managers[ReactionsFieldManager] || !managers[FieldManager] || !managers["feedback-operator"] {
		t.Errorf("status managers = %v, want sync, reactions and operator", managers)
	}
	if p := getPost(t, c, name(closed)); p.Status.Votes.GitHub != 0 {
		t.Error("the sweep read a closed post's reactions")
	}
	if p := getPost(t, c, name(planned)); p.Status.State != v1.PostStateInProgress {
		t.Errorf("planned post state = %s, want in-progress from the project", p.Status.State)
	}
	if p := getPost(t, c, name(backlog)); p.Status.State != v1.PostStateBacklog {
		t.Errorf("backlog post state = %s; only planned and picked-up posts are refreshed", p.Status.State)
	}
	gh.mu.Lock()
	projectReads := gh.projectReads
	gh.mu.Unlock()
	if len(projectReads) == 0 || !slices.Equal(projectReads[0], []string{planned.ID}) {
		t.Errorf("project items read for %v, want the planned post's issue only", projectReads)
	}
	if p := getPost(t, c, name(stale)); p.Status.Title != "Renamed" {
		t.Errorf("stale post title = %q, want it re-synced", p.Status.Title)
	}

	// Nothing changed: no reactors are read.
	rv := getPost(t, c, name(liked)).ResourceVersion
	if _, err := r.SweepReactions(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if got := gh.takeThumbsUpReads(); len(got) != 0 {
		t.Errorf("reactors read for %v with no counts changed", got)
	}
	if getPost(t, c, name(liked)).ResourceVersion != rv {
		t.Error("an unchanged post was written")
	}

	// One 👍 more on one post and one fewer on another: both are read.
	gh.setReactions(unliked, "ada")
	gh.setReactions(liked, "grace")
	if _, err := r.SweepReactions(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if got := gh.takeThumbsUpReads(); !slices.Equal(got, []string{key(org, liked.Repo, 1), key(org, unliked.Repo, 2)}) {
		t.Errorf("reactors read for %v, want both changed posts", got)
	}
	if p := getPost(t, c, name(liked)); p.Status.Votes.GitHub != 1 || len(p.Status.Votes.GitHubReactions) != 1 || p.Status.Votes.Datum != 3 {
		t.Errorf("liked votes = %+v", p.Status.Votes)
	}
	// Down to none: the fields go.
	gh.setReactions(unliked)
	if _, err := r.SweepReactions(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if p := getPost(t, c, name(unliked)); p.Status.Votes.GitHub != 0 || len(p.Status.Votes.GitHubReactions) != 0 {
		t.Errorf("unliked votes = %+v, want none", p.Status.Votes)
	}

	// An issue that's gone or closed is re-synced through SyncIssue.
	gh.mu.Lock()
	delete(gh.issues, key(org, unliked.Repo, 2))
	gh.mu.Unlock()
	backlog.State, backlog.StateReason = "closed", "not_planned"
	gh.put(backlog)
	if _, err := r.SweepReactions(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	wantGone(t, c, name(unliked))
	if p := getPost(t, c, name(backlog)); p.Status.State != v1.PostStateClosed {
		t.Errorf("closed issue's post state = %s", p.Status.State)
	}
}

// TestReactionsSweepSchedule: the 👍 sweep runs every ReactionsInterval,
// with a search sweep, and its time is recorded on the source.
func TestReactionsSweepSchedule(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s, Interval: 10 * time.Minute, ReactionsInterval: 30 * time.Minute}
	t0 := clk.now()
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)

	_, got := reconcileSource(t, r, src)
	if lr := got.Status.Sweeps.LastReactions; lr == nil || !lr.CompletedAt.Time.Equal(t0) || lr.PostsSynced != 1 {
		t.Fatalf("lastReactions = %+v, want the first sweep's", lr)
	}
	batches := func() int {
		gh.mu.Lock()
		defer gh.mu.Unlock()
		return len(gh.summaryBatches)
	}
	if batches() != 1 {
		t.Fatalf("summary reads = %d, want 1", batches())
	}
	for i := 1; i <= 6; i++ {
		clk.add(10 * time.Minute)
		res, _ := reconcileSource(t, r, src)
		if want := 1 + i/3; batches() != want {
			t.Errorf("after %v: %d 👍 sweeps, want %d", clk.now().Sub(t0), batches(), want)
		}
		if res.RequeueAfter != 10*time.Minute {
			t.Errorf("after %v: RequeueAfter = %v", clk.now().Sub(t0), res.RequeueAfter)
		}
	}
	got = getSource(t, c, src.Name)
	if lr := got.Status.Sweeps.LastReactions; !lr.CompletedAt.Time.Equal(t0.Add(time.Hour)) {
		t.Errorf("lastReactions = %+v, want an hour in", lr)
	}
	if ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady); ready == nil || !strings.Contains(ready.Message, "👍 sweep: 1 open posts checked") {
		t.Errorf("Ready = %+v", ready)
	}
}

// TestReactionsSweepRateLimited: a rate limit in the 👍 sweep waits for
// GitHub's retry time, keeping what the search sweep before it recorded.
func TestReactionsSweepRateLimited(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	syncIssue(t, s, src, is, Created)
	gh.fail[key(is.Org, is.Repo, is.Number)] = &github.RateLimitError{RetryAt: s.Now().Add(3 * time.Minute), Message: "API rate limit exceeded"}

	res, got := reconcileSource(t, r, src)
	if res.RequeueAfter < 3*time.Minute || res.RequeueAfter > 4*time.Minute {
		t.Errorf("RequeueAfter = %v, want just after GitHub's retry time", res.RequeueAfter)
	}
	ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
	if ready == nil || ready.Reason != v1.FeedbackSourceReasonRateLimited || !strings.Contains(ready.Message, "👍") {
		t.Errorf("Ready = %+v, want RateLimited by the 👍 sweep", ready)
	}
	if got.Status.LastReconcile == nil || got.Status.Sweeps.LastFull == nil || got.Status.Sweeps.LastReactions != nil {
		t.Errorf("status = %+v, want the full sweep recorded and no 👍 sweep", got.Status)
	}
}

// TestSyncReactionsOnlyToItsPost: reactions read for a post that has since
// been replaced aren't applied to the new one.
func TestSyncReactionsOnlyToItsPost(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	syncIssue(t, s, src, is, Created)
	old := getPost(t, c, v1.PostName(is.Org, is.Repo, is.Number))
	gh.setReactions(is, "ada")

	// The operator writes the post after the sweep read it: the reactions
	// still land, on the same post.
	applyOperatorVotes(t, c, old.Name, 2)
	if res, err := s.SyncReactions(context.Background(), src, old); err != nil || res != Updated {
		t.Fatalf("SyncReactions() on a post that changed since = %s, %v; want updated", res, err)
	}
	if p := getPost(t, c, old.Name); p.Status.Votes.GitHub != 1 || p.Status.Votes.Datum != 2 {
		t.Errorf("votes = %+v, want the reaction and the operator's count", p.Status.Votes)
	}
	gh.setReactions(is, "ada", "grace")

	if err := c.Delete(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	if res, err := s.SyncReactions(context.Background(), src, old); err != nil || res != Skipped {
		t.Fatalf("SyncReactions() on a deleted post = %s, %v; want skipped", res, err)
	}
	wantGone(t, c, old.Name)

	syncIssue(t, s, src, is, Created)
	if res, err := s.SyncReactions(context.Background(), src, old); err != nil || res != Skipped {
		t.Fatalf("SyncReactions() on a replaced post = %s, %v; want skipped", res, err)
	}
	if p := getPost(t, c, old.Name); p.Status.Votes.GitHub != 0 {
		t.Errorf("the new post got the old one's reactions: %+v", p.Status.Votes)
	}
}

// TestReactionsSkipStalePosts: the 👍 sweep reads no reactors for a post
// whose issue isn't public any more, nor for one whose re-sync failed,
// since their logins would go on a post everyone can read.
func TestReactionsSkipStalePosts(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	private := sweepIssue(t, src, "enhancements", 1)
	stale := sweepIssue(t, src, "enhancements", 2)
	for _, is := range []*github.Issue{private, stale} {
		gh.put(is)
		syncIssue(t, s, src, is, Created)
	}
	// The repository goes private, and the other issue changes while
	// GitHub is failing reads of it, so its re-sync fails.
	private.Visibility = "private"
	stale.Title, stale.UpdatedAt = "Renamed", stale.UpdatedAt.Add(time.Minute)
	for _, is := range []*github.Issue{private, stale} {
		gh.put(is)
		gh.setReactions(is, "ada")
	}
	gh.failIssue = map[string]error{key(stale.Org, stale.Repo, stale.Number): errors.New("GitHub is down")}

	_, err := r.SweepReactions(context.Background(), src)
	if _, ok := errors.AsType[*ItemsFailedError](err); !ok {
		t.Fatalf("SweepReactions() = %v, want the failed re-sync", err)
	}
	if got := gh.takeThumbsUpReads(); len(got) != 0 {
		t.Errorf("reactors read for %v, want none", got)
	}
	var gone v1.Post
	if err := c.Get(context.Background(), client.ObjectKey{Name: v1.PostName(private.Org, private.Repo, private.Number)}, &gone); !apierrors.IsNotFound(err) {
		t.Errorf("private post: %v, want it removed", err)
	}
	if v := getPost(t, c, v1.PostName(stale.Org, stale.Repo, stale.Number)).Status.Votes; v.GitHub != 0 || len(v.GitHubReactions) != 0 {
		t.Errorf("votes = %+v, want none until the post re-syncs", v)
	}

	// Once it re-syncs, its reactors are read.
	gh.failIssue = nil
	if _, err := r.SweepReactions(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if got := gh.takeThumbsUpReads(); !slices.Equal(got, []string{key(stale.Org, stale.Repo, stale.Number)}) {
		t.Errorf("reactors read for %v, want the re-synced post's", got)
	}
}

// TestReactionsSweepRetriesAlone: a 👍 sweep that failed is retried on its
// own, without bringing a search forward each time.
func TestReactionsSweepRetriesAlone(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s, Interval: 10 * time.Minute, ReactionsInterval: 30 * time.Minute, Retry: time.Minute}
	gh.put(sweepIssue(t, src, "enhancements", 1))
	reconcileSource(t, r, src)

	clk.add(30 * time.Minute)
	gh.summaryErr = errors.New("GitHub is down")
	res, got := reconcileSource(t, r, src)
	if res.RequeueAfter != time.Minute {
		t.Fatalf("after a failed 👍 sweep: RequeueAfter = %v, want the retry", res.RequeueAfter)
	}
	searches, last := gh.searches, got.Status.LastReconcile
	for i := 1; i <= 3; i++ {
		clk.add(time.Minute)
		if i == 3 {
			gh.summaryErr = nil
		}
		res, got = reconcileSource(t, r, src)
		if gh.searches != searches || !got.Status.LastReconcile.CompletedAt.Equal(&last.CompletedAt) {
			t.Errorf("retry %d searched: %d searches, want %d", i, gh.searches, searches)
		}
	}
	if lr := got.Status.Sweeps.LastReactions; lr == nil || !lr.CompletedAt.Time.Equal(clk.now()) {
		t.Errorf("lastReactions = %+v, want the retry that worked", lr)
	}
	if res.RequeueAfter != 7*time.Minute {
		t.Errorf("RequeueAfter = %v, want the next search sweep", res.RequeueAfter)
	}
	ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.Message != "👍 sweep: 1 open posts checked" {
		t.Errorf("Ready = %+v", ready)
	}
}
