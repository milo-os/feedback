package githubsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// fakeWriter is GitHub for write-back: one repository's issues and one
// project's items.
type fakeWriter struct {
	mu      sync.Mutex
	issues  []github.CreatedIssue
	creates int
	// targets are the repositories issues were looked up to be created in.
	targets []string
	// hideRecent makes RecentIssues return nothing, as a lagging read
	// would.
	hideRecent bool
	added      []string // issue IDs added to the project
	// items are project items by "<org>/<repo>#<n>", with their votes.
	items  map[string]*float64
	writes []float64
	reads  int
	// addErr fails AddToProject; setErr fails the next SetVotes.
	addErr, setErr error
	// projectReads counts Project calls.
	projectReads int
	// prefix makes issue IDs unique to the test, for tests whose manager
	// sees other tests' reviews.
	prefix string
	// limit, if set, is returned by every call.
	limit error
}

func (f *fakeWriter) InstallationID(_ context.Context, org string) (int64, error) { return 1, nil }

func (f *fakeWriter) IssueTarget(_ context.Context, _ int64, owner, repo, issueType string) (*github.IssueTarget, error) {
	if issueType != "Feedback" {
		return nil, github.ErrNotFound
	}
	f.mu.Lock()
	f.targets = append(f.targets, owner+"/"+repo)
	f.mu.Unlock()
	return &github.IssueTarget{RepositoryID: "R_" + repo, IssueTypeID: "IT_feedback"}, nil
}

func (f *fakeWriter) RecentIssues(_ context.Context, _ int64, owner, repo string, since time.Time) ([]github.CreatedIssue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.limit != nil {
		return nil, f.limit
	}
	if f.hideRecent {
		return nil, nil
	}
	var out []github.CreatedIssue
	for _, is := range f.issues {
		if !is.CreatedAt.Before(since) {
			out = append(out, is)
		}
	}
	return out, nil
}

func (f *fakeWriter) CreateIssue(_ context.Context, _ int64, t *github.IssueTarget, title, body string) (*github.CreatedIssue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.IssueTypeID != "IT_feedback" {
		return nil, fmt.Errorf("issue type %s", t.IssueTypeID)
	}
	f.creates++
	n := int32(900 + len(f.issues))
	is := github.CreatedIssue{ID: fmt.Sprintf("I_%s%d", f.prefix, n), Number: n, URL: fmt.Sprintf("https://github.com/x/%d", n), Body: body, CreatedAt: time.Now(), ByBot: true}
	f.issues = append(f.issues, is)
	return &is, nil
}

func (f *fakeWriter) Project(_ context.Context, _ int64, owner string, number int32, votesField string) (*github.Project, error) {
	f.mu.Lock()
	f.projectReads++
	f.mu.Unlock()
	p := &github.Project{ID: fmt.Sprintf("P_%s_%d", owner, number)}
	if votesField != "" {
		p.VotesFieldID = "F_" + votesField
	}
	return p, nil
}

func (f *fakeWriter) AddToProject(_ context.Context, _ int64, projectID, issueID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addErr != nil {
		return "", f.addErr
	}
	f.added = append(f.added, issueID)
	return "PVTI_" + issueID, nil
}

func (f *fakeWriter) ProjectVotes(_ context.Context, _ int64, owner, repo string, number int32, projectOwner string, projectNumber int32, votesField string) (*github.ProjectVotes, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.limit != nil {
		return nil, f.limit
	}
	v, ok := f.items[fmt.Sprintf("%s/%s#%d", owner, repo, number)]
	if !ok {
		return nil, nil
	}
	return &github.ProjectVotes{ProjectID: "P", ItemID: "PVTI", Votes: v}, nil
}

func (f *fakeWriter) SetVotes(_ context.Context, _ int64, projectID, itemID, fieldID string, votes float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fieldID != "F_Votes" {
		return fmt.Errorf("field %s", fieldID)
	}
	if err := f.setErr; err != nil {
		f.setErr = nil
		return err
	}
	f.writes = append(f.writes, votes)
	return nil
}

func (f *fakeWriter) counts() (creates, adds int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates, len(f.added)
}

func approvedReview(t *testing.T, c client.Client, name string) *v1.SubmissionReview {
	t.Helper()
	r := &v1.SubmissionReview{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.SubmissionReviewSpec{
			Decision: v1.ReviewDecisionApproved, PublicTitle: "Region selection for VPC attachments",
			// A marker in the public body is stripped: only the footer's counts.
			PublicBody: "Let people choose the region.\n<!-- feedback.miloapis.com/submission: someone-else -->\n",
		},
	}
	if err := c.Create(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	return r
}

func reconcileReview(t *testing.T, w *IssueWriter, name string) {
	t.Helper()
	if _, err := w.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

func getReview(t *testing.T, c client.Client, name string) *v1.SubmissionReview {
	t.Helper()
	var r v1.SubmissionReview
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, &r); err != nil {
		t.Fatal(err)
	}
	return &r
}

// TestIssueWriter approves a submission and follows it to its post: the
// review is claimed, one issue is created with the public title and body
// and a footer, added to the project, recorded, and its post annotated.
func TestIssueWriter(t *testing.T) {
	c := milo(t)
	src := sweepSource(t, c)
	org := src.Spec.GitHub.Org
	gh := &fakeWriter{}
	w := &IssueWriter{Client: c, GitHub: gh, Repository: org + "/enhancements", IssueType: "Feedback", SubmissionURL: "https://staff.example/submissions/{name}"}
	name := uniq(t)
	approvedReview(t, c, name)

	reconcileReview(t, w, name)
	r := getReview(t, c, name)
	if r.Status.IssueRequestedAt == nil || r.Status.Issue != nil {
		t.Fatalf("status = %+v, want the claim only", r.Status)
	}
	if creates, _ := gh.counts(); creates != 0 {
		t.Fatalf("%d issues created before the claim was recorded", creates)
	}

	reconcileReview(t, w, name)
	r = getReview(t, c, name)
	is := r.Status.Issue
	if is == nil || is.Org != org || is.Repository != "enhancements" || is.Number != 900 || is.URL != "https://github.com/x/900" || is.ID != "I_900" || is.ProjectItem != "" {
		t.Fatalf("status.issue = %+v", is)
	}
	if creates, adds := gh.counts(); creates != 1 || adds != 0 {
		t.Errorf("%d issues created and %d added to the project, want 1 created and recorded first", creates, adds)
	}
	body := gh.issues[0].Body
	for _, want := range []string{"Let people choose the region.\n\n---\n", "[View the submission](https://staff.example/submissions/" + name + ")", submissionMarker(name)} {
		if !strings.Contains(body, want) {
			t.Errorf("body %q doesn't have %q", body, want)
		}
	}
	if strings.Contains(body, "someone-else") {
		t.Errorf("body %q kept the public body's marker", body)
	}
	if r.Status.IssueRequestedAt == nil {
		t.Error("the claim was dropped when the issue was recorded")
	}

	// The post hasn't synced yet: nothing to annotate, but the issue goes
	// on the project. Once the post has synced, it is annotated.
	reconcileReview(t, w, name)
	if is := getReview(t, c, name).Status.Issue; is.ProjectItem != "PVTI_I_900" {
		t.Errorf("status.issue = %+v, want its project item", is)
	}
	// A reconcile from a cache that hasn't seen the item yet doesn't add
	// the issue again.
	if err := w.addToProject(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if _, adds := gh.counts(); adds != 1 {
		t.Errorf("%d adds after a stale reconcile, want 1", adds)
	}
	post := &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: v1.PostName(org, "enhancements", 900)}}
	if err := c.Create(context.Background(), post); err != nil {
		t.Fatal(err)
	}
	reconcileReview(t, w, name)
	if got := getPost(t, c, post.Name).Annotations[v1.FromSubmissionAnnotation]; got != name {
		t.Errorf("annotation = %q, want %q", got, name)
	}
	reconcileReview(t, w, name)
	if creates, adds := gh.counts(); creates != 1 || adds != 1 {
		t.Errorf("later reconciles wrote to GitHub: %d creates, %d adds", creates, adds)
	}
}

// TestIssueWriterChosenRepository: the issue goes where the review says, and
// only where the org's source allows.
func TestIssueWriterChosenRepository(t *testing.T) {
	ctx := context.Background()
	c := milo(t)
	src := sweepSource(t, c)
	org := src.Spec.GitHub.Org
	src.Spec.GitHub.Repositories = v1.RepositorySelector{Include: []string{"*"}, Exclude: []string{"infra"}}
	src.Spec.GitHub.WriteBack = &v1.WriteBackSource{Repositories: v1.RepositorySelector{Exclude: []string{"docs"}}}
	if err := c.Update(ctx, src); err != nil {
		t.Fatal(err)
	}
	src.Status.WriteBackRepositories = []string{"DNS", "enhancements"}
	if err := c.Status().Update(ctx, src); err != nil {
		t.Fatal(err)
	}
	gh := &fakeWriter{}
	w := &IssueWriter{Client: c, GitHub: gh, Repository: org + "/enhancements", IssueType: "Feedback"}
	review := func(suffix, repository string) string {
		t.Helper()
		r := &v1.SubmissionReview{ObjectMeta: metav1.ObjectMeta{Name: uniq(t) + suffix}, Spec: v1.SubmissionReviewSpec{
			Decision: v1.ReviewDecisionApproved, PublicTitle: "t", PublicBody: "b", Repository: repository}}
		if err := c.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
		return r.Name
	}

	chosen := review("-chosen", strings.ToUpper(org)+"/dns")
	reconcileReview(t, w, chosen)
	reconcileReview(t, w, chosen)
	if is := getReview(t, c, chosen).Status.Issue; is == nil || is.Org != org || is.Repository != "DNS" {
		t.Errorf("status.issue = %+v, want it in %s/DNS", is, org)
	}
	if !slices.Equal(gh.targets, []string{org + "/DNS"}) {
		t.Errorf("issues created in %v", gh.targets)
	}

	// Not selected by write-back, and not synced at all: neither is
	// written to, whatever admission let through.
	for i, repo := range []string{"docs", "infra"} {
		name := review(fmt.Sprintf("-refused-%d", i), org+"/"+repo)
		if _, err := w.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err == nil {
			t.Errorf("Reconcile(%s) succeeded", repo)
		}
		if r := getReview(t, c, name); r.Status.IssueRequestedAt != nil || r.Status.Issue != nil {
			t.Errorf("%s: status = %+v", repo, r.Status)
		}
	}
	if len(gh.targets) != 1 {
		t.Errorf("issues created in %v", gh.targets)
	}
}

// TestWriteBackRepositories: each search sweep lists what staff can choose.
func TestWriteBackRepositories(t *testing.T) {
	ctx := context.Background()
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	src.Spec.GitHub.Repositories = v1.RepositorySelector{Include: []string{"*"}, Exclude: []string{"infra"}}
	src.Spec.GitHub.Issues.IssueTypes = []string{"Enhancement", "feedback"}
	src.Spec.GitHub.WriteBack = &v1.WriteBackSource{Repositories: v1.RepositorySelector{Exclude: []string{"test-*"}}}
	if err := c.Update(ctx, src); err != nil {
		t.Fatal(err)
	}
	all := []string{"Bug", "Feedback"}
	gh.issueRepos = []github.IssueRepository{
		{Name: "enhancements", IssueTypes: all}, {Name: "dns", IssueTypes: all}, {Name: "infra", IssueTypes: all},
		{Name: "test-infra", IssueTypes: all}, {Name: "untyped", IssueTypes: []string{"Bug"}},
	}
	r := &SourceReconciler{Client: c, Syncer: newSyncer(c, gh), WriteBackIssueType: "Feedback"}
	_, got := sweepNow(t, r, src)
	if want := []string{"dns", "enhancements"}; !slices.Equal(got.Status.WriteBackRepositories, want) {
		t.Fatalf("writeBackRepositories = %v, want %v", got.Status.WriteBackRepositories, want)
	}

	// A failed listing keeps the last one, and says so.
	gh.issueReposErr = errors.New("GitHub is down")
	_, got = sweepNow(t, r, src)
	if len(got.Status.WriteBackRepositories) != 2 || !strings.Contains(got.Status.Conditions[0].Message, "GitHub is down") {
		t.Errorf("after a failure: %v, %+v", got.Status.WriteBackRepositories, got.Status.Conditions)
	}
	gh.issueReposErr = nil

	// Nothing is offered when the source doesn't sync the issue type, opts
	// out, or write-back is off.
	for what, change := range map[string]func(){
		"type not synced": func() { got.Spec.GitHub.Issues.IssueTypes = []string{"Feature"} },
		"opted out":       func() { got.Spec.GitHub.WriteBack = nil },
		"write-back off":  func() { r.WriteBackIssueType = "" },
	} {
		r.WriteBackIssueType = "Feedback"
		got.Spec = *src.Spec.DeepCopy()
		if err := c.Update(ctx, got); err != nil {
			t.Fatal(err)
		}
		if _, got = sweepNow(t, r, src); len(got.Status.WriteBackRepositories) != 2 {
			t.Fatalf("%s: started from %v", what, got.Status.WriteBackRepositories)
		}
		change()
		if err := c.Update(ctx, got); err != nil {
			t.Fatal(err)
		}
		if _, got = sweepNow(t, r, src); len(got.Status.WriteBackRepositories) != 0 {
			t.Errorf("%s: writeBackRepositories = %v, want none", what, got.Status.WriteBackRepositories)
		}
	}
}

// TestIssueWriterRetries: an issue created but not recorded is never
// created again, whether the retry is in the same process or a new one.
func TestIssueWriterRetries(t *testing.T) {
	c := milo(t)
	src := sweepSource(t, c)
	org := src.Spec.GitHub.Org
	wc, err := client.NewWithWatch(envCfg.Config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	failRecord := true
	flaky := interceptor.NewClient(wc, interceptor.Funcs{
		SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
			// Fail recording the issue, not the claim.
			if raw, _ := json.Marshal(obj); failRecord && strings.Contains(string(raw), `"issue":`) {
				return errors.New("the API server is unhappy")
			}
			return c.SubResource(sub).Apply(ctx, obj, opts...)
		},
	})
	gh := &fakeWriter{hideRecent: true}
	newWriter := func(c client.Client) *IssueWriter {
		return &IssueWriter{Client: c, GitHub: gh, Repository: org + "/enhancements", IssueType: "Feedback"}
	}
	name := uniq(t)
	approvedReview(t, c, name)
	w := newWriter(flaky)
	reconcileReview(t, w, name) // the claim

	// Recording fails twice. The same process remembers the issue, even
	// with a lagging listing.
	for range 2 {
		if _, err := w.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err == nil {
			t.Fatal("Reconcile succeeded with recording failing")
		}
	}
	if creates, _ := gh.counts(); creates != 1 {
		t.Fatalf("%d issues created, want 1", creates)
	}
	if r := getReview(t, c, name); r.Status.Issue != nil {
		t.Fatalf("status.issue = %+v before it could be recorded", r.Status.Issue)
	}

	// A new process finds it in the listing instead.
	gh.hideRecent, failRecord = false, false
	reconcileReview(t, newWriter(c), name)
	if creates, _ := gh.counts(); creates != 1 {
		t.Errorf("%d issues created, want 1", creates)
	}
	if is := getReview(t, c, name).Status.Issue; is == nil || is.Number != 900 {
		t.Errorf("status.issue = %+v, want the issue created before", is)
	}

	// An issue a person opened with the marker isn't taken for it, nor is
	// an app's issue that only quotes the marker.
	other := uniq(t) + "-b"
	approvedReview(t, c, other)
	gh.mu.Lock()
	gh.issues = append(gh.issues,
		github.CreatedIssue{ID: "I_person", Number: 1, Body: submissionMarker(other), CreatedAt: time.Now().Add(time.Hour)},
		github.CreatedIssue{ID: "I_quoted", Number: 2, Body: submissionMarker(other) + "\nmore text", CreatedAt: time.Now().Add(time.Hour), ByBot: true},
	)
	gh.mu.Unlock()
	w = newWriter(c)
	reconcileReview(t, w, other)
	reconcileReview(t, w, other)
	if is := getReview(t, c, other).Status.Issue; is == nil || is.Number == 1 || is.Number == 2 {
		t.Errorf("status.issue = %+v, want an issue it created", is)
	}
}

// TestIssueWriterProjectFailing: while adding to the project fails, as
// without Projects write access, the issue is still recorded and its post
// linked; the issue goes on the project once that works.
func TestIssueWriterProjectFailing(t *testing.T) {
	c := milo(t)
	src := sweepSource(t, c)
	org := src.Spec.GitHub.Org
	gh := &fakeWriter{addErr: errors.New("Resource not accessible by integration")}
	w := &IssueWriter{Client: c, GitHub: gh, Repository: org + "/enhancements", IssueType: "Feedback"}
	name := uniq(t)
	approvedReview(t, c, name)
	reconcileReview(t, w, name) // the claim
	reconcileReview(t, w, name) // the issue
	is := getReview(t, c, name).Status.Issue
	if is == nil {
		t.Fatal("the issue wasn't recorded")
	}
	post := &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: v1.PostName(org, "enhancements", is.Number)}}
	if err := c.Create(context.Background(), post); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err == nil {
		t.Error("Reconcile succeeded with the project add failing")
	}
	if got := getPost(t, c, post.Name).Annotations[v1.FromSubmissionAnnotation]; got != name {
		t.Errorf("annotation = %q, want %q while the project fails", got, name)
	}
	gh.mu.Lock()
	gh.addErr = nil
	gh.mu.Unlock()
	reconcileReview(t, w, name)
	if is := getReview(t, c, name).Status.Issue; is.ProjectItem == "" {
		t.Errorf("status.issue = %+v, want it on the project", is)
	}
	if creates, adds := gh.counts(); creates != 1 || adds != 1 {
		t.Errorf("%d creates and %d adds, want 1 each", creates, adds)
	}
}

// TestIssueWriterLeavesOtherReviews: only approved reviews get an issue.
func TestIssueWriterLeavesOtherReviews(t *testing.T) {
	c := milo(t)
	src := sweepSource(t, c)
	gh := &fakeWriter{}
	w := &IssueWriter{Client: c, GitHub: gh, Repository: src.Spec.GitHub.Org + "/enhancements", IssueType: "Feedback"}
	name := uniq(t)
	r := &v1.SubmissionReview{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.SubmissionReviewSpec{Decision: v1.ReviewDecisionRejected, Reason: "duplicate"}}
	if err := c.Create(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	reconcileReview(t, w, name)
	reconcileReview(t, w, name)
	if got := getReview(t, c, name); got.Status.IssueRequestedAt != nil || got.Status.Issue != nil {
		t.Errorf("status = %+v", got.Status)
	}
	if creates, _ := gh.counts(); creates != 0 {
		t.Errorf("%d issues created", creates)
	}
}

func votesPost(t *testing.T, c client.Client, org string, n int32, total int32) string {
	t.Helper()
	name := v1.PostName(org, "enhancements", n)
	p := &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := c.Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	p.Status.GitHub = &v1.GitHubIssue{Org: org, Repository: "enhancements", Number: n, URL: "u", State: "open"}
	p.Status.Votes.Total = total
	if err := c.Status().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return name
}

func setTotal(t *testing.T, c client.Client, name string, total int32) {
	t.Helper()
	p := getPost(t, c, name)
	p.Status.Votes.Total = total
	if err := c.Status().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

// TestVotesWriter writes a post's total to its project's votes field when
// it differs, at most once per interval.
func TestVotesWriter(t *testing.T) {
	c := milo(t)
	src := sweepSource(t, c)
	org := src.Spec.GitHub.Org
	if src.Spec.GitHub.Project == nil || src.Spec.GitHub.Project.VotesField != "Votes" {
		t.Fatalf("project = %+v, want a Votes field", src.Spec.GitHub.Project)
	}
	twelve := 12.0
	gh := &fakeWriter{items: map[string]*float64{
		org + "/enhancements#1": nil, org + "/enhancements#2": &twelve, org + "/enhancements#3": nil,
	}}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	w := &VotesWriter{Client: c, GitHub: gh, Now: func() time.Time { return now }}
	reconcile := func(name string) ctrl.Result {
		t.Helper()
		res, err := w.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		if err != nil {
			t.Fatalf("Reconcile(%s): %v", name, err)
		}
		return res
	}
	writes := func() []float64 {
		gh.mu.Lock()
		defer gh.mu.Unlock()
		return append([]float64(nil), gh.writes...)
	}

	// An empty field gets the total; one that has it, and an empty one
	// for a total of 0, are left alone; so is a post not on the project.
	empty := votesPost(t, c, org, 1, 3)
	same := votesPost(t, c, org, 2, 12)
	zero := votesPost(t, c, org, 3, 0)
	off := votesPost(t, c, org, 4, 5)
	for _, p := range []string{empty, same, zero, off} {
		reconcile(p)
	}
	if got := writes(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("writes = %v, want 3", got)
	}

	// Nothing changed: no read.
	gh.mu.Lock()
	gh.reads = 0
	gh.mu.Unlock()
	reconcile(empty)
	reconcile(same)
	if gh.reads != 0 {
		t.Errorf("%d reads for totals already written", gh.reads)
	}

	// The total changes within the interval: it waits.
	setTotal(t, c, empty, 4)
	if res := reconcile(empty); res.RequeueAfter != DefaultVotesInterval {
		t.Errorf("RequeueAfter = %v, want the interval", res.RequeueAfter)
	}
	if got := writes(); len(got) != 1 {
		t.Errorf("writes = %v, want none within the interval", got)
	}
	now = now.Add(DefaultVotesInterval)
	reconcile(empty)
	if got := writes(); len(got) != 2 || got[1] != 4 {
		t.Errorf("writes = %v, want 4 after the interval", got)
	}

	// A rate limit waits for GitHub's retry time.
	setTotal(t, c, same, 13)
	gh.mu.Lock()
	gh.limit = &github.RateLimitError{RetryAt: time.Now().Add(3 * time.Minute)}
	gh.mu.Unlock()
	if res := reconcile(same); res.RequeueAfter < 2*time.Minute {
		t.Errorf("RequeueAfter = %v, want GitHub's retry time", res.RequeueAfter)
	}

	// A failed write looks the project up again next time, in case the
	// field was renamed or recreated.
	gh.mu.Lock()
	gh.limit, gh.setErr = nil, errors.New("Could not resolve to a node with the global id of 'F_Votes'")
	before := gh.projectReads
	gh.mu.Unlock()
	if _, err := w.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: same}}); err == nil {
		t.Fatal("Reconcile succeeded with SetVotes failing")
	}
	reconcile(same)
	gh.mu.Lock()
	if n := gh.projectReads - before; n != 1 {
		t.Errorf("project looked up %d times after the failed write, want 1", n)
	}
	gh.mu.Unlock()
	if got := writes(); got[len(got)-1] != 13 {
		t.Errorf("writes = %v, want 13 after the retry", got)
	}

	// A source without a votes field is left alone.
	gh.mu.Lock()
	gh.limit, gh.reads = nil, 0
	gh.mu.Unlock()
	src = getSource(t, c, src.Name)
	src.Spec.GitHub.Project.VotesField = ""
	if err := c.Update(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	reconcile(same)
	if gh.reads != 0 {
		t.Errorf("%d reads with no votes field", gh.reads)
	}
}

// TestWriteBackInAManager runs both writers in a manager: an approved
// review gets its issue and its post the annotation as the post appears,
// and a post's total reaches its project.
func TestWriteBackInAManager(t *testing.T) {
	c := milo(t)
	src := sweepSource(t, c)
	org := src.Spec.GitHub.Org
	mgr, err := ctrl.NewManager(envCfg.Config, ctrl.Options{
		Scheme:     scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skipNameValidation},
	})
	if err != nil {
		t.Fatal(err)
	}
	gh := &fakeWriter{items: map[string]*float64{org + "/enhancements#7": nil}, prefix: org + "-"}
	if err := (&IssueWriter{Client: mgr.GetClient(), GitHub: gh, Repository: org + "/enhancements", IssueType: "Feedback"}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	if err := (&VotesWriter{Client: mgr.GetClient(), GitHub: gh}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = mgr.Start(ctx) }()

	name := uniq(t)
	approvedReview(t, c, name)
	var issue *v1.SubmissionIssue
	eventually(t, "the issue is recorded", func() error {
		if issue = getReview(t, c, name).Status.Issue; issue == nil {
			return errors.New("no issue yet")
		}
		return nil
	})
	post := v1.PostName(org, issue.Repository, issue.Number)
	if err := c.Create(ctx, &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: post}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the post is annotated and the issue on the project", func() error {
		if got := getPost(t, c, post).Annotations[v1.FromSubmissionAnnotation]; got != name {
			return fmt.Errorf("annotation %q", got)
		}
		if is := getReview(t, c, name).Status.Issue; is.ProjectItem == "" {
			return errors.New("not on the project")
		}
		return nil
	})
	// The manager sees other tests' reviews too: count this one's issue.
	gh.mu.Lock()
	mine := 0
	for _, id := range gh.added {
		if id == issue.ID {
			mine++
		}
	}
	gh.mu.Unlock()
	if mine != 1 {
		t.Errorf("the issue was added to the project %d times, want 1", mine)
	}

	votes := votesPost(t, c, org, 7, 0)
	setTotal(t, c, votes, 2)
	eventually(t, "the total reaches the project", func() error {
		gh.mu.Lock()
		defer gh.mu.Unlock()
		if len(gh.writes) != 1 || gh.writes[0] != 2 {
			return fmt.Errorf("writes %v", gh.writes)
		}
		return nil
	})
}
