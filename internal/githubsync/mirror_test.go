package githubsync

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"go.miloapis.com/feedback/internal/ghwebhook"
	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// The fake's milestones and discussions.

func (f *fakeGitHub) putMilestone(m *github.Milestone) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *m
	cp.Issues = slices.Clone(m.Issues)
	f.milestones[key(m.Org, m.Repo, m.Number)] = &cp
}

func (f *fakeGitHub) deleteMilestone(m *github.Milestone) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.milestones, key(m.Org, m.Repo, m.Number))
}

func (f *fakeGitHub) putDiscussion(d *github.Discussion) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *d
	cp.Labels = slices.Clone(d.Labels)
	f.discussions[key(d.Org, d.Repo, d.Number)] = &cp
}

func (f *fakeGitHub) deleteDiscussion(d *github.Discussion) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.discussions, key(d.Org, d.Repo, d.Number))
}

// takeReads returns and forgets the milestones and discussions read
// directly.
func (f *fakeGitHub) takeReads() (milestones, discussions []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	milestones, discussions = f.milestoneReads, f.discussionReads
	f.milestoneReads, f.discussionReads = nil, nil
	return milestones, discussions
}

func repoKey(org, repo string) string { return strings.ToLower(org + "/" + repo) }

// fake: a repository's fail entry, keyed "org/repo", fails its listings.

func (f *fakeGitHub) Milestone(_ context.Context, installationID int64, owner, repo string, number int32) (*github.Milestone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := key(owner, repo, number)
	f.milestoneReads = append(f.milestoneReads, k)
	if installationID == 0 {
		return nil, fmt.Errorf("no installation")
	}
	if err := f.fail[k]; err != nil {
		return nil, err
	}
	m, ok := f.milestones[k]
	if !ok {
		return nil, github.ErrNotFound
	}
	cp := *m
	cp.Issues = slices.Clone(m.Issues)
	return &cp, nil
}

func (f *fakeGitHub) Milestones(_ context.Context, installationID int64, owner, repo string) ([]github.Milestone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listings++
	if err := f.fail[repoKey(owner, repo)]; err != nil {
		return nil, err
	}
	var out []github.Milestone
	for k, m := range f.milestones {
		if !strings.EqualFold(m.Org, owner) || !strings.EqualFold(m.Repo, repo) {
			continue
		}
		cp := *m
		if l, ok := f.listedMilestones[k]; ok {
			cp = l
		}
		cp.Issues = slices.Clone(cp.Issues)
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b github.Milestone) int { return int(a.Number - b.Number) })
	return out, nil
}

func (f *fakeGitHub) Discussion(_ context.Context, installationID int64, owner, repo string, number int32) (*github.Discussion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := key(owner, repo, number)
	f.discussionReads = append(f.discussionReads, k)
	if err := f.fail[k]; err != nil {
		return nil, err
	}
	d, ok := f.discussions[k]
	if !ok {
		return nil, github.ErrNotFound
	}
	cp := *d
	cp.Labels = slices.Clone(d.Labels)
	return &cp, nil
}

func (f *fakeGitHub) File(_ context.Context, installationID int64, owner, repo, path string) (*github.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fileReads++
	k := strings.ToLower(owner + "/" + repo + "/" + path)
	if err := f.fail[k]; err != nil {
		return nil, err
	}
	file, ok := f.files[k]
	if !ok {
		return nil, github.ErrNotFound
	}
	cp := *file
	return &cp, nil
}

func (f *fakeGitHub) ClosingIssues(_ context.Context, installationID int64, refs []github.PullRequestRef) ([][]github.IssueRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closingReads = append(f.closingReads, slices.Clone(refs))
	out := make([][]github.IssueRef, len(refs))
	for i, r := range refs {
		k := key(r.Org, r.Repo, r.Number)
		if err := f.fail[k]; err != nil {
			return nil, err
		}
		out[i] = slices.Clone(f.closing[k])
	}
	return out, nil
}

func (f *fakeGitHub) DiscussionCategory(_ context.Context, installationID int64, owner, repo, category string) (*github.DiscussionCategory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listings++
	if err := f.fail[repoKey(owner, repo)]; err != nil {
		return nil, err
	}
	out := &github.DiscussionCategory{Visibility: "public", Found: true}
	if v, ok := f.repoVisibility[repoKey(owner, repo)]; ok {
		out.Visibility = v
	}
	for _, d := range f.discussions {
		if strings.EqualFold(d.Org, owner) && strings.EqualFold(d.Repo, repo) && strings.EqualFold(d.Category, category) {
			out.Discussions = append(out.Discussions, github.DiscussionSummary{Number: d.Number, UpdatedAt: d.UpdatedAt, ThumbsUp: d.ThumbsUp})
		}
	}
	slices.SortFunc(out.Discussions, func(a, b github.DiscussionSummary) int { return int(a.Number - b.Number) })
	return out, nil
}

// Test data.

// mirrorSource creates a FeedbackSource for an org unique to the test, with
// milestones in "roadmap" and a changelog in datum's "changelog" category.
func mirrorSource(t *testing.T, c client.Client) *v1.FeedbackSource {
	t.Helper()
	org := uniq(t)
	src := testSource()
	src.Name = org
	src.Spec.GitHub.Org = org
	src.Spec.GitHub.Project.Owner = org
	src.Spec.GitHub.Milestones = &v1.MilestoneSource{Repository: "roadmap"}
	src.Spec.GitHub.Changelog = &v1.ChangelogSource{Repository: "datum", DiscussionCategory: "changelog"}
	src.Spec.CategoryMapping["AX/DX/UX"] = "experience"
	if err := c.Create(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	return src
}

var mirrorTime = time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

func testMilestone(src *v1.FeedbackSource, n int32, issues ...int32) *github.Milestone {
	org := src.Spec.GitHub.Org
	return &github.Milestone{
		Org: org, Repo: "roadmap", Number: n,
		URL:         fmt.Sprintf("https://github.com/%s/roadmap/milestone/%d", org, n),
		Title:       `October 2026 - "Hedy"`,
		Description: "Ships **this**.\n\n<script>alert(1)</script>",
		State:       "open",
		DueOn:       time.Date(2026, 10, 30, 7, 0, 0, 0, time.UTC),
		UpdatedAt:   mirrorTime,
		Visibility:  "public",
		Issues:      issues,
	}
}

func testDiscussion(src *v1.FeedbackSource, n int32) *github.Discussion {
	org := src.Spec.GitHub.Org
	return &github.Discussion{
		Org: org, Repo: "datum", Number: n,
		URL:   fmt.Sprintf("https://github.com/%s/datum/discussions/%d", org, n),
		Title: "Application Load Balancer: wildcard hostnames",
		BodyHTML: fmt.Sprintf(`<p>Ships <a class="issue-link" href="https://github.com/%[1]s/roadmap/issues/1">%[1]s/roadmap#1</a>, `+
			`<a href="https://github.com/%[1]s/roadmap/issues/2#issuecomment-5">#2</a>, `+
			`<a href="https://github.com/%[1]s/secret/issues/3">secret</a>, `+
			`<a href="https://github.com/%[1]s/roadmap/pull/4">#4</a> and `+
			`<a href="https://github.com/%[1]s/datum/discussions/5">#5</a>.</p><script>alert(1)</script>`, org),
		Category: "changelog", CategoryName: "Changelog",
		Labels:      []string{"Deliver", "AX/DX/UX", "unmapped"},
		ThumbsUp:    4,
		Visibility:  "public",
		CreatedAt:   mirrorTime,
		UpdatedAt:   mirrorTime.Add(time.Hour),
		PublishedAt: mirrorTime,
	}
}

// createPost creates a bare post, as if synced, so releases and entries
// link it.
func createPost(t *testing.T, c client.Client, name string) {
	t.Helper()
	if err := c.Create(context.Background(), &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
}

func getRelease(t *testing.T, c client.Client, name string) *v1.Release {
	t.Helper()
	var r v1.Release
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, &r); err != nil {
		t.Fatalf("get release %s: %v", name, err)
	}
	return &r
}

func getEntry(t *testing.T, c client.Client, name string) *v1.ChangelogEntry {
	t.Helper()
	var e v1.ChangelogEntry
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, &e); err != nil {
		t.Fatalf("get changelog entry %s: %v", name, err)
	}
	return &e
}

func wantNo(t *testing.T, c client.Client, obj client.Object, name string) {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Name: name}, obj)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("%T %s: got %v, want none", obj, name, err)
	}
}

func wantResult(t *testing.T, what string, got Result, err error, want Result) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if got != want {
		t.Fatalf("%s = %s, want %s", what, got, want)
	}
}

// staleObjectReader is a cache that still has obj as it was.
type staleObjectReader struct {
	client.Reader
	obj client.Object
}

func (r staleObjectReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key.Name == r.obj.GetName() && reflect.TypeOf(obj) == reflect.TypeOf(r.obj) {
		reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(r.obj.DeepCopyObject()).Elem())
		return nil
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

// Releases.

func TestReleaseSync(t *testing.T) {
	ctx := context.Background()
	c := milo(t)
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	s := newSyncer(c, gh)
	org := src.Spec.GitHub.Org
	m := testMilestone(src, 14, 1, 2)
	gh.putMilestone(m)
	createPost(t, c, v1.PostName(org, "roadmap", 1))
	name := v1.ReleaseName(org, "roadmap", 14)

	// A listing never creates a release: the milestone is read first, and
	// that read is what's written.
	listed := *m
	listed.Title = "From the listing"
	res, err := s.syncListedRelease(ctx, src, &listed)
	wantResult(t, "syncListedRelease", res, err, Created)
	if reads, _ := gh.takeReads(); !slices.Equal(reads, []string{key(org, "roadmap", 14)}) {
		t.Errorf("direct reads = %v, want the milestone's", reads)
	}
	got := getRelease(t, c, name)
	want := v1.ReleaseStatus{
		Title:           `October 2026 - "Hedy"`,
		Codename:        "Hedy",
		DueOn:           "2026-10-30",
		DescriptionHTML: SanitizeHTML(RenderMarkdown(m.Description)),
		Posts:           []string{v1.PostName(org, "roadmap", 1)},
		GitHub:          &v1.GitHubLink{URL: m.URL, Number: 14, UpdatedAt: syncedTime(mirrorTime)},
	}
	if diff := cmpStatus(got.Status, want); diff != "" {
		t.Errorf("status: %s", diff)
	}
	if got.Labels[v1.LabelOrg] != org || got.Labels[v1.SearchTenantLabel] != "platform" {
		t.Errorf("labels = %v", got.Labels)
	}
	if html := got.Status.DescriptionHTML; !strings.Contains(html, "<strong>this</strong>") || strings.Contains(html, "script") || strings.Contains(html, "raw HTML") {
		t.Errorf("descriptionHTML = %q", html)
	}

	res, err = s.SyncRelease(ctx, src, 14)
	wantResult(t, "SyncRelease unchanged", res, err, Unchanged)

	// Closed, and the second issue's post exists now.
	m.State, m.UpdatedAt = "closed", mirrorTime.Add(time.Hour)
	gh.putMilestone(m)
	createPost(t, c, v1.PostName(org, "roadmap", 2))
	res, err = s.SyncRelease(ctx, src, 14)
	wantResult(t, "SyncRelease closed", res, err, Updated)
	got = getRelease(t, c, name)
	if !got.Status.Shipped || len(got.Status.Posts) != 2 {
		t.Errorf("shipped = %v, posts = %v; want shipped with both posts", got.Status.Shipped, got.Status.Posts)
	}

	// A listing read before that is never written over it.
	older := *m
	older.State, older.UpdatedAt = "open", mirrorTime
	res, err = s.syncListedRelease(ctx, src, &older)
	wantResult(t, "syncListedRelease older", res, err, Unchanged)
	if !getRelease(t, c, name).Status.Shipped {
		t.Error("an older listing reopened the release")
	}

	// The milestone is deleted.
	gh.deleteMilestone(m)
	res, err = s.SyncRelease(ctx, src, 14)
	wantResult(t, "SyncRelease deleted", res, err, Deleted)
	wantNo(t, c, &v1.Release{}, name)
	res, err = s.SyncRelease(ctx, src, 14)
	wantResult(t, "SyncRelease gone", res, err, Skipped)

	// A milestone the listing returned that a read finds gone isn't
	// created.
	res, err = s.syncListedRelease(ctx, src, &listed)
	wantResult(t, "syncListedRelease of a deleted milestone", res, err, Skipped)
	wantNo(t, c, &v1.Release{}, name)

	// Nor is one in a repository that isn't public; an existing release is
	// deleted.
	m.Visibility = "private"
	gh.putMilestone(m)
	res, err = s.SyncRelease(ctx, src, 14)
	wantResult(t, "SyncRelease private", res, err, Skipped)
	m.Visibility = "public"
	gh.putMilestone(m)
	res, err = s.SyncRelease(ctx, src, 14)
	wantResult(t, "SyncRelease public again", res, err, Created)
	m.Visibility = "private"
	gh.putMilestone(m)
	res, err = s.SyncRelease(ctx, src, 14)
	wantResult(t, "SyncRelease made private", res, err, Deleted)
	wantNo(t, c, &v1.Release{}, name)
}

func cmpStatus(got, want any) string {
	if equality.Semantic.DeepEqual(got, want) {
		return ""
	}
	return fmt.Sprintf("got %+v, want %+v", got, want)
}

// TestReleaseWritesPinned: an update applies only to the release it read,
// so a listing never brings back a deleted release or writes to one created
// again under its name.
func TestReleaseWritesPinned(t *testing.T) {
	ctx := context.Background()

	t.Run("labels", func(t *testing.T) {
		c := milo(t)
		gh := newFakeGitHub()
		src := mirrorSource(t, c)
		m := testMilestone(src, 1)
		gh.putMilestone(m)
		name := v1.ReleaseName(src.Spec.GitHub.Org, "roadmap", 1)
		res, err := newSyncer(c, gh).SyncRelease(ctx, src, 1)
		wantResult(t, "SyncRelease", res, err, Created)

		// The cache still has the release, with labels the listing changes,
		// after both it and its milestone were deleted.
		cached := getRelease(t, c, name)
		cached.Labels = nil
		if err := c.Delete(ctx, getRelease(t, c, name)); err != nil {
			t.Fatal(err)
		}
		gh.deleteMilestone(m)
		s := newSyncer(c, gh)
		s.Reader = staleObjectReader{Reader: c, obj: cached}
		res, err = s.syncListedRelease(ctx, src, m)
		wantResult(t, "syncListedRelease", res, err, Skipped)
		wantNo(t, c, &v1.Release{}, name)
	})

	t.Run("status", func(t *testing.T) {
		c := milo(t)
		gh := newFakeGitHub()
		src := mirrorSource(t, c)
		m := testMilestone(src, 1)
		gh.putMilestone(m)
		name := v1.ReleaseName(src.Spec.GitHub.Org, "roadmap", 1)
		res, err := newSyncer(c, gh).SyncRelease(ctx, src, 1)
		wantResult(t, "SyncRelease", res, err, Created)
		cached := getRelease(t, c, name)

		// Deleted and created again from a newer milestone.
		if err := c.Delete(ctx, cached); err != nil {
			t.Fatal(err)
		}
		newer := *m
		newer.Title, newer.UpdatedAt = "Newer", m.UpdatedAt.Add(2*time.Minute)
		gh.putMilestone(&newer)
		res, err = newSyncer(c, gh).SyncRelease(ctx, src, 1)
		wantResult(t, "SyncRelease again", res, err, Created)
		recreated := getRelease(t, c, name)

		// A listing from between the two, with the old release cached.
		between := *m
		between.Title, between.UpdatedAt = "Between", m.UpdatedAt.Add(time.Minute)
		s := newSyncer(c, gh)
		s.Reader = staleObjectReader{Reader: c, obj: cached}
		if _, err := s.syncListedRelease(ctx, src, &between); err != nil {
			t.Fatal(err)
		}
		if got := getRelease(t, c, name); got.UID != recreated.UID || got.Status.Title != "Newer" {
			t.Errorf("release %s has title %q, want the recreated release's %q", got.UID, got.Status.Title, "Newer")
		}
	})

	t.Run("create", func(t *testing.T) {
		c := milo(t)
		gh := newFakeGitHub()
		src := mirrorSource(t, c)
		gh.putMilestone(testMilestone(src, 1))
		name := v1.ReleaseName(src.Spec.GitHub.Org, "roadmap", 1)
		s := newSyncer(interceptStatus(t, func() {
			if err := c.Delete(ctx, getRelease(t, c, name)); err != nil {
				t.Fatal(err)
			}
			if err := c.Create(ctx, &v1.Release{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
				t.Fatal(err)
			}
		}), gh)
		if res, err := s.SyncRelease(ctx, src, 1); !errors.Is(err, errGone) {
			t.Fatalf("SyncRelease() = %v, %v; want the release gone", res, err)
		}
		if got := getRelease(t, c, name); got.Status.GitHub != nil {
			t.Errorf("the recreated release has the status of %s", got.Status.GitHub.URL)
		}
	})
}

// TestReleaseKeepsItsCoverImage: feedback-sync doesn't sync coverImage. A
// release whose cover image another writer set is unchanged across sweeps,
// and a sync that does change it neither clears nor takes over the image.
func TestReleaseKeepsItsCoverImage(t *testing.T) {
	ctx := context.Background()
	c := milo(t)
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	r := &SourceReconciler{Client: c, Syncer: newSyncer(c, gh)}
	m := testMilestone(src, 1)
	gh.putMilestone(m)
	name := v1.ReleaseName(src.Spec.GitHub.Org, "roadmap", 1)
	res, err := r.Syncer.SyncRelease(ctx, src, 1)
	wantResult(t, "SyncRelease", res, err, Created)

	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "Release",
		"metadata":   map[string]any{"name": name},
		"status":     map[string]any{"coverImage": "hedy"},
	}}
	if err := c.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner("datum-website")); err != nil {
		t.Fatal(err)
	}
	rv := getRelease(t, c, name).ResourceVersion

	before := testutil.ToFloat64(syncedReleases.WithLabelValues(src.Name, string(Unchanged)))
	for range 2 {
		if n, err := r.SweepReleases(ctx, src); err != nil || n != 1 {
			t.Fatalf("SweepReleases() = %d, %v", n, err)
		}
	}
	if got := testutil.ToFloat64(syncedReleases.WithLabelValues(src.Name, string(Unchanged))) - before; got != 2 {
		t.Errorf("unchanged releases = %v, want 2", got)
	}
	res, err = r.Syncer.SyncRelease(ctx, src, 1)
	wantResult(t, "SyncRelease with a cover image", res, err, Unchanged)
	if got := getRelease(t, c, name); got.ResourceVersion != rv {
		t.Errorf("the release was written: resourceVersion %s, was %s", got.ResourceVersion, rv)
	}

	// A real change keeps the cover image, and leaves it to its writer.
	m.State, m.UpdatedAt = "closed", m.UpdatedAt.Add(time.Hour)
	gh.putMilestone(m)
	res, err = r.Syncer.SyncRelease(ctx, src, 1)
	wantResult(t, "SyncRelease closed", res, err, Updated)
	got := getRelease(t, c, name)
	if !got.Status.Shipped || got.Status.CoverImage != "hedy" {
		t.Errorf("shipped = %v, coverImage = %q; want shipped with its cover image", got.Status.Shipped, got.Status.CoverImage)
	}
	for _, f := range got.ManagedFields {
		if f.Manager == FieldManager && f.FieldsV1 != nil && strings.Contains(string(f.FieldsV1.Raw), "f:coverImage") {
			t.Errorf("%s owns coverImage (%s)", FieldManager, f.Subresource)
		}
	}
}

// TestFailingMirrorsDontPinTheSweep: a milestone or discussion that keeps
// failing is reported, and read again by each sweep, but doesn't hold back
// the incremental window or fill the issue retry list.
func TestFailingMirrorsDontPinTheSweep(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	org := src.Spec.GitHub.Org
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	gh.putMilestone(testMilestone(src, 1))
	gh.putDiscussion(testDiscussion(src, 2))
	gh.fail[key(org, "roadmap", 1)] = errors.New("GitHub is down")
	gh.fail[key(org, "datum", 2)] = errors.New("GitHub is down")

	t0 := clk.now()
	_, got := reconcileSource(t, r, src)
	for range 2 {
		ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
		if ready == nil || ready.Reason != v1.FeedbackSourceReasonSyncFailed || !strings.Contains(ready.Message, "milestone 1") || !strings.Contains(ready.Message, "discussion 2") {
			t.Fatalf("Ready = %+v, want the failures reported", ready)
		}
		if sw := got.Status.Sweeps; sw == nil || sw.UpdatedSince == nil || !sw.UpdatedSince.Time.Equal(clk.now().Truncate(time.Second)) || sw.Retry != nil {
			t.Fatalf("sweeps = %+v; want the window moved on and no issues to retry", sw)
		}
		ms, ds := gh.takeReads()
		if !slices.Contains(ms, key(org, "roadmap", 1)) || !slices.Contains(ds, key(org, "datum", 2)) {
			t.Fatalf("reads = %v, %v; want both read again", ms, ds)
		}
		clk.add(r.interval())
		_, got = reconcileSource(t, r, src)
	}
	if !got.Status.Sweeps.UpdatedSince.After(t0) {
		t.Errorf("updatedSince = %s, want after %s", got.Status.Sweeps.UpdatedSince, t0)
	}

	delete(gh.fail, key(org, "roadmap", 1))
	delete(gh.fail, key(org, "datum", 2))
	clk.add(r.interval())
	_, got = reconcileSource(t, r, src)
	if ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady); ready == nil || ready.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %+v once GitHub answers", ready)
	}
	getRelease(t, c, v1.ReleaseName(org, "roadmap", 1))
	getEntry(t, c, v1.ChangelogEntryName(org, "datum", 2))
}

func TestReleaseSweep(t *testing.T) {
	ctx := context.Background()
	c := milo(t)
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	org := src.Spec.GitHub.Org
	r := &SourceReconciler{Client: c, Syncer: newSyncer(c, gh)}
	m1, m2 := testMilestone(src, 1), testMilestone(src, 2)
	gh.putMilestone(m1)
	gh.putMilestone(m2)

	_, got := reconcileSource(t, r, src)
	if got.Status.Sweeps == nil || got.Status.Sweeps.LastFull == nil {
		t.Fatalf("no full sweep: %+v", got.Status)
	}
	getRelease(t, c, v1.ReleaseName(org, "roadmap", 1))
	getRelease(t, c, v1.ReleaseName(org, "roadmap", 2))
	if reads, _ := gh.takeReads(); len(reads) != 2 {
		t.Errorf("direct reads = %v, want each new milestone's", reads)
	}

	// Nothing changed: the listing is enough.
	n, err := r.SweepReleases(ctx, src)
	if err != nil || n != 2 {
		t.Fatalf("SweepReleases() = %d, %v", n, err)
	}
	if reads, _ := gh.takeReads(); len(reads) != 0 {
		t.Errorf("direct reads = %v, want none", reads)
	}

	// A milestone is deleted, and a release is left from a repository the
	// source no longer names: the first is read to make sure, the second
	// is deleted without a read.
	gh.deleteMilestone(m2)
	old := v1.ReleaseName(org, "old-roadmap", 3)
	if err := c.Create(ctx, &v1.Release{ObjectMeta: metav1.ObjectMeta{Name: old}}); err != nil {
		t.Fatal(err)
	}
	n, err = r.SweepReleases(ctx, src)
	if err != nil || n != 1 {
		t.Fatalf("SweepReleases() = %d, %v", n, err)
	}
	wantNo(t, c, &v1.Release{}, v1.ReleaseName(org, "roadmap", 2))
	wantNo(t, c, &v1.Release{}, old)
	if reads, _ := gh.takeReads(); !slices.Equal(reads, []string{key(org, "roadmap", 2)}) {
		t.Errorf("direct reads = %v, want the deleted milestone's", reads)
	}

	// A rate limit stops the sweep.
	gh.fail[repoKey(org, "roadmap")] = &github.RateLimitError{RetryAt: time.Now().Add(time.Hour), Message: "slow down"}
	if _, err := r.SweepReleases(ctx, src); err == nil {
		t.Fatal("SweepReleases() succeeded under a rate limit")
	} else if _, ok := errors.AsType[*github.RateLimitError](err); !ok {
		t.Fatalf("SweepReleases() = %v, want a rate limit", err)
	}
	// SweepUpdated has synced its posts by then, so it reports the rate
	// limit alongside them.
	if _, err := r.SweepUpdated(ctx, src, mirrorTime, nil); err == nil {
		t.Fatal("SweepUpdated() succeeded under a rate limit")
	} else if failed, ok := errors.AsType[*ItemsFailedError](err); !ok || failed.RateLimit == nil {
		t.Fatalf("SweepUpdated() = %v, want a rate limit with its posts synced", err)
	}
	delete(gh.fail, repoKey(org, "roadmap"))

	// A source that names no milestones repository GitHub has, through a
	// typo or a spec applied without its milestones, deletes no releases:
	// the cover images set on them would go too.
	gh.fail[repoKey(org, "roadmapp")] = github.ErrNotFound
	for _, ms := range []*v1.MilestoneSource{{Repository: "roadmapp"}, nil} {
		src.Spec.GitHub.Milestones = ms
		n, err = r.SweepReleases(ctx, src)
		if err != nil || n != 1 {
			t.Fatalf("milestones %+v: SweepReleases() = %d, %v; want the release kept", ms, n, err)
		}
		getRelease(t, c, v1.ReleaseName(org, "roadmap", 1))
	}
	// Once it names one GitHub has, the old repository's releases go.
	next := testMilestone(src, 1)
	next.Repo, next.URL = "roadmap-2027", "https://github.com/"+org+"/roadmap-2027/milestone/1"
	gh.putMilestone(next)
	src.Spec.GitHub.Milestones = &v1.MilestoneSource{Repository: "roadmap-2027"}
	n, err = r.SweepReleases(ctx, src)
	if err != nil || n != 1 {
		t.Fatalf("SweepReleases() = %d, %v", n, err)
	}
	wantNo(t, c, &v1.Release{}, v1.ReleaseName(org, "roadmap", 1))
	getRelease(t, c, v1.ReleaseName(org, "roadmap-2027", 1))
}

// TestMirrorsRateLimitedAfterPosts: a rate limit in the releases or
// changelog comes after the posts are synced, so the sweep is recorded
// before waiting for GitHub's retry time.
func TestMirrorsRateLimitedAfterPosts(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	org := src.Spec.GitHub.Org
	s, clk := clockedSyncer(c, gh)
	r := &SourceReconciler{Client: c, Syncer: s}
	gh.put(sweepIssue(t, src, "enhancements", 1))
	retryAt := clk.now().Add(3 * time.Minute)
	gh.fail[repoKey(org, "datum")] = &github.RateLimitError{RetryAt: retryAt, Message: "slow down"}

	res, got := reconcileSource(t, r, src)
	if res.RequeueAfter < 3*time.Minute || res.RequeueAfter > 4*time.Minute {
		t.Errorf("RequeueAfter = %v, want just after GitHub's retry time", res.RequeueAfter)
	}
	ready := meta.FindStatusCondition(got.Status.Conditions, v1.FeedbackSourceConditionReady)
	if ready == nil || ready.Reason != v1.FeedbackSourceReasonRateLimited || !strings.Contains(ready.Message, "releases and changelog") {
		t.Errorf("Ready = %+v, want RateLimited by the releases and changelog", ready)
	}
	sw := got.Status.Sweeps
	if got.Status.LastReconcile == nil || sw == nil || sw.LastFull == nil || sw.UpdatedSince == nil {
		t.Fatalf("status = %+v, want the full sweep recorded", got.Status)
	}
	getPost(t, c, v1.PostName(org, "enhancements", 1))
}

// TestNewReleaseWithoutStatusIsRemoved: a release whose first status apply
// fails is removed again, rather than listed with no title.
func TestNewReleaseWithoutStatusIsRemoved(t *testing.T) {
	ctx := context.Background()
	c := milo(t)
	wc, err := client.NewWithWatch(envCfg.Config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	failing := true
	flaky := interceptor.NewClient(wc, interceptor.Funcs{
		SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
			if failing {
				return errors.New("the API server is unhappy")
			}
			return c.SubResource(sub).Apply(ctx, obj, opts...)
		},
	})
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	org := src.Spec.GitHub.Org
	s := newSyncer(flaky, gh)
	gh.putMilestone(testMilestone(src, 1))
	name := v1.ReleaseName(org, "roadmap", 1)

	if _, err := s.SyncRelease(ctx, src, 1); err == nil {
		t.Fatal("SyncRelease() succeeded with its status apply failing")
	}
	wantNo(t, c, &v1.Release{}, name)

	failing = false
	res, err := s.SyncRelease(ctx, src, 1)
	wantResult(t, "the next sync", res, err, Created)
	if rel := getRelease(t, c, name); rel.Status.Title == "" {
		t.Errorf("release %+v, want its title", rel.Status)
	}
}

// Changelog entries.

func TestChangelogEntrySync(t *testing.T) {
	ctx := context.Background()
	c := milo(t)
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	s := newSyncer(c, gh)
	org := src.Spec.GitHub.Org
	d := testDiscussion(src, 303)
	gh.putDiscussion(d)
	gh.repoVisibility[repoKey(org, "roadmap")] = "public"
	gh.repoVisibility[repoKey(org, "secret")] = "private"
	createPost(t, c, v1.PostName(org, "roadmap", 1))
	createPost(t, c, v1.PostName(org, "secret", 3))
	name := v1.ChangelogEntryName(org, "datum", 303)

	res, err := s.SyncChangelogEntry(ctx, src, 303)
	wantResult(t, "SyncChangelogEntry", res, err, Created)
	got := getEntry(t, c, name)
	want := v1.ChangelogEntryStatus{
		Title:       d.Title,
		PublishedAt: metav1.NewTime(mirrorTime),
		Categories:  []string{"deliver", "experience"},
		// The link to the private issue is unwrapped, leaving its text.
		BodyHTML: SanitizeHTML(strings.Replace(d.BodyHTML, `<a href="https://github.com/`+org+`/secret/issues/3">secret</a>`, "secret", 1)),
		// #2 has no post; secret#3 is private, so it's no reference at
		// all; #4 is a pull request and #5 a discussion.
		Posts:     []string{v1.PostName(org, "roadmap", 1)},
		IssueRefs: []string{org + "/roadmap#1", org + "/roadmap#2"},
		Reactions: v1.ChangelogReactions{ThumbsUp: 4},
		GitHub:    &v1.GitHubLink{URL: d.URL, Number: 303, UpdatedAt: syncedTime(d.UpdatedAt)},
	}
	if diff := cmpStatus(got.Status, want); diff != "" {
		t.Errorf("status: %s", diff)
	}
	if strings.Contains(got.Status.BodyHTML, "script") {
		t.Errorf("body not sanitised: %s", got.Status.BodyHTML)
	}
	wantLabels := map[string]string{v1.LabelOrg: org, v1.CategoryLabelPrefix + "deliver": "", v1.CategoryLabelPrefix + "experience": "", v1.SearchTenantLabel: "platform"}
	if !reflect.DeepEqual(got.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", got.Labels, wantLabels)
	}

	res, err = s.SyncChangelogEntry(ctx, src, 303)
	wantResult(t, "SyncChangelogEntry again", res, err, Unchanged)

	// Relabelled: the categories and their labels follow.
	d.Labels, d.UpdatedAt, d.ThumbsUp = []string{"build"}, d.UpdatedAt.Add(time.Hour), 5
	gh.putDiscussion(d)
	res, err = s.SyncChangelogEntry(ctx, src, 303)
	wantResult(t, "SyncChangelogEntry relabelled", res, err, Updated)
	got = getEntry(t, c, name)
	if !slices.Equal(got.Status.Categories, []string{"build"}) || got.Status.Reactions.ThumbsUp != 5 {
		t.Errorf("categories = %v, 👍 = %d", got.Status.Categories, got.Status.Reactions.ThumbsUp)
	}
	if _, ok := got.Labels[v1.CategoryLabelPrefix+"deliver"]; ok || len(got.Labels) != 3 {
		t.Errorf("labels = %v, want org and build", got.Labels)
	}

	// Moved out of the category, then back, then deleted.
	d.Category, d.CategoryName = "general", "General"
	gh.putDiscussion(d)
	res, err = s.SyncChangelogEntry(ctx, src, 303)
	wantResult(t, "SyncChangelogEntry moved out", res, err, Deleted)
	wantNo(t, c, &v1.ChangelogEntry{}, name)
	res, err = s.SyncChangelogEntry(ctx, src, 303)
	wantResult(t, "SyncChangelogEntry in another category", res, err, Skipped)
	d.Category, d.CategoryName = "changelog", "Changelog"
	gh.putDiscussion(d)
	res, err = s.SyncChangelogEntry(ctx, src, 303)
	wantResult(t, "SyncChangelogEntry moved back", res, err, Created)
	gh.deleteDiscussion(d)
	res, err = s.SyncChangelogEntry(ctx, src, 303)
	wantResult(t, "SyncChangelogEntry deleted", res, err, Deleted)
	wantNo(t, c, &v1.ChangelogEntry{}, name)

	// Transferred to another repository, or in a repository that isn't
	// public: no entry.
	moved := *d
	moved.Repo = "elsewhere"
	gh.discussions[key(org, "datum", 303)] = &moved
	res, err = s.SyncChangelogEntry(ctx, src, 303)
	wantResult(t, "SyncChangelogEntry transferred", res, err, Skipped)
	d.Visibility = "private"
	gh.putDiscussion(d)
	res, err = s.SyncChangelogEntry(ctx, src, 303)
	wantResult(t, "SyncChangelogEntry private", res, err, Skipped)
	wantNo(t, c, &v1.ChangelogEntry{}, name)
}

func TestChangelogEntryWritesPinned(t *testing.T) {
	ctx := context.Background()
	c := milo(t)
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	d := testDiscussion(src, 1)
	gh.putDiscussion(d)
	name := v1.ChangelogEntryName(src.Spec.GitHub.Org, "datum", 1)
	res, err := newSyncer(c, gh).SyncChangelogEntry(ctx, src, 1)
	wantResult(t, "SyncChangelogEntry", res, err, Created)

	// Replaced after its labels were applied and before its status is.
	d.Labels, d.UpdatedAt = []string{"Build"}, d.UpdatedAt.Add(time.Hour)
	gh.putDiscussion(d)
	var replaced types.UID
	s := newSyncer(interceptStatus(t, func() {
		if err := c.Delete(ctx, getEntry(t, c, name)); err != nil {
			t.Fatal(err)
		}
		e := &v1.ChangelogEntry{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := c.Create(ctx, e); err != nil {
			t.Fatal(err)
		}
		replaced = e.UID
	}), gh)
	// The read was direct, so it decides: the entry is written again, to
	// the object that now has the name, and never with the old one's
	// resourceVersion.
	res, err = s.SyncChangelogEntry(ctx, src, 1)
	if err != nil {
		t.Fatalf("SyncChangelogEntry: %v", err)
	}
	got := getEntry(t, c, name)
	if got.UID != replaced || !slices.Equal(got.Status.Categories, []string{"build"}) {
		t.Errorf("entry %s (want %s) has categories %v, result %s", got.UID, replaced, got.Status.Categories, res)
	}
}

func TestChangelogSweep(t *testing.T) {
	ctx := context.Background()
	c := milo(t)
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	org := src.Spec.GitHub.Org
	r := &SourceReconciler{Client: c, Syncer: newSyncer(c, gh)}
	d1, d2, other := testDiscussion(src, 1), testDiscussion(src, 2), testDiscussion(src, 3)
	other.Category, other.CategoryName = "general", "General"
	for _, d := range []*github.Discussion{d1, d2, other} {
		gh.putDiscussion(d)
	}

	n, err := r.SweepChangelog(ctx, src, false)
	if err != nil || n != 2 {
		t.Fatalf("SweepChangelog() = %d, %v", n, err)
	}
	if _, reads := gh.takeReads(); len(reads) != 2 {
		t.Errorf("direct reads = %v, want each new entry's", reads)
	}
	wantNo(t, c, &v1.ChangelogEntry{}, v1.ChangelogEntryName(org, "datum", 3))

	// Nothing changed: no reads. A 👍 doesn't move updatedAt, but is
	// noticed.
	if _, err := r.SweepChangelog(ctx, src, false); err != nil {
		t.Fatal(err)
	}
	if _, reads := gh.takeReads(); len(reads) != 0 {
		t.Errorf("direct reads = %v, want none", reads)
	}
	d1.ThumbsUp = 9
	gh.putDiscussion(d1)
	if _, err := r.SweepChangelog(ctx, src, false); err != nil {
		t.Fatal(err)
	}
	if _, reads := gh.takeReads(); !slices.Equal(reads, []string{key(org, "datum", 1)}) {
		t.Errorf("direct reads = %v, want the reacted-to discussion's", reads)
	}
	if got := getEntry(t, c, v1.ChangelogEntryName(org, "datum", 1)); got.Status.Reactions.ThumbsUp != 9 {
		t.Errorf("👍 = %d, want 9", got.Status.Reactions.ThumbsUp)
	}

	// A full sweep reads every discussion.
	if _, err := r.SweepChangelog(ctx, src, true); err != nil {
		t.Fatal(err)
	}
	if _, reads := gh.takeReads(); len(reads) != 2 {
		t.Errorf("direct reads = %v, want both", reads)
	}

	// Moved out of the category, and deleted: each is read, and removed.
	d1.Category, d1.CategoryName = "general", "General"
	gh.putDiscussion(d1)
	gh.deleteDiscussion(d2)
	n, err = r.SweepChangelog(ctx, src, false)
	if err != nil || n != 0 {
		t.Fatalf("SweepChangelog() = %d, %v", n, err)
	}
	wantNo(t, c, &v1.ChangelogEntry{}, v1.ChangelogEntryName(org, "datum", 1))
	wantNo(t, c, &v1.ChangelogEntry{}, v1.ChangelogEntryName(org, "datum", 2))
}

// Webhooks.

func TestWebhookMirrors(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	org := src.Spec.GitHub.Org
	h, _ := newWebhookHandler(c, gh)
	release := v1.ReleaseName(org, "roadmap", 14)

	m := testMilestone(src, 14)
	gh.putMilestone(m)
	milestoneEvent := &ghwebhook.Event{Delivery: "m", Name: "milestone", Action: "created", InstallationID: 185055315,
		Kind: ghwebhook.KindMilestone, Org: org, Repo: "roadmap", Number: 14}
	handle(t, h, milestoneEvent, OutcomeSynced)
	if got := getRelease(t, c, release); len(got.Status.Posts) != 0 {
		t.Fatalf("posts = %v", got.Status.Posts)
	}
	handle(t, h, &ghwebhook.Event{Delivery: "m2", Name: "milestone", Action: "created", InstallationID: 185055315,
		Kind: ghwebhook.KindMilestone, Org: org, Repo: "enhancements", Number: 14}, OutcomeIgnored)

	// An issue is added to the milestone: its post is created, and the
	// release links it.
	is := sweepIssue(t, src, "roadmap", 7)
	gh.put(is)
	m.Issues = []int32{7}
	gh.putMilestone(m)
	ev := issueEvent(is, "milestoned")
	ev.Milestone = 14
	handle(t, h, ev, OutcomeSynced)
	post := v1.PostName(org, "roadmap", 7)
	if got := getRelease(t, c, release); !slices.Equal(got.Status.Posts, []string{post}) {
		t.Fatalf("posts = %v, want %s", got.Status.Posts, post)
	}

	// Its post is deleted: the release stops linking it.
	gh.mu.Lock()
	delete(gh.issues, key(org, "roadmap", 7))
	gh.mu.Unlock()
	ev = issueEvent(is, "deleted")
	ev.Milestone = 14
	handle(t, h, ev, OutcomeSynced)
	if got := getRelease(t, c, release); len(got.Status.Posts) != 0 {
		t.Fatalf("posts = %v, want none", got.Status.Posts)
	}

	// The milestone is deleted.
	gh.deleteMilestone(m)
	milestoneEvent.Delivery, milestoneEvent.Action = "m3", "deleted"
	handle(t, h, milestoneEvent, OutcomeSynced)
	wantNo(t, c, &v1.Release{}, release)

	// Discussions.
	d := testDiscussion(src, 5)
	gh.putDiscussion(d)
	discussionEvent := &ghwebhook.Event{Delivery: "d", Name: "discussion", Action: "created", InstallationID: 185055315,
		Kind: ghwebhook.KindDiscussion, Org: org, Repo: "datum", Number: 5}
	handle(t, h, discussionEvent, OutcomeSynced)
	entry := v1.ChangelogEntryName(org, "datum", 5)
	getEntry(t, c, entry)
	d.Category, d.CategoryName = "general", "General"
	gh.putDiscussion(d)
	discussionEvent.Delivery, discussionEvent.Action = "d2", "category_changed"
	handle(t, h, discussionEvent, OutcomeSynced)
	wantNo(t, c, &v1.ChangelogEntry{}, entry)
	handle(t, h, &ghwebhook.Event{Delivery: "d3", Name: "discussion", Action: "created", InstallationID: 185055315,
		Kind: ghwebhook.KindDiscussion, Org: org, Repo: "enhancements", Number: 5}, OutcomeIgnored)
	if _, reads := gh.takeReads(); slices.Contains(reads, key(org, "enhancements", 5)) {
		t.Error("read a discussion outside the changelog repository")
	}
}

// Parsing.

func TestParseReleaseTitle(t *testing.T) {
	for _, tt := range []struct{ title, codename, version string }{
		{`October 2026 - "Hedy"`, "Hedy", ""},
		{`March 2027 - "Mr. Rogers"`, "Mr. Rogers", ""},
		{"May 2027 - “Maya”", "Maya", ""},
		{"Hedy: 2.0", "Hedy", "2.0"},
		{"Hedy: v2", "Hedy", "v2"},
		{"Q1: Foundations", "", ""},
		{"Datum Cloud 1.0", "", "1.0"},
		{"Datum Launch Release", "", ""},
		{`Fix "foo" bugs`, "", ""},
		{`"Hedy" - October 2026`, "", ""},
		{`Datum Cloud 1.0 "beta"`, "", "1.0"},
		{`October 2026 — "Hedy"`, "Hedy", ""},
		{"", "", ""},
	} {
		codename, version := ParseReleaseTitle(tt.title)
		if codename != tt.codename || version != tt.version {
			t.Errorf("ParseReleaseTitle(%q) = %q, %q; want %q, %q", tt.title, codename, version, tt.codename, tt.version)
		}
	}
}

func TestUnlinkIssues(t *testing.T) {
	body := `<p>Ships <a href="https://github.com/datum-cloud/enhancements/issues/913" class="issue-link">#913</a> and <a href="https://github.com/datum-cloud/secret/issues/7" class="issue-link">datum-cloud/secret#7</a>, see <a href="https://github.com/datum-cloud/secret/issues/7#issuecomment-1"><code>here</code></a>.</p>`
	got := UnlinkIssues(body, func(r github.IssueRef) bool { return r.Repo == "secret" })
	want := `<p>Ships <a href="https://github.com/datum-cloud/enhancements/issues/913" class="issue-link">#913</a> and datum-cloud/secret#7, see <code>here</code>.</p>`
	if got != want {
		t.Errorf("UnlinkIssues() =\n%s\nwant\n%s", got, want)
	}
	if got := UnlinkIssues(body, func(github.IssueRef) bool { return false }); got != body {
		t.Errorf("UnlinkIssues() dropping nothing changed the body:\n%s", got)
	}
}

func TestIssueRefs(t *testing.T) {
	body := `<p><a href="https://github.com/datum-cloud/enhancements/issues/913" class="issue-link">#913</a>
<a href="https://github.com/Milo-OS/milo.io/issues/7#issuecomment-1">comment</a>
<a href="https://github.com/datum-cloud/enhancements/issues/913">again</a>
<a href="https://github.com/datum-cloud/datum/pull/12">PR</a>
<a href="https://github.com/datum-cloud/datum/discussions/303">discussion</a>
<a href="https://example.com/datum-cloud/enhancements/issues/1">elsewhere</a>
<a href="https://github.com/datum-cloud/enhancements/issues/0">zero</a>
<code>datum-cloud/enhancements#5</code></p>`
	var got []string
	for _, r := range IssueRefs(body) {
		got = append(got, issueRefName(r))
	}
	want := []string{"datum-cloud/enhancements#913", "milo-os/milo.io#7"}
	if !slices.Equal(got, want) {
		t.Errorf("IssueRefs() = %v, want %v", got, want)
	}
}

func TestRenderMarkdown(t *testing.T) {
	got := SanitizeHTML(RenderMarkdown("# Hedy\n\n- [x] done\n\n<img src=x onerror=alert(1)> [link](javascript:alert(1)) https://datum.net"))
	for _, bad := range []string{"onerror", "javascript", "<img"} {
		if strings.Contains(got, bad) {
			t.Errorf("rendered %q, which has %q", got, bad)
		}
	}
	if !strings.Contains(got, "<h1>Hedy</h1>") || !strings.Contains(got, `href="https://datum.net"`) {
		t.Errorf("rendered %q", got)
	}
	if RenderMarkdown("  \n") != "" {
		t.Error("an empty description rendered something")
	}
}

func TestSplitName(t *testing.T) {
	for _, tt := range []struct {
		name, org, repo string
		number          int32
		ok              bool
	}{
		{"datum-cloud.enhancements.14", "datum-cloud", "enhancements", 14, true},
		{"milo-os.milo-os.github.io.3", "milo-os", "milo-os.github.io", 3, true},
		{"datum-cloud.enhancements", "", "", 0, false},
		{"datum-cloud..1", "", "", 0, false},
		{"datum-cloud.x.0", "", "", 0, false},
	} {
		org, repo, n, ok := splitName(tt.name)
		if org != tt.org || repo != tt.repo || n != tt.number || ok != tt.ok {
			t.Errorf("splitName(%q) = %q, %q, %d, %v", tt.name, org, repo, n, ok)
		}
	}
}
