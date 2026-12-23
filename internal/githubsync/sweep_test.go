package githubsync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"go.miloapis.com/feedback/internal/ghwebhook"
	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// sweepSource creates a FeedbackSource for an org unique to the test, so the
// sweep's look at every post of the org sees only this test's posts.
func sweepSource(t *testing.T, c client.Client) *v1.FeedbackSource {
	t.Helper()
	org := uniq(t)
	src := testSource()
	src.Name = org
	src.Spec.GitHub.Org = org
	src.Spec.GitHub.Project.Owner = org
	if err := c.Create(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	return src
}

func sweepIssue(t *testing.T, src *v1.FeedbackSource, repo string, n int32) *github.Issue {
	is := testIssue(t, n)
	is.Org, is.Repo = src.Spec.GitHub.Org, repo
	is.ID = key(is.Org, repo, n)
	is.ProjectItems = []github.ProjectItem{{Owner: src.Spec.GitHub.Org, Number: 22, Status: "Planning"}}
	return is
}

func reconcileSource(t *testing.T, r *SourceReconciler, src *v1.FeedbackSource) (ctrl.Result, *v1.FeedbackSource) {
	t.Helper()
	ctx := context.Background()
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: src.Name}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var got v1.FeedbackSource
	if err := r.Client.Get(ctx, types.NamespacedName{Name: src.Name}, &got); err != nil {
		t.Fatal(err)
	}
	return res, &got
}

// sweepNow reconciles the source with a full sweep due, as RequestSweep
// asks for one. A plain reconcile right after a sweep has nothing due.
func sweepNow(t *testing.T, r *SourceReconciler, src *v1.FeedbackSource) (ctrl.Result, *v1.FeedbackSource) {
	t.Helper()
	r.request(src.Name)
	return reconcileSource(t, r, src)
}

func TestSweep(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s, Interval: 7 * time.Minute}
	reset := time.Date(2026, 10, 8, 13, 0, 0, 0, time.UTC)
	gh.rate = &github.RateLimit{Limit: 5000, Remaining: 4710, ResetAt: reset}

	matching := sweepIssue(t, src, "enhancements", 1)
	excludedRepo := sweepIssue(t, src, "infra", 2)
	notMatching := sweepIssue(t, src, "enhancements", 3)
	notMatching.IssueType, notMatching.Labels = "Task", nil
	unindexed := sweepIssue(t, src, "enhancements", 4)
	deleted := sweepIssue(t, src, "enhancements", 5)
	stopsMatching := sweepIssue(t, src, "enhancements", 6)
	for _, is := range []*github.Issue{matching, excludedRepo, notMatching, unindexed, deleted, stopsMatching} {
		gh.put(is)
	}
	// Posts from before: one whose issue search no longer returns but still
	// matches, one whose issue was deleted, one whose issue stopped matching.
	for _, is := range []*github.Issue{unindexed, deleted, stopsMatching} {
		syncIssue(t, s, src, is, Created)
	}
	gh.unindexed[key(unindexed.Org, unindexed.Repo, unindexed.Number)] = true
	gh.mu.Lock()
	delete(gh.issues, key(deleted.Org, deleted.Repo, deleted.Number))
	gh.mu.Unlock()
	stopsMatching.Labels = append(stopsMatching.Labels, "feedback:hide")
	gh.put(stopsMatching)
	// Another org's post with a name that starts the same way.
	other := &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: src.Spec.GitHub.Org + "-other.enhancements.1"}}
	if err := c.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}

	res, got := reconcileSource(t, r, src)
	if res.RequeueAfter != 7*time.Minute {
		t.Errorf("RequeueAfter = %v, want the interval", res.RequeueAfter)
	}
	if gh.searches != 2 {
		t.Errorf("searches = %d, want one for issue types and one for labels", gh.searches)
	}
	name := func(is *github.Issue) string { return v1.PostName(is.Org, is.Repo, is.Number) }
	if p := getPost(t, c, name(matching)); p.Status.State != v1.PostStatePlanning {
		t.Errorf("matching post state = %s", p.Status.State)
	}
	getPost(t, c, name(unindexed))
	getPost(t, c, other.Name)
	wantGone(t, c, name(excludedRepo))
	wantGone(t, c, name(notMatching))
	wantGone(t, c, name(deleted))
	wantGone(t, c, name(stopsMatching))

	ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != v1.FeedbackSourceReasonSynced || ready.ObservedGeneration != got.Generation {
		t.Errorf("Ready = %+v", ready)
	}
	if lr := got.Status.LastReconcile; lr == nil || lr.PostsSynced != 2 || lr.CompletedAt.IsZero() {
		t.Errorf("lastReconcile = %+v, want 2 posts synced", lr)
	}
	if rl := got.Status.RateLimit; rl == nil || rl.Remaining != 4710 || !rl.ResetAt.Time.Equal(reset) {
		t.Errorf("rateLimit = %+v", rl)
	}
	for _, m := range got.ManagedFields {
		if m.Subresource == "status" && m.Manager != FieldManager {
			t.Errorf("status written by %q", m.Manager)
		}
	}

	// The search fails next time: Ready goes False, the posts and the last
	// good reconcile stay.
	gh.searchErr = errors.New("GitHub GraphQL: 502 Bad Gateway")
	r.Retry = 45 * time.Second
	res, got = sweepNow(t, r, src)
	if res.RequeueAfter != 45*time.Second {
		t.Errorf("RequeueAfter = %v, want the retry", res.RequeueAfter)
	}
	ready = meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != v1.FeedbackSourceReasonSyncFailed || !strings.Contains(ready.Message, "502") {
		t.Errorf("Ready after a failed search = %+v", ready)
	}
	if lr := got.Status.LastReconcile; lr == nil || lr.PostsSynced != 2 {
		t.Errorf("lastReconcile after a failed search = %+v, want the last good one", lr)
	}
	getPost(t, c, name(matching))
	getPost(t, c, name(unindexed))
}

// TestSweepKeepsPostsOnErrors: a post search didn't return is only deleted
// when GitHub says its issue is gone, never because a read failed.
func TestSweepKeepsPostsOnErrors(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s, Interval: 7 * time.Minute, Retry: 45 * time.Second}
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	syncIssue(t, s, src, is, Created)

	k := key(is.Org, is.Repo, is.Number)
	gh.unindexed[k] = true
	gh.fail[k] = errors.New("GitHub GraphQL: 502 Bad Gateway")
	res, got := reconcileSource(t, r, src)
	getPost(t, c, v1.PostName(is.Org, is.Repo, is.Number))
	ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
	if ready == nil || ready.Reason != v1.FeedbackSourceReasonSyncFailed {
		t.Errorf("Ready = %+v, want SyncFailed", ready)
	}
	// One issue failing waits for the next sweep, rather than sweeping the
	// whole source again in a minute.
	if res.RequeueAfter != 7*time.Minute {
		t.Errorf("RequeueAfter = %v, want the interval", res.RequeueAfter)
	}
}

// TestSweepRetriesOnlyTheStatus: when a finished sweep's status can't be
// written, the retry writes it without sweeping again.
func TestSweepRetriesOnlyTheStatus(t *testing.T) {
	c := milo(t)
	wc, err := client.NewWithWatch(envCfg.Config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	failNext := true
	flaky := interceptor.NewClient(wc, interceptor.Funcs{
		SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
			if failNext {
				failNext = false
				return errors.New("the API server is unhappy")
			}
			return c.SubResource(sub).Apply(ctx, obj, opts...)
		},
	})
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: flaky, Syncer: s, Interval: 7 * time.Minute, Retry: 45 * time.Second}
	gh.put(sweepIssue(t, src, "enhancements", 1))

	res, got := reconcileSource(t, r, src)
	if res.RequeueAfter != 45*time.Second || got.Status.LastReconcile != nil {
		t.Fatalf("after a failed status write: RequeueAfter = %v, lastReconcile %+v; want a retry and no status", res.RequeueAfter, got.Status.LastReconcile)
	}
	searches := gh.searches
	res, got = reconcileSource(t, r, src)
	if gh.searches != searches {
		t.Error("the retry swept again")
	}
	if lr := got.Status.LastReconcile; lr == nil || lr.PostsSynced != 1 {
		t.Errorf("lastReconcile = %+v, want the finished sweep's", lr)
	}
	if res.RequeueAfter != 7*time.Minute {
		t.Errorf("RequeueAfter = %v, want the rest of the interval", res.RequeueAfter)
	}
}

func dropSearchLabel(t *testing.T, c client.Client, name string) {
	t.Helper()
	p := getPost(t, c, name)
	delete(p.Labels, v1.SearchTenantLabel)
	if err := c.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if _, ok := getPost(t, c, name).Labels[v1.SearchTenantLabel]; ok {
		t.Fatalf("post %s still has the search label", name)
	}
}

// TestSweepLeavesMergedPosts: a transferred issue's old post isn't re-read
// on every sweep or counted as synced.
func TestSweepLeavesMergedPosts(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	syncIssue(t, s, src, is, Created)

	moved := *is
	moved.Number, moved.ID = 2, key(is.Org, is.Repo, 2)
	gh.put(&moved)
	old := key(is.Org, is.Repo, is.Number)
	gh.mu.Lock()
	gh.issues[old] = &moved
	gh.mu.Unlock()
	syncIssue(t, s, src, is, Moved)
	dropSearchLabel(t, c, v1.PostName(is.Org, is.Repo, is.Number))

	gh.fail[old] = errors.New("re-read the merged post")
	_, got := reconcileSource(t, r, src)
	ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %+v, want True", ready)
	}
	if lr := got.Status.LastReconcile; lr == nil || lr.PostsSynced != 1 {
		t.Errorf("lastReconcile = %+v, want only the new post counted", lr)
	}
	if p := getPost(t, c, v1.PostName(is.Org, is.Repo, is.Number)); p.Status.MergedInto == "" {
		t.Error("the old post is no longer merged")
	} else if p.Labels[v1.SearchTenantLabel] != "platform" || p.Labels[v1.LabelState] != "closed" || p.Status.Title != is.Title {
		t.Errorf("the old post has labels %v and title %q, want the search label added and the rest kept", p.Labels, p.Status.Title)
	}

	// The new location stops matching, so its post goes. The old post would
	// point at nothing; it's re-read and deleted too.
	delete(gh.fail, old)
	gone := moved
	gone.Labels, gone.IssueType = nil, ""
	gh.put(&gone)
	gh.mu.Lock()
	gh.issues[old] = &gone
	gh.mu.Unlock()
	_, got = sweepNow(t, r, src)
	wantGone(t, c, v1.PostName(moved.Org, moved.Repo, moved.Number))
	wantGone(t, c, v1.PostName(is.Org, is.Repo, is.Number))
	if ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady); ready == nil || ready.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %+v, want True", ready)
	}
}

// TestSweepStatusStuck: a status write that keeps
// failing past the next sweep's due time sweeps again, and is always
// requeued.
func TestSweepStatusStuck(t *testing.T) {
	c := milo(t)
	wc, err := client.NewWithWatch(envCfg.Config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	broken := interceptor.NewClient(wc, interceptor.Funcs{
		SubResourceApply: func(context.Context, client.Client, string, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
			return errors.New("the API server is unhappy")
		},
	})
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	now := s.Now()
	s.Now = func() time.Time { return now }
	r := &SourceReconciler{Client: broken, Syncer: s, Interval: 7 * time.Minute, Retry: 45 * time.Second}

	for i, step := range []time.Duration{0, 6*time.Minute + 50*time.Second, 10 * time.Second} {
		now = now.Add(step)
		res, _ := reconcileSource(t, r, src)
		if res.RequeueAfter <= 0 {
			t.Fatalf("reconcile %d: RequeueAfter = %v; it would never run again", i, res.RequeueAfter)
		}
	}
	// The last reconcile came after the next sweep was due, so it swept:
	// a full sweep, then an incremental one with a single search.
	if gh.searches != len(SearchQueries(&src.Spec.GitHub))+1 {
		t.Errorf("searches = %d, want a full and an incremental sweep's worth", gh.searches)
	}
}

// TestSweepNoOwnerInstall: a sweep that can't find the
// project owner's installation fails before searching.
func TestSweepNoOwnerInstall(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	gh.noProjectInstallation = true
	src := sweepSource(t, c)
	src.Spec.GitHub.Project.Owner = "datum-cloud"
	if err := c.Update(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	r := &SourceReconciler{Client: c, Syncer: newSyncer(c, gh), Retry: 45 * time.Second}
	res, got := reconcileSource(t, r, src)
	if gh.searches != 0 || res.RequeueAfter != 45*time.Second {
		t.Errorf("searched %d times, RequeueAfter = %v; want no search and a retry", gh.searches, res.RequeueAfter)
	}
	ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
	if ready == nil || ready.Reason != v1.FeedbackSourceReasonSyncFailed || !strings.Contains(ready.Message, "datum-cloud") {
		t.Errorf("Ready = %+v, want SyncFailed naming datum-cloud", ready)
	}
}

// TestSweepChecksTheProjectOwner: with the project in another
// org, the owner's installation's rate limit counts too.
func TestSweepChecksTheProjectOwner(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	src.Spec.GitHub.Project.Owner = "datum-cloud"
	if err := c.Update(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	s := newSyncer(c, gh)
	gh.projectRate = &github.RateLimit{Limit: 5000, Remaining: 10, ResetAt: s.Now().Add(20 * time.Minute)}
	r := &SourceReconciler{Client: c, Syncer: s}

	res, got := reconcileSource(t, r, src)
	if gh.searches != 0 || res.RequeueAfter < 20*time.Minute || res.RequeueAfter > 21*time.Minute {
		t.Errorf("searched %d times, RequeueAfter = %v; want to wait for the owner's reset", gh.searches, res.RequeueAfter)
	}
	ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
	if ready == nil || ready.Reason != v1.FeedbackSourceReasonRateLimited || !strings.Contains(ready.Message, "datum-cloud") {
		t.Errorf("Ready = %+v, want RateLimited naming datum-cloud", ready)
	}
}

func TestSweepWaitsForTheRateLimit(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	now := s.Now()
	gh.rate = &github.RateLimit{Limit: 5000, Remaining: 20, ResetAt: now.Add(10 * time.Minute)}
	r := &SourceReconciler{Client: c, Syncer: s}

	res, got := reconcileSource(t, r, src)
	if gh.searches != 0 {
		t.Errorf("searched %d times while rate limited", gh.searches)
	}
	if res.RequeueAfter < 10*time.Minute || res.RequeueAfter > 11*time.Minute {
		t.Errorf("RequeueAfter = %v, want just after the reset", res.RequeueAfter)
	}
	ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != v1.FeedbackSourceReasonRateLimited {
		t.Errorf("Ready = %+v", ready)
	}
	if rl := got.Status.RateLimit; rl == nil || rl.Remaining != 20 {
		t.Errorf("rateLimit = %+v", rl)
	}

	// After the reset it sweeps.
	gh.rate.ResetAt = now.Add(-time.Second)
	reconcileSource(t, r, src)
	if gh.searches == 0 {
		t.Error("didn't sweep once the limit reset")
	}
}

// TestSweepBacksOffWhenRateLimited: a rate limit from search, or from
// re-reading a post's issue, stops the sweep until GitHub's retry time.
func TestSweepBacksOffWhenRateLimited(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	syncIssue(t, s, src, is, Created)

	check := func(what string) {
		t.Helper()
		res, got := reconcileSource(t, r, src)
		if res.RequeueAfter < 3*time.Minute || res.RequeueAfter > 4*time.Minute {
			t.Errorf("%s: RequeueAfter = %v, want just after GitHub's retry time", what, res.RequeueAfter)
		}
		ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
		if ready == nil || ready.Reason != v1.FeedbackSourceReasonRateLimited || !strings.Contains(ready.Message, "secondary") {
			t.Errorf("%s: Ready = %+v, want RateLimited", what, ready)
		}
		getPost(t, c, v1.PostName(is.Org, is.Repo, is.Number))
	}
	limited := &github.RateLimitError{RetryAt: s.Now().Add(3 * time.Minute), Message: "You have exceeded a secondary rate limit"}
	gh.searchErr = limited
	check("search")

	gh.searchErr = nil
	k := key(is.Org, is.Repo, is.Number)
	gh.unindexed[k] = true
	gh.fail[k] = fmt.Errorf("reading: %w", limited)
	check("re-reading a post's issue")
}

// TestSweepWithRefusedSearchResults: when GitHub refuses some search
// results, the rest are synced and the source reports the failure.
func TestSweepWithRefusedSearchResults(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	gh.searchErr = &github.IncompleteError{Missing: 1}

	_, got := reconcileSource(t, r, src)
	getPost(t, c, v1.PostName(is.Org, is.Repo, is.Number))
	ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
	if ready == nil || ready.Reason != v1.FeedbackSourceReasonSyncFailed || !strings.Contains(ready.Message, "refused") {
		t.Errorf("Ready = %+v, want SyncFailed naming the refusal", ready)
	}
}

// TestSweepKeepsRemovals removes a post through a webhook
// while a sweep that read its issue earlier is running. The sweep finishes
// last and must not recreate the post from what it read, nor do later
// sweeps while GitHub's search still returns the issue's old state.
func TestSweepKeepsRemovals(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s, Interval: 7 * time.Minute}
	h := &WebhookHandler{Client: c, Syncer: s}
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	name := v1.PostName(is.Org, is.Repo, is.Number)
	syncIssue(t, s, src, is, Created)

	public := *is
	webhook := func() {
		t.Helper()
		ev := &ghwebhook.Event{Delivery: "privatized", Name: "issues", Action: "edited", Kind: ghwebhook.KindIssue,
			Org: is.Org, Repo: is.Repo, Number: is.Number}
		if out, err := h.Handle(context.Background(), ev); err != nil || out != OutcomeSynced {
			t.Fatalf("webhook: %s, %v", out, err)
		}
	}
	var once sync.Once
	gh.afterSearch = func() {
		// After the sweep's first search returned the issue: the repository
		// is made private, search hasn't caught up, and the webhook event
		// for it removes the post.
		once.Do(func() {
			private := *is
			private.Visibility = "private"
			gh.put(&private)
			gh.mu.Lock()
			gh.lagging = map[string]github.Issue{key(is.Org, is.Repo, is.Number): public}
			gh.mu.Unlock()
			webhook()
			wantGone(t, c, name)
		})
	}
	reconcileSource(t, r, src)
	wantGone(t, c, name)

	// Later sweeps still find the issue public in search.
	sweepNow(t, r, src)
	wantGone(t, c, name)

	// Once the repository is public again, the next sweep brings it back.
	gh.put(&public)
	gh.mu.Lock()
	gh.lagging = nil
	gh.mu.Unlock()
	sweepNow(t, r, src)
	getPost(t, c, name)
}

// TestSweepInANewProcess: a new sync process, with nothing remembered,
// gets search results that still show an issue public after its
// repository was made private and its post removed. The post stays absent.
func TestSweepInANewProcess(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	name := v1.PostName(is.Org, is.Repo, is.Number)
	syncIssue(t, newSyncer(c, gh), src, is, Created)

	public := *is
	private := *is
	private.Visibility = "private"
	gh.put(&private)
	gh.lagging = map[string]github.Issue{key(is.Org, is.Repo, is.Number): public}
	syncIssue(t, newSyncer(c, gh), src, is, Deleted)

	s := newSyncer(c, gh)
	reads := gh.issueReads
	res, err := s.Sync(context.Background(), src, []*github.Issue{&public})
	if err != nil || res[0] != Skipped {
		t.Fatalf("Sync() = %v, %v; want skipped", res, err)
	}
	wantGone(t, c, name)
	if gh.issueReads != reads+1 {
		t.Errorf("read the issue %d times, want once", gh.issueReads-reads)
	}

	reconcileSource(t, &SourceReconciler{Client: c, Syncer: newSyncer(c, gh), Interval: 7 * time.Minute}, src)
	wantGone(t, c, name)
}

// TestSyncLocksEachPost holds a post's lock and checks a sync of it waits
// for it, while a sync of another post doesn't.
func TestSyncLocksEachPost(t *testing.T) {
	s := &Syncer{}
	unlock := s.lock("a")
	other := make(chan struct{})
	go func() { s.lock("b")(); close(other) }()
	select {
	case <-other:
	case <-time.After(5 * time.Second):
		t.Fatal("locking another post waited")
	}
	same := make(chan struct{})
	go func() { s.lock("a")(); close(same) }()
	select {
	case <-same:
		t.Fatal("locking the same post didn't wait")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	<-same
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.locks) != 0 {
		t.Errorf("%d locks left", len(s.locks))
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("héllo", 2); got != "h…" {
		t.Errorf("truncate split a rune: %q", got)
	}
	if got := truncate("short", 10); got != "short" {
		t.Errorf("truncate(short) = %q", got)
	}
}

// TestSourceReconcilerInAManager runs the sweep the way feedback-sync does:
// in a manager, reading posts and sources from its cache.
func TestSourceReconcilerInAManager(t *testing.T) {
	c := milo(t)
	mgr, err := ctrl.NewManager(envCfg.Config, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		// Controller names repeat with -count.
		Controller: config.Controller{SkipNameValidation: &skipNameValidation},
	})
	if err != nil {
		t.Fatal(err)
	}
	gh := newFakeGitHub()
	r := &SourceReconciler{
		Client:   mgr.GetClient(),
		Syncer:   &Syncer{Client: mgr.GetClient(), GitHub: gh},
		Interval: time.Hour,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = mgr.Start(ctx) }()

	src := testSource()
	src.Name = uniq(t)
	src.Spec.GitHub.Org, src.Spec.GitHub.Project.Owner = src.Name, src.Name
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	if err := c.Create(ctx, src); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the source is swept", func() error {
		var got v1.FeedbackSource
		if err := c.Get(ctx, types.NamespacedName{Name: src.Name}, &got); err != nil {
			return err
		}
		if !meta.IsStatusConditionTrue(got.Status.Conditions, v1.FeedbackSourceConditionReady) {
			return errors.New("not Ready yet")
		}
		return nil
	})
	name := v1.PostName(is.Org, is.Repo, is.Number)
	rv := getPost(t, c, name).ResourceVersion

	// A webhook about the whole repository asks for a sweep now.
	searches := func() int {
		gh.mu.Lock()
		defer gh.mu.Unlock()
		return gh.searches
	}
	before := searches()
	if err := r.RequestSweep(ctx, src.Name); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a requested sweep", func() error {
		if searches() == before {
			return errors.New("not swept yet")
		}
		return nil
	})

	// A spec change sweeps again straight away. Nothing about the issue
	// changed, so its post isn't written.
	update := func(change func(*v1.FeedbackSource)) {
		t.Helper()
		var got v1.FeedbackSource
		if err := c.Get(ctx, types.NamespacedName{Name: src.Name}, &got); err != nil {
			t.Fatal(err)
		}
		change(&got)
		if err := c.Update(ctx, &got); err != nil {
			t.Fatal(err)
		}
	}
	update(func(s *v1.FeedbackSource) { s.Spec.CategoryMapping["Docs"] = "docs" })
	// The status is written last, with the generation the sweep saw.
	eventually(t, "a second sweep", func() error {
		var got v1.FeedbackSource
		if err := c.Get(ctx, types.NamespacedName{Name: src.Name}, &got); err != nil {
			return err
		}
		if ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady); ready == nil || ready.ObservedGeneration != got.Generation {
			return errors.New("not swept again yet")
		}
		return nil
	})
	if got := getPost(t, c, name).ResourceVersion; got != rv {
		t.Errorf("a second sweep of an unchanged issue wrote its post: %s -> %s", rv, got)
	}

	// A resync request runs a full sweep, once.
	before = searches()
	update(func(s *v1.FeedbackSource) {
		s.Annotations = map[string]string{v1.AnnotationResyncRequestedAt: "2026-10-08T12:00:00Z"}
	})
	eventually(t, "a resync", func() error {
		var got v1.FeedbackSource
		if err := c.Get(ctx, types.NamespacedName{Name: src.Name}, &got); err != nil {
			return err
		}
		if sw := got.Status.Sweeps; sw == nil || sw.ResyncRequestedAt != "2026-10-08T12:00:00Z" {
			return errors.New("not resynced yet")
		}
		return nil
	})
	if searches() == before {
		t.Error("the resync didn't search")
	}

	// The issue's repository is now excluded, so its post goes.
	update(func(s *v1.FeedbackSource) { s.Spec.GitHub.Repositories.Exclude = []string{"enhancements"} })
	eventually(t, "the excluded repository's post is deleted", func() error {
		var p v1.Post
		err := c.Get(ctx, types.NamespacedName{Name: v1.PostName(is.Org, is.Repo, is.Number)}, &p)
		if err == nil {
			return errors.New("post still there")
		}
		return client.IgnoreNotFound(err)
	})
}

var skipNameValidation = true

func eventually(t *testing.T, what string, check func() error) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// replaceSource deletes src and creates it again under the same name, and
// returns the new one.
func replaceSource(t *testing.T, c client.Client, src *v1.FeedbackSource) *v1.FeedbackSource {
	t.Helper()
	ctx := context.Background()
	if err := c.Delete(ctx, src); err != nil {
		t.Fatal(err)
	}
	again := &v1.FeedbackSource{ObjectMeta: metav1.ObjectMeta{Name: src.Name}, Spec: src.Spec}
	if err := c.Create(ctx, again); err != nil {
		t.Fatal(err)
	}
	if again.UID == src.UID {
		t.Fatal("the source wasn't replaced")
	}
	return again
}

// TestSourceStatusPinned: a source deleted and created again
// under the same name never gets the status of a sweep of the old one.
func TestSourceStatusPinned(t *testing.T) {
	ctx := context.Background()

	t.Run("sweep", func(t *testing.T) {
		c := milo(t)
		gh := newFakeGitHub()
		r := &SourceReconciler{Client: c, Syncer: newSyncer(c, gh)}
		old := getSource(t, c, sweepSource(t, c).Name)
		replaceSource(t, c, old)

		st := statusOf(old)
		st.LastReconcile = &v1.ReconcileStatus{CompletedAt: metav1.NewTime(time.Now().UTC().Truncate(time.Second)), PostsSynced: 3}
		st.setReady(old, metav1.ConditionTrue, v1.FeedbackSourceReasonSynced, "3 posts synced")
		if err := r.writeStatus(ctx, old, st); err != nil {
			t.Fatalf("writeStatus(): %v", err)
		}
		if got := getSource(t, c, old.Name); got.Status.LastReconcile != nil || len(got.Status.Conditions) > 0 {
			t.Errorf("the new source has the old one's status: %+v", got.Status)
		}
	})

	// A sweep's status that couldn't be written isn't written to a source
	// created under the same name since.
	t.Run("unwritten", func(t *testing.T) {
		c := milo(t)
		wc, err := client.NewWithWatch(envCfg.Config, client.Options{Scheme: scheme})
		if err != nil {
			t.Fatal(err)
		}
		failNext := true
		flaky := interceptor.NewClient(wc, interceptor.Funcs{
			SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				if failNext {
					failNext = false
					return errors.New("the API server is unhappy")
				}
				return c.SubResource(sub).Apply(ctx, obj, opts...)
			},
		})
		gh := newFakeGitHub()
		src := sweepSource(t, c)
		r := &SourceReconciler{Client: flaky, Syncer: newSyncer(c, gh), Interval: 7 * time.Minute, Retry: 45 * time.Second}
		gh.put(sweepIssue(t, src, "enhancements", 1))
		if _, got := reconcileSource(t, r, src); got.Status.LastReconcile != nil {
			t.Fatal("the first status write didn't fail")
		}

		replaceSource(t, c, getSource(t, c, src.Name))
		gh.put(sweepIssue(t, src, "enhancements", 2))
		searches := gh.searches
		_, got := reconcileSource(t, r, src)
		if gh.searches == searches {
			t.Error("the new source wasn't swept")
		}
		if lr := got.Status.LastReconcile; lr == nil || lr.PostsSynced != 2 {
			t.Errorf("lastReconcile = %+v, want the new source's sweep", lr)
		}
	})

	t.Run("webhook", func(t *testing.T) {
		c := milo(t)
		h, _ := newWebhookHandler(c, newFakeGitHub())
		old := getSource(t, c, sweepSource(t, c).Name)
		replaceSource(t, c, old)
		h.markWebhook(ctx, old)
		if got := getSource(t, c, old.Name); got.Status.LastWebhookAt != nil {
			t.Errorf("the new source has the old one's lastWebhookAt %v", got.Status.LastWebhookAt)
		}
	})
}

// TestSweepSearchesAgainAfterRefusals: when GitHub leaves issues out of an
// incremental search, the next one searches the same window again.
func TestSweepSearchesAgainAfterRefusals(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s, Interval: 10 * time.Minute, ReactionsInterval: time.Hour}
	gh.put(sweepIssue(t, src, "enhancements", 1))
	_, got := reconcileSource(t, r, src)
	first := got.Status.Sweeps.UpdatedSince.Time

	clk.add(10 * time.Minute)
	gh.searchErr = &github.IncompleteError{Missing: 1}
	_, got = reconcileSource(t, r, src)
	if us := got.Status.Sweeps.UpdatedSince.Time; !us.Equal(first) {
		t.Errorf("after a refused search: updatedSince = %v, want it held at %v", us, first)
	}

	clk.add(10 * time.Minute)
	gh.searchErr = nil
	_, got = reconcileSource(t, r, src)
	if us := got.Status.Sweeps.UpdatedSince.Time; !us.Equal(clk.now()) {
		t.Errorf("after a complete search: updatedSince = %v, want %v", us, clk.now())
	}
	q := gh.queries[len(gh.queries)-1]
	if want := "updated:>=" + first.Add(-r.overlap()).UTC().Format("2006-01-02T15:04:05"); !strings.Contains(q, want) {
		t.Errorf("query %q, want it to search from %s", q, want)
	}
}

// TestSweepRetriesUnreadPosts: an issue that no longer matches, whose post
// couldn't be read, is retried by the next incremental sweep.
func TestSweepRetriesUnreadPosts(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	syncIssue(t, s, src, is, Created)
	name := v1.PostName(is.Org, is.Repo, is.Number)
	wc, err := client.NewWithWatch(envCfg.Config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	s.Reader = interceptor.NewClient(wc, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == name {
				return errors.New("the API server is unhappy")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	r := &SourceReconciler{Client: c, Syncer: s}
	is.Labels, is.IssueType, is.UpdatedAt = nil, "", is.UpdatedAt.Add(time.Minute)
	gh.put(is)

	_, err = r.SweepUpdated(context.Background(), src, is.UpdatedAt.Add(-time.Hour), nil)
	failed, ok := errors.AsType[*ItemsFailedError](err)
	if !ok || !slices.Contains(failed.Retry, v1.RetryIssue{Repository: is.Repo, Number: is.Number}) {
		t.Errorf("SweepUpdated() = %v, want the issue on the retry list", err)
	}
}
