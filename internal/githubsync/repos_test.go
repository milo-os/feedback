package githubsync

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

func (f *fakeGitHub) setVisibility(org, repo, visibility string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, is := range f.issues {
		if strings.EqualFold(is.Org, org) && strings.EqualFold(is.Repo, repo) {
			is.Visibility = visibility
		}
	}
}

func (f *fakeGitHub) takeRepoReads() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.repoReads
	f.repoReads = nil
	return out
}

// TestPrivatizedRepo: with no webhook, the next incremental sweep removes
// the posts, open and closed, of a repository made private, though none of
// its issues changed, and leaves the rest alone.
func TestPrivatizedRepo(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	org := src.Spec.GitHub.Org
	name := func(is *github.Issue) string { return v1.PostName(is.Org, is.Repo, is.Number) }

	open := sweepIssue(t, src, "secret", 1)
	closed := sweepIssue(t, src, "secret", 2)
	closed.State, closed.StateReason = "closed", "completed"
	public := sweepIssue(t, src, "docs", 3)
	for _, is := range []*github.Issue{open, closed, public} {
		is.UpdatedAt = clk.now().Add(-time.Hour)
		gh.put(is)
	}
	reconcileSource(t, r, src)
	for _, is := range []*github.Issue{open, closed, public} {
		getPost(t, c, name(is))
	}
	gh.takeRepoReads()

	gh.setVisibility(org, "secret", "private")
	clk.add(10 * time.Minute)
	n := gh.queryCount()
	_, got := reconcileSource(t, r, src)
	if isFullSweep(gh.queriesSince(n)) {
		t.Fatalf("queries = %q, want an incremental sweep", gh.queriesSince(n))
	}
	wantGone(t, c, name(open))
	wantGone(t, c, name(closed))
	getPost(t, c, name(public))
	want := [][]string{{strings.ToLower(org + "/docs"), strings.ToLower(org + "/secret")}}
	if reads := gh.takeRepoReads(); !slices.EqualFunc(reads, want, slices.Equal) {
		t.Errorf("repository reads = %v, want %v in one query", reads, want)
	}
	if sw := got.Status.Sweeps; sw.Retry != nil {
		t.Errorf("retry = %v, want none", sw.Retry)
	}

	// The next sweep has nothing to re-sync.
	clk.add(10 * time.Minute)
	reads := gh.issueReads
	reconcileSource(t, r, src)
	if gh.issueReads != reads {
		t.Errorf("%d issue reads with every repository public, want none", gh.issueReads-reads)
	}
}

// TestRenamedRepo: a repository renamed with no webhook moves its posts on
// the next incremental sweep, as GitHub follows the old name.
func TestRenamedRepo(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	org := src.Spec.GitHub.Org

	is := sweepIssue(t, src, "old", 1)
	is.UpdatedAt = clk.now().Add(-time.Hour)
	gh.put(is)
	reconcileSource(t, r, src)
	oldName := v1.PostName(org, "old", 1)
	getPost(t, c, oldName)

	// GitHub answers for the old name from the new one.
	moved := *is
	moved.Repo = "new"
	gh.put(&moved)
	gh.mu.Lock()
	gh.issues[key(org, "old", 1)] = &moved
	gh.repoMoves = map[string]github.RepositoryRef{strings.ToLower(org + "/old"): {Org: org, Repo: "new"}}
	gh.mu.Unlock()

	clk.add(10 * time.Minute)
	reconcileSource(t, r, src)
	newName := v1.PostName(org, "new", 1)
	if p := getPost(t, c, newName); p.Status.GitHub.Repository != "new" {
		t.Errorf("moved post repository = %q", p.Status.GitHub.Repository)
	}
	if p := getPost(t, c, oldName); p.Status.MergedInto != newName {
		t.Errorf("old post mergedInto = %q, want %q", p.Status.MergedInto, newName)
	}

	// The merged post isn't checked again.
	gh.takeRepoReads()
	clk.add(10 * time.Minute)
	reconcileSource(t, r, src)
	want := [][]string{{strings.ToLower(org + "/new")}}
	if reads := gh.takeRepoReads(); !slices.EqualFunc(reads, want, slices.Equal) {
		t.Errorf("repository reads = %v, want %v", reads, want)
	}
}

// TestRepoGone: when GitHub doesn't return a repository and its posts'
// issues are gone, the posts are removed and a full sweep is asked for, to
// find the issues wherever they went.
func TestRepoGone(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	org := src.Spec.GitHub.Org

	is := sweepIssue(t, src, "vanished", 1)
	is.UpdatedAt = clk.now().Add(-time.Hour)
	gh.put(is)
	reconcileSource(t, r, src)
	getPost(t, c, v1.PostName(org, "vanished", 1))

	gh.mu.Lock()
	delete(gh.issues, key(org, "vanished", 1))
	gh.mu.Unlock()
	clk.add(10 * time.Minute)
	reconcileSource(t, r, src)
	wantGone(t, c, v1.PostName(org, "vanished", 1))

	n := gh.queryCount()
	reconcileSource(t, r, src)
	if qs := gh.queriesSince(n); !isFullSweep(qs) {
		t.Errorf("queries after a repository went = %q, want a full sweep", qs)
	}
}

// TestReactionsSweepRepoAndLabels: the 👍 sweep re-syncs an open post whose
// repository is no longer public, or whose labels were renamed, though
// neither moves the issue's update time.
func TestReactionsSweepRepoAndLabels(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	org := src.Spec.GitHub.Org
	name := func(is *github.Issue) string { return v1.PostName(is.Org, is.Repo, is.Number) }

	private := sweepIssue(t, src, "secret", 1)
	relabelled := sweepIssue(t, src, "enhancements", 2)
	same := sweepIssue(t, src, "enhancements", 3)
	for _, is := range []*github.Issue{private, relabelled, same} {
		gh.put(is)
	}
	if _, err := r.Sweep(context.Background(), src); err != nil {
		t.Fatal(err)
	}

	gh.setVisibility(org, "secret", "internal")
	relabelled.Labels = []string{"Deliver", "Building"}
	gh.put(relabelled)
	reads := gh.issueReads
	if _, err := r.SweepReactions(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	wantGone(t, c, name(private))
	if p := getPost(t, c, name(relabelled)); !slices.Equal(p.Status.Labels, []string{"Building", "Deliver"}) {
		t.Errorf("relabelled post labels = %v, want the renamed one", p.Status.Labels)
	}
	if n := gh.issueReads - reads; n != 2 {
		t.Errorf("%d issue reads, want 2: the private and relabelled ones", n)
	}
}

// TestLabelsChanged compares a summary's labels with a post's.
func TestLabelsChanged(t *testing.T) {
	for _, tc := range []struct {
		labels []string
		count  int
		have   []string
		want   bool
	}{
		{[]string{"a", "B"}, 2, []string{"b", "a"}, false},
		{[]string{"a", "c"}, 2, []string{"a", "b"}, true},
		{[]string{"a"}, 1, []string{"a", "b"}, true},
		{[]string{"a"}, 150, make([]string, 100), true},
	} {
		s := &github.IssueSummary{Labels: tc.labels, LabelCount: tc.count}
		if got := labelsChanged(s, tc.have); got != tc.want {
			t.Errorf("labelsChanged(%v of %d, %v) = %v, want %v", tc.labels, tc.count, tc.have, got, tc.want)
		}
	}
}
