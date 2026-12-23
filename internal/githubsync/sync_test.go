package githubsync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

var (
	envOnce sync.Once
	envCfg  *envtest.Environment
	envErr  error
	scheme  = runtime.NewScheme()
)

func init() {
	if err := v1.AddToScheme(scheme); err != nil {
		panic(err)
	}
}

func TestMain(m *testing.M) {
	code := m.Run()
	if envCfg != nil {
		_ = envCfg.Stop()
	}
	os.Exit(code)
}

// milo returns a client for an envtest API server with the CRDs, shared by
// the tests in this package. Each test uses its own post names.
func milo(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run with task test")
	}
	envOnce.Do(func() {
		envCfg = &envtest.Environment{
			CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
			ErrorIfCRDPathMissing: true,
		}
		_, envErr = envCfg.Start()
	})
	if envErr != nil {
		t.Fatalf("start API server: %v", envErr)
	}
	c, err := client.New(envCfg.Config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// fakeGitHub serves issues from a map keyed "org/repo#number". A missing key
// is not found.
type fakeGitHub struct {
	mu       sync.Mutex
	issues   map[string]*github.Issue
	projects map[string][]github.ProjectItem // by issue ID, for ProjectItems
	reads    []string                        // orgs whose installation ProjectItems used
	refused  map[string]bool                 // issue IDs whose project items GitHub refuses
	// unindexed issues aren't returned by SearchIssues, as when search lags.
	unindexed map[string]bool
	searchErr error
	// fail makes Issue fail for these keys, as GitHub does when it is down.
	fail map[string]error
	// failIssue makes only Issue fail for these keys, not summaries.
	failIssue map[string]error
	// summaryErr makes IssueSummaries fail.
	summaryErr error
	searches   int
	rate       *github.RateLimit
	// projectRate is the rate limit of the project owner's installation.
	projectRate *github.RateLimit
	// noProjectInstallation makes InstallationID fail, as when the app isn't
	// installed on the project owner's org.
	noProjectInstallation bool
	// unreturned are issue IDs ProjectItems leaves out, as when the project
	// owner's installation can't find them.
	unreturned map[string]bool
	// installations are each org's installation, for IssueByNodeID.
	installations map[string]int64
	// nodeReads are the installations IssueByNodeID was called with.
	nodeReads []int64
	// lagging are what SearchIssues returns for these keys instead of the
	// issue, as when GitHub's search index hasn't caught up.
	lagging map[string]github.Issue
	// afterSearch, if set, is called after each search returns.
	afterSearch func()
	// issueReads counts Issue calls.
	issueReads int
	// queries are the search queries, in order.
	queries []string
	// reactions are each issue's 👍, by key.
	reactions map[string][]github.Reaction
	// summaryBatches are the sizes of IssueSummaries calls.
	summaryBatches []int
	// thumbsUpReads are the keys ThumbsUp read.
	thumbsUpReads []string
	// projectReads are the IDs ProjectItems was asked for, per call.
	projectReads [][]string
	// milestones and discussions are what the fake has, by key.
	milestones  map[string]*github.Milestone
	discussions map[string]*github.Discussion
	// listedMilestones are what Milestones returns for these keys instead
	// of the milestone, as when a listing was read before a change.
	listedMilestones map[string]github.Milestone
	// repoVisibility is the visibility of repositories with no issues in
	// the fake, by "org/repo" in lower case. DiscussionCategory treats a
	// repository missing here as public.
	repoVisibility map[string]string
	// milestoneReads and discussionReads are the keys read directly.
	milestoneReads, discussionReads []string
	// listings counts Milestones and DiscussionCategory calls.
	listings int
	// files are what File returns, by "org/repo/path" in lower case, and
	// fileReads counts its calls.
	files     map[string]*github.File
	fileReads int
	// closing are the issues each pull request closes, by key, and
	// closingReads the refs ClosingIssues was asked for, per call.
	closing map[string][]github.IssueRef
	// issueRepos are what IssueRepositories returns.
	issueRepos    []github.IssueRepository
	issueReposErr error
	closingReads  [][]github.PullRequestRef
	// repoMoves are repositories GitHub answers for from another name, as
	// when one was renamed, keyed "org/repo" in lower case.
	repoMoves map[string]github.RepositoryRef
	// repoReads are the repositories Repositories was asked for, per call.
	repoReads [][]string
	// work is the work behind each issue, by key. Issues with none have no
	// entry.
	work map[string]*github.Work
	// workReads are the keys Work read, with whether it read sub-issues.
	workReads []string
}

func newFakeGitHub() *fakeGitHub {
	return &fakeGitHub{issues: map[string]*github.Issue{}, projects: map[string][]github.ProjectItem{}, unindexed: map[string]bool{}, fail: map[string]error{}, reactions: map[string][]github.Reaction{},
		milestones: map[string]*github.Milestone{}, discussions: map[string]*github.Discussion{}, listedMilestones: map[string]github.Milestone{}, repoVisibility: map[string]string{},
		files: map[string]*github.File{}, closing: map[string][]github.IssueRef{}}
}

func key(org, repo string, n int32) string {
	return strings.ToLower(fmt.Sprintf("%s/%s#%d", org, repo, n))
}

func (f *fakeGitHub) put(is *github.Issue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *is
	f.issues[key(is.Org, is.Repo, is.Number)] = &cp
}

func (f *fakeGitHub) Issue(_ context.Context, installationID int64, owner, repo string, number int32, _ string) (*github.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issueReads++
	if installationID == 0 {
		return nil, fmt.Errorf("no installation")
	}
	if err := f.fail[key(owner, repo, number)]; err != nil {
		return nil, err
	}
	if err := f.failIssue[key(owner, repo, number)]; err != nil {
		return nil, err
	}
	is, ok := f.issues[key(owner, repo, number)]
	if !ok {
		return nil, github.ErrNotFound
	}
	cp := *is
	cp.Labels = slices.Clone(is.Labels)
	cp.SubIssues, cp.PullRequests = f.workCounts(&cp)
	return &cp, nil
}

// workCounts are how many sub-issues and closing pull requests the fake
// has for an issue. The caller holds f.mu.
func (f *fakeGitHub) workCounts(is *github.Issue) (subIssues, pullRequests int) {
	w := f.work[key(is.Org, is.Repo, is.Number)]
	if w == nil {
		return 0, 0
	}
	return len(w.SubIssues), len(w.PullRequests)
}

func (f *fakeGitHub) ProjectItems(_ context.Context, org string, ids []string, _ string) (map[string][]github.ProjectItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, org)
	f.projectReads = append(f.projectReads, slices.Clone(ids))
	out := map[string][]github.ProjectItem{}
	var inc github.IncompleteError
	for _, id := range ids {
		switch {
		case f.refused[id]:
			inc.IDs = append(inc.IDs, id)
			inc.Missing++
		case !f.unreturned[id]:
			items, ok := f.projects[id]
			if !ok {
				// Without an entry, the issue's own items.
				for _, is := range f.issues {
					if is.ID == id {
						items = is.ProjectItems
					}
				}
			}
			out[id] = items
		}
	}
	if inc.Missing > 0 {
		return out, &inc
	}
	return out, nil
}

// SearchIssues returns every public issue in the org the query names,
// without parsing the rest: Match does the filtering.
func (f *fakeGitHub) SearchIssues(ctx context.Context, id int64, query, field string, now time.Time) ([]github.Issue, error) {
	out, err := f.search(query)
	if f.afterSearch != nil {
		f.afterSearch()
	}
	return out, err
}

func (f *fakeGitHub) search(query string) ([]github.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches++
	f.queries = append(f.queries, query)
	if _, ok := errors.AsType[*github.IncompleteError](f.searchErr); f.searchErr != nil && !ok {
		return nil, f.searchErr
	}
	org, _, _ := strings.Cut(strings.TrimPrefix(query, "org:"), " ")
	var since time.Time
	if _, v, ok := strings.Cut(query, "updated:>="); ok {
		v, _, _ = strings.Cut(v, " ")
		t, err := time.Parse("2006-01-02T15:04:05-07:00", v)
		if err != nil {
			return nil, fmt.Errorf("bad updated qualifier %q: %w", v, err)
		}
		since = t
	}
	var out []github.Issue
	for k, is := range f.issues {
		if lag, ok := f.lagging[k]; ok {
			is = &lag
		}
		if strings.EqualFold(is.Org, org) && is.Visibility == "public" && !f.unindexed[k] && !is.UpdatedAt.Before(since) {
			cp := *is
			cp.Labels = slices.Clone(is.Labels)
			cp.SubIssues, cp.PullRequests = f.workCounts(&cp)
			out = append(out, cp)
		}
	}
	slices.SortFunc(out, func(a, b github.Issue) int { return strings.Compare(a.ID, b.ID) })
	return out, f.searchErr
}

// projectInstallation is the installation the fake has on every org but
// the sources' own.
const projectInstallation = 99

func (f *fakeGitHub) RateLimit(id int64) *github.RateLimit {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id == projectInstallation {
		return f.projectRate
	}
	return f.rate
}

// IssueByNodeID finds an issue the installation can see by its ID. The
// fake's installations see their own org's issues; projectInstallation
// sees every org's.
func (f *fakeGitHub) IssueByNodeID(_ context.Context, installationID int64, id string) (*github.IssueRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodeReads = append(f.nodeReads, installationID)
	for _, is := range f.issues {
		if is.ID == id && (installationID == projectInstallation || f.installations[strings.ToLower(is.Org)] == installationID) {
			return &github.IssueRef{Org: is.Org, Repo: is.Repo, Number: is.Number}, nil
		}
	}
	return nil, github.ErrNotFound
}

// IssueSummaries summarises the issues the fake has, answering for a
// transferred one (stored under its old key) from where it is now.
func (f *fakeGitHub) IssueSummaries(_ context.Context, installationID int64, refs []github.IssueRef) ([]*github.IssueSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if installationID == 0 {
		return nil, fmt.Errorf("no installation")
	}
	if f.summaryErr != nil {
		return nil, f.summaryErr
	}
	out := make([]*github.IssueSummary, len(refs))
	for start := 0; start < len(refs); start += 100 {
		f.summaryBatches = append(f.summaryBatches, min(100, len(refs)-start))
	}
	for i, r := range refs {
		k := key(r.Org, r.Repo, r.Number)
		if err := f.fail[k]; err != nil {
			if _, ok := errors.AsType[*github.RateLimitError](err); ok {
				return nil, err
			}
			continue
		}
		is, ok := f.issues[k]
		if !ok {
			continue
		}
		out[i] = &github.IssueSummary{
			ID: is.ID, Ref: github.IssueRef{Org: is.Org, Repo: is.Repo, Number: is.Number},
			State: is.State, UpdatedAt: is.UpdatedAt, Visibility: is.Visibility,
			Labels: slices.Clone(is.Labels[:min(len(is.Labels), 25)]), LabelCount: len(is.Labels),
			ThumbsUp: len(f.reactions[key(is.Org, is.Repo, is.Number)]),
		}
		out[i].SubIssues, out[i].PullRequests = f.workCounts(is)
	}
	return out, nil
}

// Repositories answers for a repository the fake has an issue in, with the
// visibility of its issues, or from where repoMoves says it went.
func (f *fakeGitHub) IssueRepositories(context.Context, int64, string) ([]github.IssueRepository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.issueRepos), f.issueReposErr
}

func (f *fakeGitHub) Repositories(_ context.Context, installationID int64, refs []github.RepositoryRef) ([]*github.Repository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if installationID == 0 {
		return nil, fmt.Errorf("no installation")
	}
	var read []string
	out := make([]*github.Repository, len(refs))
	for i, r := range refs {
		k := strings.ToLower(r.Org + "/" + r.Repo)
		read = append(read, k)
		if err := f.fail[k]; err != nil {
			return nil, err
		}
		at := r
		if to, ok := f.repoMoves[k]; ok {
			at = to
		}
		for _, is := range f.issues {
			if strings.EqualFold(is.Org, at.Org) && strings.EqualFold(is.Repo, at.Repo) {
				out[i] = &github.Repository{Ref: github.RepositoryRef{Org: is.Org, Repo: is.Repo}, Visibility: is.Visibility}
				break
			}
		}
		if v, ok := f.repoVisibility[strings.ToLower(at.Org+"/"+at.Repo)]; ok && out[i] == nil {
			out[i] = &github.Repository{Ref: at, Visibility: v}
		}
	}
	f.repoReads = append(f.repoReads, read)
	return out, nil
}

func (f *fakeGitHub) ThumbsUp(_ context.Context, installationID int64, owner, repo string, number int32) (*github.Reactions, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := key(owner, repo, number)
	f.thumbsUpReads = append(f.thumbsUpReads, k)
	if err := f.fail[k]; err != nil {
		return nil, err
	}
	is, ok := f.issues[k]
	if !ok {
		return nil, github.ErrNotFound
	}
	rs := f.reactions[key(is.Org, is.Repo, is.Number)]
	return &github.Reactions{Ref: github.IssueRef{Org: is.Org, Repo: is.Repo, Number: is.Number}, Total: len(rs), Users: slices.Clone(rs)}, nil
}

// Work returns the work the fake has for an issue, answering for a
// transferred one from where it is now. Without subIssues it leaves them
// out, as GitHub does.
func (f *fakeGitHub) Work(_ context.Context, installationID int64, owner, repo string, number int32, _ string, subIssues bool) (*github.Work, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := key(owner, repo, number)
	f.workReads = append(f.workReads, fmt.Sprintf("%s sub-issues=%t", k, subIssues))
	if installationID == 0 {
		return nil, fmt.Errorf("no installation")
	}
	if err := f.fail["work "+k]; err != nil {
		return nil, err
	}
	is, ok := f.issues[k]
	if !ok {
		return nil, github.ErrNotFound
	}
	ref := github.IssueRef{Org: is.Org, Repo: is.Repo, Number: is.Number}
	w := &github.Work{Ref: ref}
	if have := f.work[key(is.Org, is.Repo, is.Number)]; have != nil {
		w.PullRequests = slices.Clone(have.PullRequests)
		if subIssues {
			w.SubIssues = slices.Clone(have.SubIssues)
		}
	}
	return w, nil
}

func (f *fakeGitHub) InstallationID(_ context.Context, org string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noProjectInstallation {
		return 0, fmt.Errorf("GET /orgs/%s/installation: 404 Not Found", org)
	}
	return projectInstallation, nil
}

func testSource() *v1.FeedbackSource {
	return &v1.FeedbackSource{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud"}, Spec: *testSpec()}
}

var (
	uniqNames sync.Map // *testing.T to its name
	uniqRuns  atomic.Int64
)

// uniq is a name unique to this run of the test, so tests sharing the API
// server, and repeated runs with -count, don't share posts or sources.
func uniq(t *testing.T) string {
	if v, ok := uniqNames.Load(t); ok {
		return v.(string)
	}
	s := strings.ToLower(strings.NewReplacer("/", "-", "_", "-").Replace(t.Name())) + "-" + strconv.FormatInt(uniqRuns.Add(1), 10)
	uniqNames.Store(t, s)
	return s
}

// testIssue is a matching issue in a repository unique to the test.
func testIssue(t *testing.T, n int32) *github.Issue {
	repo := uniq(t)
	created := time.Date(2026, 9, 30, 14, 12, 0, 0, time.UTC)
	return &github.Issue{
		ID: fmt.Sprintf("I_%s_%d", repo, n), Org: "datum-cloud", Repo: repo, Number: n,
		URL:   fmt.Sprintf("https://github.com/datum-cloud/%s/issues/%d", repo, n),
		Title: "Bare Metal Infrastructure service",
		BodyHTML: `<h3>High-Level Summary</h3><p onclick="x()">This <a href="https://example.com">enhancement</a></p>` +
			`<script>alert(1)</script>`,
		BodyText:   "High-Level Summary\nThis enhancement",
		State:      "open",
		IssueType:  "Enhancement",
		Labels:     []string{"Deliver", "Build"},
		Visibility: "public",
		CreatedAt:  created,
		UpdatedAt:  created.Add(time.Hour),
		ProjectItems: []github.ProjectItem{
			{Owner: "datum-cloud", Number: 22, Status: "In progress"},
		},
	}
}

func newSyncer(c client.Client, gh GitHub) *Syncer {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	return &Syncer{Client: c, GitHub: gh, Now: func() time.Time { return now }}
}

func getPost(t *testing.T, c client.Client, name string) *v1.Post {
	t.Helper()
	var p v1.Post
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, &p); err != nil {
		t.Fatalf("get post %s: %v", name, err)
	}
	return &p
}

func wantGone(t *testing.T, c client.Client, name string) {
	t.Helper()
	var p v1.Post
	err := c.Get(context.Background(), types.NamespacedName{Name: name}, &p)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("post %s: got %v, want it deleted", name, err)
	}
}

func syncIssue(t *testing.T, s *Syncer, src *v1.FeedbackSource, is *github.Issue, want Result) {
	t.Helper()
	got, err := s.SyncIssue(context.Background(), src, is.Repo, is.Number)
	if err != nil {
		t.Fatalf("SyncIssue(%s#%d): %v", is.Repo, is.Number, err)
	}
	if got != want {
		t.Fatalf("SyncIssue(%s#%d) = %s, want %s", is.Repo, is.Number, got, want)
	}
}

func TestSyncCreatesThenSkipsNoOps(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	s := newSyncer(c, gh)
	src := testSource()
	is := testIssue(t, 912)
	gh.put(is)
	name := v1.PostName(is.Org, is.Repo, is.Number)

	syncIssue(t, s, src, is, Created)
	p := getPost(t, c, name)
	wantLabels := map[string]string{
		v1.LabelOrg:                        "datum-cloud",
		v1.LabelState:                      "in-progress",
		v1.CategoryLabelPrefix + "build":   "",
		v1.CategoryLabelPrefix + "deliver": "",
		v1.SearchTenantLabel:               "platform",
	}
	if !sameLabels(p.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", p.Labels, wantLabels)
	}
	st := p.Status
	if st.Title != is.Title || st.State != v1.PostStateInProgress || st.IssueType != "Enhancement" ||
		!slices.Equal(st.Categories, []string{"build", "deliver"}) || !slices.Equal(st.Labels, []string{"Build", "Deliver"}) {
		t.Errorf("status = %+v", st)
	}
	if strings.Contains(st.BodyHTML, "script") || strings.Contains(st.BodyHTML, "onclick") || !strings.Contains(st.BodyHTML, "<h3>High-Level Summary</h3>") {
		t.Errorf("bodyHTML not sanitised: %q", st.BodyHTML)
	}
	if st.Summary != "High-Level Summary This enhancement" {
		t.Errorf("summary = %q", st.Summary)
	}
	if gh := st.GitHub; gh == nil || gh.Org != "datum-cloud" || gh.Repository != is.Repo || gh.Number != 912 ||
		gh.URL != is.URL || gh.State != "open" || !gh.CreatedAt.Equal(&metav1.Time{Time: is.CreatedAt}) {
		t.Errorf("status.github = %+v", st.GitHub)
	}
	if st.LastSyncedAt == nil {
		t.Error("lastSyncedAt not set")
	}
	// Besides feedback-sync, only feedback-sync-work writes it, to mark its
	// work synced.
	for _, m := range p.ManagedFields {
		if m.Manager != FieldManager && m.Manager != WorkFieldManager {
			t.Errorf("field manager %q wrote the post; only %q and %q should", m.Manager, FieldManager, WorkFieldManager)
		}
	}
	if w := workOf(&p.Status); !w.Synced || !w.empty() {
		t.Errorf("work = %+v, want none, synced", w)
	}

	rv := p.ResourceVersion
	syncIssue(t, s, src, is, Unchanged)
	if got := getPost(t, c, name).ResourceVersion; got != rv {
		t.Errorf("a no-op sync wrote the post: resourceVersion %s -> %s", rv, got)
	}
}

func TestSyncUpdates(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	s := newSyncer(c, gh)
	src := testSource()
	is := testIssue(t, 1)
	gh.put(is)
	name := v1.PostName(is.Org, is.Repo, is.Number)
	syncIssue(t, s, src, is, Created)

	// The operator writes votes and a stage label; staff hide the post.
	ctx := context.Background()
	votes := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(), "kind": "Post",
		"metadata": map[string]any{"name": name},
		"status":   map[string]any{"votes": map[string]any{"total": int64(9), "datum": int64(6)}},
	}}
	if err := c.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(votes), client.FieldOwner("feedback-operator"), client.ForceOwnership); err != nil {
		t.Fatal(err)
	}
	stage := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(), "kind": "Post",
		"metadata": map[string]any{"name": name, "labels": map[string]any{v1.LabelStage: "picked-up"}},
	}}
	if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(stage), client.FieldOwner("feedback-operator"), client.ForceOwnership); err != nil {
		t.Fatal(err)
	}
	if err := c.Patch(ctx, &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: name}}, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"hidden":true}}`)), client.FieldOwner("staff")); err != nil {
		t.Fatal(err)
	}

	// The issue moves to Done, loses Deliver and gains a label, its title
	// changes, and its type is removed.
	is.ProjectItems[0].Status = "Done"
	is.Labels = []string{"Build", "help wanted"}
	is.Title = "Bare metal"
	is.IssueType = ""
	gh.put(is)
	syncIssue(t, s, src, is, Updated)

	p := getPost(t, c, name)
	wantLabels := map[string]string{
		v1.LabelOrg:                      "datum-cloud",
		v1.LabelState:                    "shipped",
		v1.CategoryLabelPrefix + "build": "",
		v1.LabelStage:                    "picked-up",
		v1.SearchTenantLabel:             "platform",
	}
	if !sameLabels(p.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", p.Labels, wantLabels)
	}
	st := p.Status
	if st.State != v1.PostStateShipped || st.Title != "Bare metal" || st.IssueType != "" ||
		!slices.Equal(st.Categories, []string{"build"}) || !slices.Equal(st.Labels, []string{"Build", "help wanted"}) {
		t.Errorf("status = %+v", st)
	}
	if st.Votes.Total != 9 || st.Votes.Datum != 6 {
		t.Errorf("the operator's votes were lost: %+v", st.Votes)
	}
	if !p.Spec.Hidden {
		t.Error("staff's spec.hidden was lost")
	}

	// The last category goes: its label and status.categories go with it.
	is.Labels = nil
	is.IssueType = "Bug"
	gh.put(is)
	syncIssue(t, s, src, is, Updated)
	p = getPost(t, c, name)
	if _, ok := p.Labels[v1.CategoryLabelPrefix+"build"]; ok || len(p.Status.Categories) != 0 || len(p.Status.Labels) != 0 {
		t.Errorf("categories not removed: labels %v, status %+v", p.Labels, p.Status)
	}
	if p.Status.IssueType != "Bug" || p.Status.Votes.Total != 9 || p.Labels[v1.LabelStage] != "picked-up" {
		t.Errorf("after removing categories: %+v, labels %v", p.Status, p.Labels)
	}
}

// TestSyncStopsMatching covers each way an issue stops being a post.
func TestSyncStopsMatching(t *testing.T) {
	tests := []struct {
		name   string
		change func(gh *fakeGitHub, is *github.Issue, src *v1.FeedbackSource)
	}{
		{"included label removed", func(gh *fakeGitHub, is *github.Issue, _ *v1.FeedbackSource) {
			is.IssueType, is.Labels = "", []string{"help wanted"}
			gh.put(is)
		}},
		{"issue type changed", func(gh *fakeGitHub, is *github.Issue, _ *v1.FeedbackSource) {
			is.IssueType, is.Labels = "Task", nil
			gh.put(is)
		}},
		{"excluded label added", func(gh *fakeGitHub, is *github.Issue, _ *v1.FeedbackSource) {
			is.Labels = append(is.Labels, "feedback:hide")
			gh.put(is)
		}},
		{"closed with a type excluded once closed", func(gh *fakeGitHub, is *github.Issue, src *v1.FeedbackSource) {
			src.Spec.GitHub.Issues.ExcludeClosedIssueTypes = []string{is.IssueType}
			is.State, is.StateReason = "closed", "completed"
			gh.put(is)
		}},
		{"repository made private", func(gh *fakeGitHub, is *github.Issue, _ *v1.FeedbackSource) {
			is.Visibility = "private"
			gh.put(is)
		}},
		{"repository excluded", func(_ *fakeGitHub, is *github.Issue, src *v1.FeedbackSource) {
			src.Spec.GitHub.Repositories.Exclude = append(src.Spec.GitHub.Repositories.Exclude, is.Repo)
		}},
		{"issue deleted", func(gh *fakeGitHub, is *github.Issue, _ *v1.FeedbackSource) {
			gh.mu.Lock()
			delete(gh.issues, key(is.Org, is.Repo, is.Number))
			gh.mu.Unlock()
		}},
		{"repository deleted or hidden from the app", func(gh *fakeGitHub, is *github.Issue, _ *v1.FeedbackSource) {
			gh.mu.Lock()
			gh.issues = map[string]*github.Issue{}
			gh.mu.Unlock()
		}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := milo(t)
			gh := newFakeGitHub()
			s := newSyncer(c, gh)
			src := testSource()
			is := testIssue(t, int32(i+1))
			gh.put(is)
			name := v1.PostName(is.Org, is.Repo, is.Number)
			syncIssue(t, s, src, is, Created)

			tt.change(gh, is, src)
			syncIssue(t, s, src, is, Deleted)
			wantGone(t, c, name)
			syncIssue(t, s, src, is, Skipped)
		})
	}
}

func TestSyncTransferredIssue(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	s := newSyncer(c, gh)
	src := testSource()
	is := testIssue(t, 5)
	gh.put(is)
	old := v1.PostName(is.Org, is.Repo, is.Number)
	syncIssue(t, s, src, is, Created)

	// GitHub answers for the old location from the new one.
	moved := *is
	moved.Repo, moved.Number = is.Repo+"-new", 77
	gh.mu.Lock()
	gh.issues[key(is.Org, is.Repo, is.Number)] = &moved
	gh.mu.Unlock()
	dropSearchLabel(t, c, old)
	syncIssue(t, s, src, is, Moved)

	target := v1.PostName(moved.Org, moved.Repo, moved.Number)
	if p := getPost(t, c, target); p.Status.GitHub.Number != 77 {
		t.Errorf("new post = %+v", p.Status.GitHub)
	}
	// The old post stays, merged into the new one, so the operator moves its
	// votes and follows there.
	p := getPost(t, c, old)
	if p.Status.MergedInto != target || p.Status.State != v1.PostStateClosed || p.Labels[v1.LabelState] != "closed" || p.Labels[v1.SearchTenantLabel] != "platform" {
		t.Errorf("old post: mergedInto %q, state %q, labels %v; want merged into %s and closed", p.Status.MergedInto, p.Status.State, p.Labels, target)
	}
	if p.Status.Title != is.Title || p.Status.GitHub.Number != 5 {
		t.Errorf("old post lost what it said about the issue: %+v", p.Status)
	}
	rv := p.ResourceVersion
	syncIssue(t, s, src, is, Unchanged)
	if got := getPost(t, c, old).ResourceVersion; got != rv {
		t.Error("syncing a transferred issue again rewrote its old post")
	}

	// Transferred back: the post is the issue's again, no longer merged.
	gh.mu.Lock()
	gh.issues[key(is.Org, is.Repo, is.Number)] = is
	gh.mu.Unlock()
	syncIssue(t, s, src, is, Updated)
	if p := getPost(t, c, old); p.Status.MergedInto != "" || p.Status.State != v1.PostStateInProgress {
		t.Errorf("after moving back: mergedInto %q, state %q", p.Status.MergedInto, p.Status.State)
	}
}

// TestSyncTransferredToAnotherOrg: a source never touches another org's
// post, even when an issue moves there.
func TestSyncTransferredToAnotherOrg(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	s := newSyncer(c, gh)
	miloOS := testSource()
	miloOS.Spec.GitHub.Org = "milo-os"
	is := testIssue(t, 5)
	is.Org = "milo-os"
	gh.put(is)
	syncIssue(t, s, miloOS, is, Created)

	// The issue moves to datum-cloud, whose source has synced it already.
	datumCloud := testSource()
	if err := c.Create(context.Background(), datumCloud); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), datumCloud) })
	moved := *is
	moved.Org, moved.Number = "datum-cloud", 7
	gh.put(&moved)
	syncIssue(t, s, testSource(), &moved, Created)
	target := v1.PostName(moved.Org, moved.Repo, moved.Number)
	rv := getPost(t, c, target).ResourceVersion

	gh.mu.Lock()
	gh.issues[key(is.Org, is.Repo, is.Number)] = &moved
	gh.mu.Unlock()
	syncIssue(t, s, miloOS, is, Moved)
	if got := getPost(t, c, target).ResourceVersion; got != rv {
		t.Error("the milo-os source wrote datum-cloud's post")
	}
	if p := getPost(t, c, v1.PostName(is.Org, is.Repo, is.Number)); p.Status.MergedInto != target {
		t.Errorf("old post mergedInto = %q, want %s", p.Status.MergedInto, target)
	}

	// Sync never writes a post for an issue in another org.
	res, err := s.Sync(context.Background(), miloOS, []*github.Issue{&moved})
	if err != nil || res[0] != Skipped {
		t.Errorf("Sync(another org's issue) = %v, %v; want skipped", res, err)
	}

	// Moved to an org no source includes it from: the old post would point
	// at a post that never gets made, so it's deleted.
	other := testIssue(t, 6)
	other.Org = "milo-os"
	gh.put(other)
	syncIssue(t, s, miloOS, other, Created)
	elsewhere := *other
	elsewhere.Org = "elsewhere"
	gh.mu.Lock()
	gh.issues[key(other.Org, other.Repo, other.Number)] = &elsewhere
	gh.mu.Unlock()
	syncIssue(t, s, miloOS, other, Deleted)
	wantGone(t, c, v1.PostName(other.Org, other.Repo, other.Number))
}

// TestSyncTransferredOutOfTheSource: an issue moved to a repository the
// source doesn't include has no new post, so its old post is deleted rather
// than merged into nothing.
func TestSyncTransferredOutOfTheSource(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	s := newSyncer(c, gh)
	src := testSource()
	for n, move := range map[int32]func(*github.Issue){
		1: func(is *github.Issue) { is.Repo, is.Visibility = is.Repo+"-private", "private" },
		2: func(is *github.Issue) { is.Repo = "infra" },
	} {
		is := testIssue(t, n)
		gh.put(is)
		syncIssue(t, s, src, is, Created)
		moved := *is
		moved.Number = 100 + n
		move(&moved)
		gh.mu.Lock()
		gh.issues[key(is.Org, is.Repo, is.Number)] = &moved
		gh.mu.Unlock()
		syncIssue(t, s, src, is, Deleted)
		wantGone(t, c, v1.PostName(is.Org, is.Repo, is.Number))
		wantGone(t, c, v1.PostName(moved.Org, moved.Repo, moved.Number))
	}
}

// TestSyncTransferredWithNoOldPost: with no old post to mark, SyncIssue
// reports what happened at the new location.
func TestSyncTransferredWithNoOldPost(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	s := newSyncer(c, gh)
	is := testIssue(t, 1)
	moved := *is
	moved.Number = 2
	gh.put(&moved)
	gh.mu.Lock()
	gh.issues[key(is.Org, is.Repo, is.Number)] = &moved
	gh.mu.Unlock()
	syncIssue(t, s, testSource(), is, Created)
	getPost(t, c, v1.PostName(moved.Org, moved.Repo, moved.Number))
	wantGone(t, c, v1.PostName(is.Org, is.Repo, is.Number))
}

// TestSyncTransferredToAnOrgThatExcludesIt: the other org has a source, but
// it doesn't include the issue, so the old post is deleted.
func TestSyncTransferredToAnOrgThatExcludesIt(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	s := newSyncer(c, gh)
	datumCloud := testSource()
	datumCloud.Spec.GitHub.Repositories.Exclude = []string{"*"}
	if err := c.Create(context.Background(), datumCloud); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), datumCloud) })
	miloOS := testSource()
	miloOS.Spec.GitHub.Org = "milo-os"
	is := testIssue(t, 1)
	is.Org = "milo-os"
	gh.put(is)
	syncIssue(t, s, miloOS, is, Created)

	moved := *is
	moved.Org = "datum-cloud"
	gh.mu.Lock()
	gh.issues[key(is.Org, is.Repo, is.Number)] = &moved
	gh.mu.Unlock()
	syncIssue(t, s, miloOS, is, Deleted)
	wantGone(t, c, v1.PostName(is.Org, is.Repo, is.Number))
}

// TestSyncBatchWithAFailure: one issue failing doesn't stop the others.
func TestSyncBatchWithAFailure(t *testing.T) {
	milo(t)
	wc, err := client.NewWithWatch(envCfg.Config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	a, b, d := testIssue(t, 1), testIssue(t, 2), testIssue(t, 3)
	broken := v1.PostName(b.Org, b.Repo, b.Number)
	c := interceptor.NewClient(wc, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			if u, ok := obj.(interface{ GetName() string }); ok && u.GetName() == broken {
				return errors.New("the API server is unhappy")
			}
			return c.Apply(ctx, obj, opts...)
		},
	})
	gh := newFakeGitHub()
	for _, is := range []*github.Issue{a, b, d} {
		gh.put(is)
	}
	s := newSyncer(c, gh)
	results, err := s.Sync(context.Background(), testSource(), []*github.Issue{a, b, d})
	if err == nil || !strings.Contains(err.Error(), broken) || !slices.Equal(results, []Result{Created, "", Created}) {
		t.Errorf("Sync() = %v, %v; want the others created and an error for %s", results, err, broken)
	}
	getPost(t, c, v1.PostName(a.Org, a.Repo, a.Number))
	getPost(t, c, v1.PostName(d.Org, d.Repo, d.Number))
	wantGone(t, c, broken)
}

// TestSyncSkipsOlderReads: an issue read before the one its post was synced
// from doesn't overwrite it, as when a sweep's search results land after a
// webhook's read.
func TestSyncSkipsOlderReads(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	s := newSyncer(c, gh)
	src := testSource()
	is := testIssue(t, 1)
	gh.put(is)
	name := v1.PostName(is.Org, is.Repo, is.Number)
	run := func(is *github.Issue, want Result) {
		t.Helper()
		res, err := s.Sync(context.Background(), src, []*github.Issue{is})
		if err != nil || res[0] != want {
			t.Fatalf("Sync() = %v, %v; want %s", res, err, want)
		}
	}
	run(is, Created)

	older := *is
	older.Title, older.UpdatedAt = "Older title", is.UpdatedAt.Add(-time.Minute)
	run(&older, Unchanged)
	if p := getPost(t, c, name); p.Status.Title != is.Title {
		t.Errorf("title = %q, want the newer read's", p.Status.Title)
	}

	// A project Status change doesn't move updatedAt, so an equal time syncs.
	same := *is
	same.ProjectItems = []github.ProjectItem{{Owner: "datum-cloud", Number: 22, Status: "Planning"}}
	run(&same, Updated)
	if p := getPost(t, c, name); p.Status.State != v1.PostStatePlanning {
		t.Errorf("state = %s, want planning", p.Status.State)
	}
}

// TestSyncCreateWhenThePostExists: when a stale read misses a post that
// exists, applying it reports Updated, not Created.
func TestSyncCreateWhenThePostExists(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	s := newSyncer(c, gh)
	src := testSource()
	is := testIssue(t, 1)
	gh.put(is)
	res, err := s.Sync(context.Background(), src, []*github.Issue{is})
	if err != nil || res[0] != Created {
		t.Fatalf("Sync() = %v, %v", res, err)
	}
	s.Reader = notFoundReader{}
	changed := *is
	changed.Title = "Renamed"
	gh.put(&changed)
	if res, err = s.Sync(context.Background(), src, []*github.Issue{&changed}); err != nil || res[0] != Updated {
		t.Errorf("Sync() with a stale read = %v, %v; want updated", res, err)
	}
	if p := getPost(t, c, v1.PostName(is.Org, is.Repo, is.Number)); p.Status.Title != "Renamed" {
		t.Errorf("title = %q", p.Status.Title)
	}
}

// staleReader is a cache that still has post after it was deleted.
type staleReader struct {
	client.Reader
	post *v1.Post
}

func (r staleReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if p, ok := obj.(*v1.Post); ok && key.Name == r.post.Name {
		r.post.DeepCopyInto(p)
		return nil
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

// TestSyncStaleCacheKeepsRemovals: a new Syncer, with nothing remembered,
// whose cache still has a post that was deleted, as on a standby that takes
// over, gets search results showing the issue public after its repository
// went private. No update brings the post back, whether or not the labels
// differ. Only a direct read that finds the issue public again does.
func TestSyncStaleCacheKeepsRemovals(t *testing.T) {
	for i, tt := range []struct {
		name   string
		change func(is *github.Issue)
	}{
		{"same labels", func(is *github.Issue) { is.Title = "Renamed" }},
		{"labels differ", func(is *github.Issue) { is.Title, is.State = "Renamed", "closed" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := milo(t)
			gh := newFakeGitHub()
			src := testSource()
			is := testIssue(t, int32(i+1))
			gh.put(is)
			name := v1.PostName(is.Org, is.Repo, is.Number)
			syncIssue(t, newSyncer(c, gh), src, is, Created)
			cached := getPost(t, c, name)

			public := *is
			private := *is
			private.Visibility = "private"
			gh.put(&private)
			syncIssue(t, newSyncer(c, gh), src, is, Deleted)
			wantGone(t, c, name)

			// Search returns the issue as it was just before it went private.
			tt.change(&public)
			public.UpdatedAt = is.UpdatedAt.Add(time.Minute)
			if tt.name == "labels differ" && sameLabels(syncLabels(cached.Labels), Desired(&src.Spec, &public).Labels) {
				t.Fatal("the labels don't differ")
			}
			s := newSyncer(c, gh)
			s.Reader = staleReader{Reader: c, post: cached}
			res, err := s.Sync(context.Background(), src, []*github.Issue{&public})
			if err != nil || res[0] != Skipped {
				t.Fatalf("Sync() = %v, %v; want skipped", res, err)
			}
			wantGone(t, c, name)

			// A transfer's old post isn't brought back either.
			if res, err := s.markMoved(context.Background(), name, "elsewhere"); err != nil || res != Skipped {
				t.Fatalf("markMoved() = %v, %v; want skipped", res, err)
			}
			wantGone(t, c, name)

			// A direct read that finds the issue public again decides.
			gh.put(&public)
			syncIssue(t, s, src, &public, Created)
		})
	}
}

// replacePost deletes post name and, with recreate, creates it again under
// the same name, as another feedback-sync could.
func replacePost(t *testing.T, c client.Client, name string, recreate func()) {
	t.Helper()
	post := getPost(t, c, name)
	if err := c.Delete(context.Background(), post); err != nil {
		t.Fatal(err)
	}
	wantGone(t, c, name)
	recreate()
	if getPost(t, c, name).UID == post.UID {
		t.Fatal("the post wasn't replaced")
	}
}

// interceptStatus calls before ahead of the first status apply through the
// returned client.
func interceptStatus(t *testing.T, before func()) client.Client {
	t.Helper()
	milo(t)
	wc, err := client.NewWithWatch(envCfg.Config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	return interceptor.NewClient(wc, interceptor.Funcs{
		SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
			once.Do(before)
			return c.SubResource(sub).Apply(ctx, obj, opts...)
		},
	})
}

// TestSyncStatusPinned: a status apply ignores metadata.uid,
// so it would write to whatever post has the name. A post deleted and
// created again since feedback-sync read it keeps its own status.
func TestSyncStatusPinned(t *testing.T) {
	ctx := context.Background()

	// The cache still has the old post, and the labels are unchanged, so
	// only the status is applied.
	t.Run("stale-labels-same", func(t *testing.T) {
		c := milo(t)
		gh := newFakeGitHub()
		src := testSource()
		is := testIssue(t, 1)
		gh.put(is)
		name := v1.PostName(is.Org, is.Repo, is.Number)
		syncIssue(t, newSyncer(c, gh), src, is, Created)
		cached := getPost(t, c, name)

		newer := *is
		newer.Title, newer.UpdatedAt = "Newer", is.UpdatedAt.Add(2*time.Minute)
		replacePost(t, c, name, func() {
			gh.put(&newer)
			syncIssue(t, newSyncer(c, gh), src, &newer, Created)
		})
		recreated := getPost(t, c, name)

		// Search returns a read from between the two.
		stale := *is
		stale.Title, stale.UpdatedAt = "Stale", is.UpdatedAt.Add(time.Minute)
		s := newSyncer(c, gh)
		s.Reader = staleReader{Reader: c, post: cached}
		if _, err := s.Sync(ctx, src, []*github.Issue{&stale}); err != nil {
			t.Fatalf("Sync(): %v", err)
		}
		got := getPost(t, c, name)
		if got.UID != recreated.UID || got.Status.Title != "Newer" {
			t.Errorf("post %s has title %q, want the recreated post's %q", got.UID, got.Status.Title, "Newer")
		}
	})

	// The post the cache has changed since, as when the operator counted a
	// vote: it is still the same post, so the status is written.
	t.Run("changed-since-read", func(t *testing.T) {
		c := milo(t)
		gh := newFakeGitHub()
		src := testSource()
		is := testIssue(t, 1)
		gh.put(is)
		name := v1.PostName(is.Org, is.Repo, is.Number)
		syncIssue(t, newSyncer(c, gh), src, is, Created)
		cached := getPost(t, c, name)
		patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"example.com/touched":"yes"}}}`))
		if err := c.Patch(ctx, getPost(t, c, name), patch); err != nil {
			t.Fatal(err)
		}

		newer := *is
		newer.Title, newer.UpdatedAt = "Newer", is.UpdatedAt.Add(time.Minute)
		s := newSyncer(c, gh)
		s.Reader = staleReader{Reader: c, post: cached}
		if res, err := s.Sync(ctx, src, []*github.Issue{&newer}); err != nil || res[0] != Updated {
			t.Fatalf("Sync() = %v, %v; want updated", res, err)
		}
		if got := getPost(t, c, name); got.UID != cached.UID || got.Status.Title != "Newer" {
			t.Errorf("post %s has title %q, want %q", got.UID, got.Status.Title, "Newer")
		}
	})

	// Marking a closed issue moved changes only the status when it was
	// closed as not planned, and its state label too when it shipped. With
	// the labels, the API server finds the uid doesn't match the new post.
	for _, reason := range []string{"not_planned", "completed"} {
		t.Run("stale-moved-"+strings.ReplaceAll(reason, "_", "-"), func(t *testing.T) {
			c := milo(t)
			gh := newFakeGitHub()
			src := testSource()
			is := testIssue(t, 1)
			is.State, is.StateReason = "closed", reason
			gh.put(is)
			name := v1.PostName(is.Org, is.Repo, is.Number)
			syncIssue(t, newSyncer(c, gh), src, is, Created)
			cached := getPost(t, c, name)
			replacePost(t, c, name, func() { syncIssue(t, newSyncer(c, gh), src, is, Created) })

			s := newSyncer(c, gh)
			s.Reader = staleReader{Reader: c, post: cached}
			if res, err := s.markMoved(ctx, name, "elsewhere"); err != nil || res != Skipped {
				t.Fatalf("markMoved() = %v, %v; want skipped", res, err)
			}
			if got := getPost(t, c, name); got.Status.MergedInto != "" {
				t.Errorf("the recreated post was marked merged into %q", got.Status.MergedInto)
			}
		})
	}

	// The post is replaced after its labels were applied and before its
	// status is.
	t.Run("replaced-mid-update", func(t *testing.T) {
		c := milo(t)
		gh := newFakeGitHub()
		src := testSource()
		is := testIssue(t, 1)
		gh.put(is)
		name := v1.PostName(is.Org, is.Repo, is.Number)
		syncIssue(t, newSyncer(c, gh), src, is, Created)

		s := newSyncer(interceptStatus(t, func() {
			replacePost(t, c, name, func() { syncIssue(t, newSyncer(c, gh), src, is, Created) })
		}), gh)
		if res, err := s.markMoved(ctx, name, "elsewhere"); err != nil || res != Skipped {
			t.Fatalf("markMoved() = %v, %v; want skipped", res, err)
		}
		if got := getPost(t, c, name); got.Status.MergedInto != "" || got.Status.State == v1.PostStateClosed {
			t.Errorf("the recreated post is %s, merged into %q; want it as synced", got.Status.State, got.Status.MergedInto)
		}
	})

	// The post a create applied labels to is replaced before its status is
	// applied.
	t.Run("replaced-on-create", func(t *testing.T) {
		c := milo(t)
		gh := newFakeGitHub()
		src := testSource()
		is := testIssue(t, 1)
		gh.put(is)
		name := v1.PostName(is.Org, is.Repo, is.Number)

		s := newSyncer(interceptStatus(t, func() {
			replacePost(t, c, name, func() {
				if err := c.Create(ctx, &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
					t.Fatal(err)
				}
			})
		}), gh)
		if res, err := s.SyncIssue(ctx, src, is.Repo, is.Number); !errors.Is(err, errGone) {
			t.Fatalf("SyncIssue() = %v, %v; want the post gone", res, err)
		}
		if got := getPost(t, c, name); got.Status.GitHub != nil {
			t.Errorf("the recreated post has the status of %s", got.Status.GitHub.URL)
		}
	})
}

// notFoundReader is a cache that hasn't seen anything yet.
type notFoundReader struct{}

func (notFoundReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	return apierrors.NewNotFound(v1.SchemeGroupVersion.WithResource("posts").GroupResource(), key.Name)
}

func (notFoundReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return nil
}

func TestSyncNeverCreatesANonMatchingPost(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	s := newSyncer(c, gh)
	is := testIssue(t, 3)
	is.Visibility = "private"
	gh.put(is)
	syncIssue(t, s, testSource(), is, Skipped)
	wantGone(t, c, v1.PostName(is.Org, is.Repo, is.Number))
}

// TestSyncProjectInAnotherOrg reads the status of a milo-os issue from the
// datum-cloud project through the datum-cloud installation.
func TestSyncProjectInAnotherOrg(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	s := newSyncer(c, gh)
	src := testSource()
	src.Spec.GitHub.Org = "milo-os"
	src.Spec.GitHub.Issues = v1.IssueSelector{IssueTypes: []string{"Feature"}, ExcludeLabels: []string{"feedback:hide"}}
	is := testIssue(t, 8)
	is.Org, is.IssueType, is.ProjectItems = "milo-os", "Feature", nil
	gh.put(is)
	gh.projects[is.ID] = []github.ProjectItem{{Owner: "datum-cloud", Number: 22, Status: "On Deck"}}

	syncIssue(t, s, src, is, Created)
	p := getPost(t, c, v1.PostName("milo-os", is.Repo, is.Number))
	if p.Status.State != v1.PostStateOnDeck || p.Labels[v1.LabelOrg] != "milo-os" {
		t.Errorf("state = %s, labels %v; want on-deck from the datum-cloud project", p.Status.State, p.Labels)
	}
	if !slices.Equal(gh.reads, []string{"datum-cloud"}) {
		t.Errorf("ProjectItems read through %v, want the datum-cloud installation", gh.reads)
	}

	// An issue whose project items GitHub refuses isn't synced as if it
	// weren't on the project; the others still are.
	refused := testIssue(t, 9)
	refused.Org, refused.IssueType, refused.ProjectItems = "milo-os", "Feature", nil
	gh.refused = map[string]bool{refused.ID: true}
	other := *is
	other.Title = "Renamed"
	results, err := s.Sync(context.Background(), src, []*github.Issue{refused, &other})
	if _, ok := errors.AsType[*github.IncompleteError](err); !ok || !slices.Equal(results, []Result{"", Updated}) {
		t.Errorf("Sync() = %v, %v; want the refused issue to fail and the other updated", results, err)
	}
	var none v1.Post
	if err := c.Get(context.Background(), client.ObjectKey{Name: v1.PostName("milo-os", refused.Repo, refused.Number)}, &none); !apierrors.IsNotFound(err) {
		t.Errorf("post for the refused issue: %v, want not found", err)
	}

	// An issue the project owner's installation doesn't return keeps its
	// post's state rather than reading as off the project.
	gh.refused = nil
	gh.unreturned = map[string]bool{is.ID: true}
	results, err = s.Sync(context.Background(), src, []*github.Issue{&other})
	if err == nil || !slices.Equal(results, []Result{""}) {
		t.Errorf("Sync() = %v, %v; want a failure for the unreturned issue", results, err)
	}
	if p := getPost(t, c, v1.PostName("milo-os", is.Repo, is.Number)); p.Status.State != v1.PostStateOnDeck {
		t.Errorf("state = %s, want on-deck kept", p.Status.State)
	}
}

func TestIssueRef(t *testing.T) {
	tests := []struct {
		post   v1.Post
		repo   string
		number int32
		ok     bool
	}{
		{v1.Post{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud.enhancements.912"}}, "enhancements", 912, true},
		{v1.Post{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud.docs.example.com.4"}}, "docs.example.com", 4, true},
		{v1.Post{ObjectMeta: metav1.ObjectMeta{Name: "x"}, Status: v1.PostStatus{GitHub: &v1.GitHubIssue{Repository: "Infra", Number: 3}}}, "Infra", 3, true},
		{v1.Post{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud.enhancements"}}, "", 0, false},
		{v1.Post{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud.enhancements.x"}}, "", 0, false},
		{v1.Post{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud..9"}}, "", 0, false},
	}
	for _, tt := range tests {
		repo, n, ok := IssueRef(&tt.post)
		if repo != tt.repo || n != tt.number || ok != tt.ok {
			t.Errorf("IssueRef(%s) = %q, %d, %v; want %q, %d, %v", tt.post.Name, repo, n, ok, tt.repo, tt.number, tt.ok)
		}
	}
}
