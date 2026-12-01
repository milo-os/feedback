package githubsync

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// clock is a syncer's time, moved by the test.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func clockedSyncer(c client.Client, gh GitHub) (*Syncer, *clock) {
	s := newSyncer(c, gh)
	clk := &clock{t: s.Now()}
	s.Now = clk.now
	return s, clk
}

// queriesSince returns the search queries made since the first n.
func (f *fakeGitHub) queriesSince(n int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.queries[n:]...)
}

func (f *fakeGitHub) queryCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries)
}

func isFullSweep(qs []string) bool {
	if len(qs) == 0 {
		return false
	}
	for _, q := range qs {
		if strings.Contains(q, "updated:") {
			return false
		}
	}
	return true
}

// TestIncrementalSweep: after a full sweep, the next sweep searches only
// for issues updated since it started, less the overlap, across the whole
// org, and syncs what it finds without re-reading the posts it didn't.
func TestIncrementalSweep(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s, Interval: 10 * time.Minute, Overlap: 5 * time.Minute}
	t0 := clk.now()

	updated := sweepIssue(t, src, "enhancements", 1)
	stops := sweepIssue(t, src, "enhancements", 2)
	untouched := sweepIssue(t, src, "enhancements", 3)
	gone := sweepIssue(t, src, "enhancements", 4)
	for _, is := range []*github.Issue{updated, stops, untouched, gone} {
		is.UpdatedAt = t0.Add(-time.Hour)
		gh.put(is)
	}
	res, got := reconcileSource(t, r, src)
	if !isFullSweep(gh.queriesSince(0)) {
		t.Fatalf("first sweep queries = %q, want a full sweep", gh.queriesSince(0))
	}
	sw := got.Status.Sweeps
	if sw == nil || sw.UpdatedSince == nil || !sw.UpdatedSince.Time.Equal(t0) || sw.LastFull == nil || sw.FullGeneration != got.Generation {
		t.Fatalf("sweeps after a full sweep = %+v, want updatedSince %s and lastFull", sw, t0)
	}
	if res.RequeueAfter != 10*time.Minute {
		t.Errorf("RequeueAfter = %v, want the incremental interval", res.RequeueAfter)
	}

	// Before the interval nothing is due.
	clk.add(5 * time.Minute)
	n := gh.queryCount()
	res, _ = reconcileSource(t, r, src)
	if gh.queryCount() != n || res.RequeueAfter != 5*time.Minute {
		t.Fatalf("reconcile before the interval: %d searches, RequeueAfter %v; want none and the rest of the interval", gh.queryCount()-n, res.RequeueAfter)
	}

	// While webhooks are off: one issue is renamed, one loses its label,
	// one is new, and one is deleted. One is renamed with an update time
	// in the overlap, as a change GitHub's index hadn't caught up with.
	clk.add(5 * time.Minute)
	updated.Title, updated.UpdatedAt = "Renamed", t0.Add(3*time.Minute)
	stops.Labels, stops.IssueType, stops.UpdatedAt = nil, "Task", t0.Add(4*time.Minute)
	lagged := sweepIssue(t, src, "enhancements", 5)
	lagged.UpdatedAt = t0.Add(-4 * time.Minute)
	created := sweepIssue(t, src, "enhancements", 6)
	created.UpdatedAt = t0.Add(6 * time.Minute)
	// A change too old for the window isn't searched for.
	untouched.Title = "Renamed without an update"
	for _, is := range []*github.Issue{updated, stops, lagged, created, untouched} {
		gh.put(is)
	}
	gh.mu.Lock()
	delete(gh.issues, key(gone.Org, gone.Repo, gone.Number))
	gh.mu.Unlock()

	n = gh.queryCount()
	_, got = reconcileSource(t, r, src)
	qs := gh.queriesSince(n)
	if len(qs) != 1 || !strings.Contains(qs[0], "updated:>=2026-10-08T11:55:00+00:00") || strings.Contains(qs[0], "label:") || strings.Contains(qs[0], "type:") {
		t.Fatalf("incremental queries = %q, want one org-wide search from the last sweep's start less the overlap", qs)
	}
	name := func(is *github.Issue) string { return v1.PostName(is.Org, is.Repo, is.Number) }
	if p := getPost(t, c, name(updated)); p.Status.Title != "Renamed" {
		t.Errorf("updated post title = %q", p.Status.Title)
	}
	getPost(t, c, name(lagged))
	getPost(t, c, name(created))
	wantGone(t, c, name(stops))
	if p := getPost(t, c, name(untouched)); p.Status.Title == "Renamed without an update" {
		t.Error("an issue outside the window was synced")
	}
	// Removing posts whose issue search no longer returns waits for the
	// full sweep.
	getPost(t, c, name(gone))
	sw = got.Status.Sweeps
	if !sw.UpdatedSince.Time.Equal(t0.Add(10*time.Minute)) || !sw.LastFull.CompletedAt.Time.Equal(t0) {
		t.Errorf("sweeps = %+v, want updatedSince moved on and lastFull kept", sw)
	}
	if lr := got.Status.LastReconcile; lr == nil || lr.PostsSynced != 3 || !lr.CompletedAt.Time.Equal(t0.Add(10*time.Minute)) {
		t.Errorf("lastReconcile = %+v, want 3 posts from the window", lr)
	}
	if ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady); ready == nil || ready.Status != metav1.ConditionTrue || !strings.Contains(ready.Message, "Incremental") {
		t.Errorf("Ready = %+v", ready)
	}

	// A new issue that fails to sync keeps the window where it was, so the
	// next sweep finds it again.
	clk.add(10 * time.Minute)
	failing := sweepIssue(t, src, "enhancements", 7)
	failing.UpdatedAt = t0.Add(15 * time.Minute)
	gh.put(failing)
	gh.fail[key(failing.Org, failing.Repo, failing.Number)] = errors.New("GitHub GraphQL: 502 Bad Gateway")
	_, got = reconcileSource(t, r, src)
	if !got.Status.Sweeps.UpdatedSince.Time.Equal(t0.Add(10 * time.Minute)) {
		t.Errorf("updatedSince = %s after a failure, want it kept", got.Status.Sweeps.UpdatedSince)
	}
	if ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady); ready == nil || ready.Reason != v1.FeedbackSourceReasonSyncFailed {
		t.Errorf("Ready = %+v, want SyncFailed", ready)
	}
	clk.add(10 * time.Minute)
	delete(gh.fail, key(failing.Org, failing.Repo, failing.Number))
	n = gh.queryCount()
	_, got = reconcileSource(t, r, src)
	if qs := gh.queriesSince(n); len(qs) != 1 || !strings.Contains(qs[0], "updated:>=2026-10-08T12:05:00+00:00") {
		t.Errorf("queries after a failure = %q, want the same window start", qs)
	}
	getPost(t, c, name(failing))
	if !got.Status.Sweeps.UpdatedSince.Time.Equal(t0.Add(30 * time.Minute)) {
		t.Errorf("updatedSince = %s, want it moved on", got.Status.Sweeps.UpdatedSince)
	}
}

// TestUpdatedQuery: an incremental search covers the whole org, minus
// excluded repositories, from a time with an explicit offset.
func TestUpdatedQuery(t *testing.T) {
	src := testSource().Spec.GitHub
	src.Repositories.Exclude = []string{"infra", "staff-*"}
	got := UpdatedQuery(&src, time.Date(2026, 10, 8, 12, 0, 0, 0, time.FixedZone("CEST", 2*3600)))
	want := "org:datum-cloud is:issue is:public -repo:datum-cloud/infra updated:>=2026-10-08T10:00:00+00:00"
	if got != want {
		t.Errorf("UpdatedQuery() = %q, want %q", got, want)
	}
}

// TestNightlyFullSweep: posts whose issue search no longer returns are
// removed by the full sweep, which runs a day after the last one, or as
// soon as the spec changes.
func TestNightlyFullSweep(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s, Interval: 10 * time.Minute, FullInterval: 24 * time.Hour}
	t0 := clk.now()

	kept := sweepIssue(t, src, "enhancements", 1)
	// A closed issue: the 👍 sweep re-reads open posts' issues every half
	// hour, so only a full sweep finds a closed one gone.
	gone := sweepIssue(t, src, "enhancements", 2)
	gone.State, gone.StateReason = "closed", "completed"
	for _, is := range []*github.Issue{kept, gone} {
		gh.put(is)
	}
	reconcileSource(t, r, src)
	gh.mu.Lock()
	delete(gh.issues, key(gone.Org, gone.Repo, gone.Number))
	gh.mu.Unlock()

	// Incremental sweeps all day leave the post.
	for range 6 * 24 {
		clk.add(10 * time.Minute)
		n := gh.queryCount()
		res, _ := reconcileSource(t, r, src)
		if clk.now().Before(t0.Add(24 * time.Hour)) {
			if isFullSweep(gh.queriesSince(n)) {
				t.Fatalf("full sweep at %s, before a day had passed", clk.now())
			}
			getPost(t, c, v1.PostName(gone.Org, gone.Repo, gone.Number))
		}
		if res.RequeueAfter > 10*time.Minute {
			t.Fatalf("RequeueAfter = %v, want at most the interval", res.RequeueAfter)
		}
	}
	// The last of them came a day after the first full sweep, and was one.
	wantGone(t, c, v1.PostName(gone.Org, gone.Repo, gone.Number))
	getPost(t, c, v1.PostName(kept.Org, kept.Repo, kept.Number))
	got := getSource(t, c, src.Name)
	if lf := got.Status.Sweeps.LastFull; lf == nil || !lf.CompletedAt.Time.Equal(t0.Add(24*time.Hour)) || lf.PostsSynced != 1 {
		t.Errorf("lastFull = %+v, want the second full sweep", lf)
	}

	// A spec change runs a full sweep straight away.
	got.Spec.CategoryMapping["Docs"] = "docs"
	if err := c.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	clk.add(time.Minute)
	n := gh.queryCount()
	reconcileSource(t, r, src)
	if qs := gh.queriesSince(n); !isFullSweep(qs) {
		t.Errorf("queries after a spec change = %q, want a full sweep", qs)
	}
	if got := getSource(t, c, src.Name); got.Status.Sweeps.FullGeneration != got.Generation {
		t.Errorf("fullGeneration = %d, want %d", got.Status.Sweeps.FullGeneration, got.Generation)
	}
}

// TestResyncAnnotation: each new value of the resync-requested-at
// annotation runs one full sweep.
func TestResyncAnnotation(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s, Interval: 10 * time.Minute, Retry: 45 * time.Second}
	gh.put(sweepIssue(t, src, "enhancements", 1))
	reconcileSource(t, r, src)

	annotate := func(v string) {
		t.Helper()
		got := getSource(t, c, src.Name)
		if got.Annotations == nil {
			got.Annotations = map[string]string{}
		}
		got.Annotations[v1.AnnotationResyncRequestedAt] = v
		if err := c.Update(context.Background(), got); err != nil {
			t.Fatal(err)
		}
	}
	annotate("2026-10-08T12:01:00Z")
	clk.add(time.Minute)
	n := gh.queryCount()
	res, got := reconcileSource(t, r, src)
	if qs := gh.queriesSince(n); !isFullSweep(qs) {
		t.Fatalf("queries after a resync request = %q, want a full sweep", qs)
	}
	if got.Status.Sweeps.ResyncRequestedAt != "2026-10-08T12:01:00Z" {
		t.Errorf("resyncRequestedAt = %q", got.Status.Sweeps.ResyncRequestedAt)
	}
	if res.RequeueAfter != 10*time.Minute {
		t.Errorf("RequeueAfter = %v, want the interval", res.RequeueAfter)
	}

	// Once handled, it doesn't run again: the next sweep is incremental.
	clk.add(time.Minute)
	n = gh.queryCount()
	reconcileSource(t, r, src)
	if gh.queryCount() != n {
		t.Error("swept again for the same resync request")
	}
	clk.add(10 * time.Minute)
	reconcileSource(t, r, src)
	if qs := gh.queriesSince(n); len(qs) != 1 || isFullSweep(qs) {
		t.Errorf("queries = %q, want one incremental sweep", qs)
	}

	// A resync whose sweep fails is tried again until one finishes.
	gh.searchErr = errors.New("GitHub GraphQL: 502 Bad Gateway")
	annotate("2026-10-08T12:20:00Z")
	clk.add(time.Minute)
	res, got = reconcileSource(t, r, src)
	if res.RequeueAfter != 45*time.Second || got.Status.Sweeps.ResyncRequestedAt != "2026-10-08T12:01:00Z" {
		t.Errorf("after a failed resync: RequeueAfter %v, resyncRequestedAt %q; want a retry and the old value", res.RequeueAfter, got.Status.Sweeps.ResyncRequestedAt)
	}
	gh.searchErr = nil
	clk.add(time.Minute)
	n = gh.queryCount()
	_, got = reconcileSource(t, r, src)
	if qs := gh.queriesSince(n); !isFullSweep(qs) || got.Status.Sweeps.ResyncRequestedAt != "2026-10-08T12:20:00Z" {
		t.Errorf("retried resync: queries %q, resyncRequestedAt %q", qs, got.Status.Sweeps.ResyncRequestedAt)
	}
}

func TestResyncPredicate(t *testing.T) {
	with := func(v string) *v1.FeedbackSource {
		s := &v1.FeedbackSource{}
		if v != "" {
			s.Annotations = map[string]string{v1.AnnotationResyncRequestedAt: v}
		}
		return s
	}
	for _, tc := range []struct {
		old, new string
		want     bool
	}{
		{"", "a", true},
		{"a", "b", true},
		{"a", "a", false},
		{"a", "", false},
		{"", "", false},
	} {
		if got := resyncRequested.Update(event.UpdateEvent{ObjectOld: with(tc.old), ObjectNew: with(tc.new)}); got != tc.want {
			t.Errorf("%q -> %q: %v, want %v", tc.old, tc.new, got, tc.want)
		}
	}
	if resyncRequested.Create(event.CreateEvent{Object: with("a")}) {
		t.Error("a create passed; GenerationChangedPredicate covers those")
	}
}
