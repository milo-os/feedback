package githubsync

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

func (f *fakeGitHub) setWork(is *github.Issue, w *github.Work) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.work == nil {
		f.work = map[string]*github.Work{}
	}
	k := key(is.Org, is.Repo, is.Number)
	if w == nil {
		delete(f.work, k)
		return
	}
	f.work[k] = w
}

func (f *fakeGitHub) takeWorkReads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.workReads
	f.workReads = nil
	return out
}

func subIssue(org, repo string, n int32, state, reason, status, visibility string, prs ...github.PullRequest) github.SubIssue {
	si := github.SubIssue{
		ID: fmt.Sprintf("I_%s_%s_%d", org, repo, n), Ref: github.IssueRef{Org: org, Repo: repo, Number: n},
		URL:   fmt.Sprintf("https://github.com/%s/%s/issues/%d", org, repo, n),
		Title: fmt.Sprintf("Work %d", n), State: state, StateReason: reason, Visibility: visibility,
		PullRequests: prs,
	}
	if status != "" {
		si.ProjectItems = []github.ProjectItem{{Owner: org, Number: 22, Status: status}}
	}
	return si
}

func pullRequest(org, repo string, n int32, state, visibility string) github.PullRequest {
	return github.PullRequest{
		Ref: github.IssueRef{Org: org, Repo: repo, Number: n}, URL: fmt.Sprintf("https://github.com/%s/%s/pull/%d", org, repo, n),
		Title: fmt.Sprintf("PR %d", n), State: state, Visibility: visibility,
	}
}

func workOfPost(t *testing.T, c client.Client, name string) SyncedWork {
	t.Helper()
	return normalWork(workOf(&getPost(t, c, name).Status))
}

func TestDesiredWork(t *testing.T) {
	spec := testSpec()
	org := "datum-cloud"
	w := &github.Work{
		SubIssues: []github.SubIssue{
			subIssue(org, "compute", 311, "open", "", "In progress", "public", pullRequest(org, "compute", 318, "open", "public"), pullRequest(org, "compute", 319, "closed", "public")),
			subIssue(org, "compute", 312, "closed", "completed", "Done", "public"),
			subIssue(org, "compute", 313, "closed", "not_planned", "", "public"),
			subIssue(org, "secret", 1, "open", "", "In progress", "private"),
			subIssue(org, "compute", 314, "open", "", "", "public", pullRequest(org, "secret", 2, "open", "private")),
		},
		PullRequests: []github.PullRequest{
			pullRequest(org, "enhancements", 950, "merged", "public"),
			pullRequest(org, "enhancements", 951, "closed", "public"),
			pullRequest(org, "secret", 3, "open", "internal"),
		},
	}
	got := DesiredWork(spec, w)
	want := SyncedWork{Total: 3, Done: 1, Items: []v1.WorkItem{
		{Kind: "issue", Ref: "datum-cloud/compute#311", Title: "Work 311", State: "open", URL: "https://github.com/datum-cloud/compute/issues/311",
			Status: v1.PostStateInProgress, PullRequests: []v1.PullRequestRef{{Ref: "datum-cloud/compute#318", State: "open"}}},
		{Kind: "issue", Ref: "datum-cloud/compute#312", Title: "Work 312", State: "closed", URL: "https://github.com/datum-cloud/compute/issues/312", Status: v1.PostStateShipped},
		{Kind: "issue", Ref: "datum-cloud/compute#313", Title: "Work 313", State: "closed", URL: "https://github.com/datum-cloud/compute/issues/313", Status: v1.PostStateClosed},
		{Kind: "issue", Ref: "datum-cloud/compute#314", Title: "Work 314", State: "open", URL: "https://github.com/datum-cloud/compute/issues/314", Status: v1.PostStateNone},
		{Kind: "pullRequest", Ref: "datum-cloud/enhancements#950", Title: "PR 950", State: "merged", URL: "https://github.com/datum-cloud/enhancements/pull/950"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DesiredWork() =\n%+v\nwant\n%+v", got, want)
	}
	for _, it := range got.Items {
		if strings.Contains(it.Ref, "secret") || slices.ContainsFunc(it.PullRequests, func(pr v1.PullRequestRef) bool { return strings.Contains(pr.Ref, "secret") }) {
			t.Errorf("private work %s was kept", it.Ref)
		}
	}

	// With no public sub-issues to count, the pull requests closing the
	// post are counted.
	w.SubIssues = []github.SubIssue{subIssue(org, "secret", 1, "open", "", "", "private"), subIssue(org, "compute", 313, "closed", "not_planned", "", "public")}
	w.PullRequests = append(w.PullRequests, pullRequest(org, "enhancements", 952, "open", "public"))
	if got := DesiredWork(spec, w); got.Total != 2 || got.Done != 1 {
		t.Errorf("DesiredWork() counts %d/%d, want 1 of 2 pull requests merged", got.Done, got.Total)
	}

	if got := DesiredWork(spec, &github.Work{}); !got.empty() {
		t.Errorf("DesiredWork(no work) = %+v, want none", got)
	}
}

// TestSyncWork: syncing an issue writes the public work behind its post as
// WorkFieldManager, next to the operator's delivery fields, reads it only
// when the issue has some, and removes it when the issue has none left.
func TestSyncWork(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	org := src.Spec.GitHub.Org
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	name := v1.PostName(is.Org, is.Repo, is.Number)

	// No work: nothing is read, and the post is marked synced, so the
	// operator knows it has none.
	syncIssue(t, s, src, is, Created)
	if reads := gh.takeWorkReads(); len(reads) != 0 {
		t.Errorf("work reads = %v for an issue with none", reads)
	}
	if got := workOfPost(t, c, name); !reflect.DeepEqual(got, SyncedWork{Synced: true}) {
		t.Errorf("work = %+v, want none, synced", got)
	}

	gh.setWork(is, &github.Work{
		SubIssues: []github.SubIssue{
			subIssue(org, "compute", 311, "open", "", "In progress", "public", pullRequest(org, "compute", 318, "open", "public")),
			subIssue(org, "secret", 1, "open", "", "", "private"),
		},
	})
	syncIssue(t, s, src, is, Updated)
	want := SyncedWork{Synced: true, Total: 1, Items: []v1.WorkItem{{
		Kind: "issue", Ref: strings.ToLower(org) + "/compute#311", Title: "Work 311", State: "open",
		URL: fmt.Sprintf("https://github.com/%s/compute/issues/311", org), Status: v1.PostStateInProgress,
		PullRequests: []v1.PullRequestRef{{Ref: strings.ToLower(org) + "/compute#318", State: "open"}},
	}}}
	if got := workOfPost(t, c, name); !reflect.DeepEqual(got, want) {
		t.Errorf("work =\n%+v\nwant\n%+v", got, want)
	}
	if reads := gh.takeWorkReads(); !slices.Equal(reads, []string{key(org, "enhancements", 1) + " sub-issues=true"}) {
		t.Errorf("work reads = %v", reads)
	}

	// The operator writes the stage and a part-shipped entry.
	op := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(), "kind": "Post",
		"metadata": map[string]any{"name": name},
		"status": map[string]any{"delivery": map[string]any{
			"stage": "picked-up",
			"work":  map[string]any{"partShipped": []any{map[string]any{"changelog": "datum-cloud.datum.303", "at": "2026-10-07T13:23:39Z"}}},
		}},
	}}
	ctx := context.Background()
	if err := c.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(op), client.FieldOwner("feedback-operator"), client.ForceOwnership); err != nil {
		t.Fatal(err)
	}

	// Nothing changed: nothing is written.
	rv := getPost(t, c, name).ResourceVersion
	syncIssue(t, s, src, is, Unchanged)
	if got := getPost(t, c, name).ResourceVersion; got != rv {
		t.Errorf("a no-op sync wrote the post: resourceVersion %s -> %s", rv, got)
	}

	// The sub-issue ships, and a pull request is linked to the post.
	gh.setWork(is, &github.Work{
		SubIssues:    []github.SubIssue{subIssue(org, "compute", 311, "closed", "completed", "Done", "public")},
		PullRequests: []github.PullRequest{pullRequest(org, "enhancements", 9, "open", "public")},
	})
	syncIssue(t, s, src, is, Updated)
	p := getPost(t, c, name)
	got := normalWork(workOf(&p.Status))
	if got.Total != 1 || got.Done != 1 || len(got.Items) != 2 || got.Items[0].Status != v1.PostStateShipped || got.Items[1].Kind != "pullRequest" {
		t.Errorf("work = %+v", got)
	}
	if d := p.Status.Delivery; d.Stage != v1.DeliveryStagePickedUp || len(d.Work.PartShipped) != 1 {
		t.Errorf("the operator's delivery fields were lost: %+v", d)
	}
	for _, m := range p.ManagedFields {
		if m.Manager == WorkFieldManager && !strings.Contains(string(m.FieldsV1.Raw), `"f:items"`) {
			t.Errorf("%s doesn't own the work items: %s", WorkFieldManager, m.FieldsV1.Raw)
		}
		if m.Manager == FieldManager && strings.Contains(string(m.FieldsV1.Raw), `"f:delivery"`) {
			t.Errorf("%s owns delivery fields: %s", FieldManager, m.FieldsV1.Raw)
		}
	}

	// All the work is removed from the issue: the post's is removed, and
	// the operator's is kept.
	gh.takeWorkReads()
	gh.setWork(is, nil)
	syncIssue(t, s, src, is, Updated)
	p = getPost(t, c, name)
	if got := normalWork(workOf(&p.Status)); !got.empty() || !got.Synced {
		t.Errorf("work = %+v, want none, synced", got)
	}
	if d := p.Status.Delivery; d == nil || d.Stage != v1.DeliveryStagePickedUp || d.Work == nil || len(d.Work.PartShipped) != 1 {
		t.Errorf("the operator's delivery fields were lost: %+v", d)
	}
	if reads := gh.takeWorkReads(); len(reads) != 0 {
		t.Errorf("work reads = %v; with none left, none is needed to remove it", reads)
	}
}

// TestSyncWorkCrossOrgProject: a sub-issue's project Status comes from the
// project owner's installation when the project belongs to another org.
func TestSyncWorkCrossOrgProject(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	src.Spec.GitHub.Project.Owner = "datum-cloud"
	s := newSyncer(c, gh)
	org := src.Spec.GitHub.Org
	is := sweepIssue(t, src, "enhancements", 1)
	is.ProjectItems = nil
	gh.put(is)
	si := subIssue(org, "compute", 5, "open", "", "", "public")
	gh.projects[si.ID] = []github.ProjectItem{{Owner: "datum-cloud", Number: 22, Status: "In progress"}}
	gh.projects[is.ID] = nil
	gh.setWork(is, &github.Work{SubIssues: []github.SubIssue{si}})

	syncIssue(t, s, src, is, Created)
	got := workOfPost(t, c, v1.PostName(is.Org, is.Repo, is.Number))
	if len(got.Items) != 1 || got.Items[0].Status != v1.PostStateInProgress {
		t.Errorf("work = %+v, want the sub-issue in progress from the datum-cloud project", got)
	}

	// Without its project items, its status is unknown: nothing is written.
	gh.unreturned = map[string]bool{si.ID: true}
	gh.setWork(is, &github.Work{SubIssues: []github.SubIssue{si}})
	if _, err := s.SyncIssue(context.Background(), src, is.Repo, is.Number); err == nil {
		t.Error("SyncIssue succeeded without the sub-issue's project items")
	}
}

// TestWebhookSyncsParents: an issues event for a sub-issue re-syncs the
// post it belongs to, though the sub-issue has no post of its own.
func TestWebhookSyncsParents(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	h, _ := newWebhookHandler(c, gh)
	org := src.Spec.GitHub.Org
	parent := sweepIssue(t, src, "enhancements", 1)
	gh.put(parent)
	// The sub-issue is in a repository the source leaves out.
	child := sweepIssue(t, src, "infra", 7)
	child.Labels = nil
	gh.put(child)
	gh.setWork(parent, &github.Work{SubIssues: []github.SubIssue{subIssue(org, "infra", 7, "open", "", "", "public")}})
	handle(t, h, issueEvent(parent, "opened"), OutcomeSynced)
	name := v1.PostName(parent.Org, parent.Repo, parent.Number)
	if got := workOfPost(t, c, name); len(got.Items) != 1 || got.Items[0].Status != v1.PostStateNone {
		t.Fatalf("work = %+v", got)
	}

	gh.setWork(parent, &github.Work{SubIssues: []github.SubIssue{subIssue(org, "infra", 7, "open", "", "In progress", "public")}})
	handle(t, h, issueEvent(child, "assigned"), OutcomeSynced)
	if got := workOfPost(t, c, name); len(got.Items) != 1 || got.Items[0].Status != v1.PostStateInProgress {
		t.Errorf("work = %+v, want the sub-issue in progress", got)
	}

	// An issue nothing lists is ignored, as before.
	other := sweepIssue(t, src, "infra", 8)
	other.Labels = nil
	gh.put(other)
	handle(t, h, issueEvent(other, "assigned"), OutcomeIgnored)
}

// TestReactionsSweepRefreshesWork: the 👍 sweep reads the work behind
// posts in delivery, whose pull requests change without their issue
// changing, and behind posts whose issue gained or lost work, and no other.
func TestReactionsSweepRefreshesWork(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	org := src.Spec.GitHub.Org

	planned := sweepIssue(t, src, "enhancements", 1)
	requested := sweepIssue(t, src, "enhancements", 2)
	requested.ProjectItems = nil
	idle := sweepIssue(t, src, "enhancements", 3)
	idle.ProjectItems = nil
	for _, is := range []*github.Issue{planned, requested, idle} {
		is.UpdatedAt = clk.now().Add(-time.Hour)
		gh.put(is)
	}
	gh.setWork(planned, &github.Work{PullRequests: []github.PullRequest{pullRequest(org, "enhancements", 10, "open", "public")}})
	reconcileSource(t, r, src)
	gh.takeWorkReads()

	// A pull request merges, and one is linked to the requested post.
	// Neither moves its issue's update time.
	gh.setWork(planned, &github.Work{PullRequests: []github.PullRequest{pullRequest(org, "enhancements", 10, "merged", "public")}})
	gh.setWork(requested, &github.Work{PullRequests: []github.PullRequest{pullRequest(org, "enhancements", 11, "open", "public")}})
	clk.add(DefaultReactionsInterval)
	reconcileSource(t, r, src)
	reads := gh.takeWorkReads()
	slices.Sort(reads)
	want := []string{key(org, "enhancements", 1) + " sub-issues=false", key(org, "enhancements", 2) + " sub-issues=false"}
	if !slices.Equal(reads, want) {
		t.Errorf("work reads = %v, want %v", reads, want)
	}
	if got := workOfPost(t, c, v1.PostName(org, "enhancements", 1)); got.Done != 1 {
		t.Errorf("planned post's work = %+v, want its pull request merged", got)
	}
	if got := workOfPost(t, c, v1.PostName(org, "enhancements", 2)); got.Total != 1 {
		t.Errorf("requested post's work = %+v, want its new pull request", got)
	}

	// Next time, only the planned post's work is read: the requested
	// post's is current and it isn't in delivery.
	clk.add(DefaultReactionsInterval)
	reconcileSource(t, r, src)
	if reads := gh.takeWorkReads(); !slices.Equal(reads, want[:1]) {
		t.Errorf("work reads = %v, want %v", reads, want[:1])
	}
}

// TestPrivatizedWorkRepo: when a repository a post has work in is made
// private, with no webhook, the next incremental sweep drops that work.
func TestPrivatizedWorkRepo(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	org := src.Spec.GitHub.Org

	is := sweepIssue(t, src, "enhancements", 1)
	is.UpdatedAt = clk.now().Add(-time.Hour)
	gh.put(is)
	gh.repoVisibility[strings.ToLower(org+"/compute")] = "public"
	gh.setWork(is, &github.Work{SubIssues: []github.SubIssue{
		subIssue(org, "compute", 5, "open", "", "", "public"),
		subIssue(org, "docs", 6, "open", "", "", "public"),
	}})
	gh.repoVisibility[strings.ToLower(org+"/docs")] = "public"
	reconcileSource(t, r, src)
	name := v1.PostName(is.Org, is.Repo, is.Number)
	if got := workOfPost(t, c, name); len(got.Items) != 2 {
		t.Fatalf("work = %+v", got)
	}

	// GitHub now refuses the sub-issue in compute; the parent doesn't
	// change.
	gh.repoVisibility[strings.ToLower(org+"/compute")] = "private"
	gh.setWork(is, &github.Work{SubIssues: []github.SubIssue{
		subIssue(org, "compute", 5, "open", "", "", "private"),
		subIssue(org, "docs", 6, "open", "", "", "public"),
	}})
	gh.takeRepoReads()
	clk.add(10 * time.Minute)
	reconcileSource(t, r, src)
	got := workOfPost(t, c, name)
	if len(got.Items) != 1 || !strings.HasSuffix(got.Items[0].Ref, "/docs#6") {
		t.Errorf("work = %+v, want only the public sub-issue", got)
	}
	reads := gh.takeRepoReads()
	if len(reads) != 1 || !slices.Contains(reads[0], strings.ToLower(org+"/compute")) {
		t.Errorf("repository reads = %v, want compute read with the posts' repositories", reads)
	}
}

// TestReactionsSweepMarksWorkSynced: an open post whose work was never
// marked synced, as for posts created before the marker, is marked by the
// 👍 sweep without reading GitHub, so the operator can look at it.
func TestReactionsSweepMarksWorkSynced(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	s := newSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	syncIssue(t, s, src, is, Created)
	name := v1.PostName(is.Org, is.Repo, is.Number)
	// Take the marker away, as if the post predated it.
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(), "kind": "Post",
		"metadata": map[string]any{"name": name}, "status": map[string]any{},
	}}
	if err := c.Status().Apply(context.Background(), client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(WorkFieldManager), client.ForceOwnership); err != nil {
		t.Fatal(err)
	}
	if workOfPost(t, c, name).Synced {
		t.Fatal("the marker is still there")
	}

	if _, err := r.SweepReactions(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if got := workOfPost(t, c, name); !got.Synced || !got.empty() {
		t.Errorf("work = %+v, want none, synced", got)
	}
	if reads := gh.takeWorkReads(); len(reads) != 0 {
		t.Errorf("work reads = %v; an issue with none needs no read", reads)
	}
}
