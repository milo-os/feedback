package githubsync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// Write-back is feedback-sync's only writing to GitHub: IssueWriter creates
// the issue for an approved submission, and VotesWriter sets the project's
// votes field to each post's total.

// WriteBackFieldManager applies a review's issue and issueRequestedAt, and
// a post's feedback.miloapis.com/submission annotation.
const WriteBackFieldManager = "feedback-sync-writeback"

// DefaultVotesInterval is the least time between two writes of one post's
// votes.
const DefaultVotesInterval = time.Minute

// reviewIssueIndex indexes SubmissionReviews by the post of the issue
// created for them.
const reviewIssueIndex = "status.issue.post"

var writeBacks = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "feedback_sync_writeback_total",
	Help: "Writes to GitHub, by kind (issue, votes) and result (created, found, updated, failed).",
}, []string{"kind", "result"})

func init() {
	metrics.Registry.MustRegister(writeBacks)
}

// Writer is the GitHub API write-back uses.
type Writer interface {
	// InstallationID returns the app's installation on org.
	InstallationID(ctx context.Context, org string) (int64, error)
	IssueTarget(ctx context.Context, installationID int64, owner, repo, issueType string) (*github.IssueTarget, error)
	RecentIssues(ctx context.Context, installationID int64, owner, repo string, since time.Time) ([]github.CreatedIssue, error)
	CreateIssue(ctx context.Context, installationID int64, t *github.IssueTarget, title, body string) (*github.CreatedIssue, error)
	Project(ctx context.Context, installationID int64, owner string, number int32, votesField string) (*github.Project, error)
	AddToProject(ctx context.Context, installationID int64, projectID, issueID string) (string, error)
	ProjectVotes(ctx context.Context, installationID int64, owner, repo string, number int32, projectOwner string, projectNumber int32, votesField string) (*github.ProjectVotes, error)
	SetVotes(ctx context.Context, installationID int64, projectID, itemID, fieldID string, votes float64) error
}

// IssueTarget implements Writer.
func (a App) IssueTarget(ctx context.Context, installationID int64, owner, repo, issueType string) (*github.IssueTarget, error) {
	return a.Client(installationID).IssueTarget(ctx, owner, repo, issueType)
}

// RecentIssues implements Writer.
func (a App) RecentIssues(ctx context.Context, installationID int64, owner, repo string, since time.Time) ([]github.CreatedIssue, error) {
	return a.Client(installationID).RecentIssues(ctx, owner, repo, since)
}

// CreateIssue implements Writer.
func (a App) CreateIssue(ctx context.Context, installationID int64, t *github.IssueTarget, title, body string) (*github.CreatedIssue, error) {
	return a.Client(installationID).CreateIssue(ctx, t, title, body)
}

// Project implements Writer.
func (a App) Project(ctx context.Context, installationID int64, owner string, number int32, votesField string) (*github.Project, error) {
	return a.Client(installationID).Project(ctx, owner, number, votesField)
}

// AddToProject implements Writer.
func (a App) AddToProject(ctx context.Context, installationID int64, projectID, issueID string) (string, error) {
	return a.Client(installationID).AddToProject(ctx, projectID, issueID)
}

// ProjectVotes implements Writer.
func (a App) ProjectVotes(ctx context.Context, installationID int64, owner, repo string, number int32, projectOwner string, projectNumber int32, votesField string) (*github.ProjectVotes, error) {
	return a.Client(installationID).ProjectVotes(ctx, owner, repo, number, projectOwner, projectNumber, votesField)
}

// SetVotes implements Writer.
func (a App) SetVotes(ctx context.Context, installationID int64, projectID, itemID, fieldID string, votes float64) error {
	return a.Client(installationID).SetVotes(ctx, projectID, itemID, fieldID, votes)
}

// writeBackSelected reports whether staff can choose the source's
// repository repo for an approved submission's issue, as far as its spec
// says.
func writeBackSelected(src *v1.GitHubSource, repo string) bool {
	return src.WriteBack != nil && repositorySelected(src.Repositories, repo) && repositorySelected(src.WriteBack.Repositories, repo)
}

// writeBackRepositories lists the repositories staff can choose for an
// approved submission's issue. There are none when write-back is off, the
// source doesn't opt in, or it doesn't sync the issue type, as the issue
// would never become a post.
func (r *SourceReconciler) writeBackRepositories(ctx context.Context, src *v1.FeedbackSource) ([]string, error) {
	gh := &src.Spec.GitHub
	if r.WriteBackIssueType == "" || gh.WriteBack == nil || !containsFold(gh.Issues.IssueTypes, r.WriteBackIssueType) {
		return nil, nil
	}
	repos, err := r.Syncer.GitHub.IssueRepositories(ctx, gh.InstallationID, gh.Org)
	if err != nil {
		return nil, fmt.Errorf("listing the repositories of %s: %w", gh.Org, err)
	}
	var out []string
	for _, repo := range repos {
		if containsFold(repo.IssueTypes, r.WriteBackIssueType) && writeBackSelected(gh, repo.Name) {
			out = append(out, repo.Name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// IssueWriter creates the GitHub issue for each approved submission: in the
// repository the review names, or Repository, of IssueType, from the review's public title and body, with
// a footer linking to the submission in the staff portal and nothing else
// about it. It records the issue on the review's status.issue, then
// annotates the post synced from it with the submission's name, which the
// operator waits for to link the submission to the post, and adds the
// issue to the project of the repository's FeedbackSource with no Status.
// The last two don't wait on each other.
//
// Creating the issue is safe to retry. Before the first attempt the review
// gets status.issueRequestedAt; every attempt first looks through the
// issues created in that repository since then for one an app opened whose
// body ends with the submission's marker, and records that one instead.
// The listing it reads is up to date as soon as an issue is created,
// unlike search. Within one process, an issue created is also remembered
// until the cache shows it recorded.
type IssueWriter struct {
	Client client.Client
	GitHub Writer
	// Repository is "<org>/<repo>", for reviews that name none. Its org
	// must have a FeedbackSource.
	Repository string
	// IssueType is the issue type the issues get.
	IssueType string
	// SubmissionURL is the staff portal's URL for a submission, with
	// "{name}" for its name. Empty leaves the link out of the footer.
	SubmissionURL string
	// Now defaults to time.Now.
	Now func() time.Time

	mu sync.Mutex
	// created holds issues created and not yet seen recorded in the
	// cache, by review UID: a reconcile from a cache that hasn't caught up
	// with the record still finds them, however far behind GitHub's
	// listing is.
	created map[types.UID]*github.CreatedIssue
	// added holds project items added and not yet seen recorded, by review
	// UID, so a stale cache doesn't add the issue again.
	added map[types.UID]string
}

func (w *IssueWriter) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// submissionMarker is the hidden marker an approved submission's issue
// carries, so a retry can find it.
func submissionMarker(name string) string {
	return "<!-- feedback.miloapis.com/submission: " + name + " -->"
}

// issueBody is the body of an approved submission's issue: the public body,
// then a footer.
func (w *IssueWriter) issueBody(review *v1.SubmissionReview) string {
	footer := "_Submitted through Datum's feedback service._"
	if w.SubmissionURL != "" {
		url := strings.ReplaceAll(w.SubmissionURL, "{name}", review.Name)
		footer = fmt.Sprintf("_Submitted through Datum's feedback service. [View the submission](%s) (staff only)._", url)
	}
	body := markers.ReplaceAllString(review.Spec.PublicBody, "")
	return strings.TrimRight(body, "\n") + "\n\n---\n\n" + footer + "\n" + submissionMarker(review.Name) + "\n"
}

// markers matches submission markers, which issueBody strips from a public
// body so only the footer's can match.
var markers = regexp.MustCompile(`<!--\s*feedback\.miloapis\.com/submission:[^>]*-->`)

// Reconcile implements reconcile.Reconciler.
func (w *IssueWriter) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	var review v1.SubmissionReview
	if err := w.Client.Get(ctx, req.NamespacedName, &review); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if review.DeletionTimestamp != nil || review.Spec.Decision != v1.ReviewDecisionApproved {
		return ctrl.Result{}, nil
	}
	if review.Status.Issue != nil {
		// The cache has the issue now, so the process needn't remember it.
		w.mu.Lock()
		delete(w.created, review.UID)
		if review.Status.Issue.ProjectItem != "" {
			delete(w.added, review.UID)
		}
		w.mu.Unlock()
		// Linking the post doesn't wait for the project: adding to it can
		// fail for as long as the app lacks Projects write access.
		err := w.annotatePost(ctx, &review)
		perr := w.addToProject(ctx, &review)
		if rl, ok := errors.AsType[*github.RateLimitError](perr); ok && err == nil {
			return ctrl.Result{RequeueAfter: max(time.Until(rl.RetryAt), time.Second)}, nil
		}
		return ctrl.Result{}, errors.Join(err, perr)
	}
	target := cmp.Or(review.Spec.Repository, w.Repository)
	org, repo, ok := strings.Cut(target, "/")
	if !ok {
		return ctrl.Result{}, fmt.Errorf("write-back repository %q isn't <org>/<repo>", target)
	}
	var src v1.FeedbackSource
	if err := w.Client.Get(ctx, client.ObjectKey{Name: strings.ToLower(org)}, &src); err != nil {
		return ctrl.Result{}, fmt.Errorf("reading the FeedbackSource for %s: %w", org, err)
	}
	if review.Spec.Repository != "" {
		// Admission checked this when staff decided. Check again here, next
		// to the write, so nothing is ever created in an org that doesn't
		// opt in.
		if !writeBackSelected(&src.Spec.GitHub, repo) {
			writeBacks.WithLabelValues("issue", "failed").Inc()
			return ctrl.Result{}, fmt.Errorf("the FeedbackSource for %s doesn't let approved submissions' issues be created in %s", org, target)
		}
		// Record the names as GitHub has them, however they were typed.
		org = src.Spec.GitHub.Org
		if i := slices.IndexFunc(src.Status.WriteBackRepositories, func(r string) bool { return strings.EqualFold(r, repo) }); i >= 0 {
			repo = src.Status.WriteBackRepositories[i]
		}
	}
	inst := src.Spec.GitHub.InstallationID

	// Claim first, so a retry knows where to look.
	if review.Status.IssueRequestedAt == nil {
		at := metav1.NewTime(w.now().UTC().Truncate(time.Second))
		err := w.applyReview(ctx, &review, map[string]any{"issueRequestedAt": at.Format(time.RFC3339)})
		if errors.Is(err, errGone) {
			return ctrl.Result{}, nil
		}
		// The status change triggers the next reconcile.
		return ctrl.Result{}, err
	}

	issue, result, err := w.findOrCreate(ctx, &review, inst, org, repo)
	if rl, ok := errors.AsType[*github.RateLimitError](err); ok {
		writeBacks.WithLabelValues("issue", "failed").Inc()
		return ctrl.Result{RequeueAfter: max(time.Until(rl.RetryAt), time.Second)}, nil
	}
	if err != nil {
		writeBacks.WithLabelValues("issue", "failed").Inc()
		return ctrl.Result{}, err
	}
	err = w.applyReview(ctx, &review, map[string]any{"issue": issueStatus(&v1.SubmissionIssue{
		Org: org, Repository: repo, Number: issue.Number, URL: issue.URL, ID: issue.ID,
	})})
	if errors.Is(err, errGone) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	writeBacks.WithLabelValues("issue", result).Inc()
	log.Info("Recorded the issue for an approved submission", "submission", review.Name, "issue", issue.URL, "result", result)
	// The status change triggers annotating the post and adding the issue
	// to the project.
	return ctrl.Result{}, nil
}

// issueStatus is status.issue as applied.
func issueStatus(is *v1.SubmissionIssue) map[string]any {
	out := map[string]any{"org": is.Org, "repository": is.Repository, "number": int64(is.Number), "url": is.URL}
	if is.ID != "" {
		out["id"] = is.ID
	}
	if is.ProjectItem != "" {
		out["projectItem"] = is.ProjectItem
	}
	return out
}

// findOrCreate returns the issue created for review: one this process
// created and hasn't recorded, one found among the issues created since
// the review's issueRequestedAt, or a new one. result is "created" or
// "found".
func (w *IssueWriter) findOrCreate(ctx context.Context, review *v1.SubmissionReview, inst int64, org, repo string) (*github.CreatedIssue, string, error) {
	w.mu.Lock()
	issue := w.created[review.UID]
	w.mu.Unlock()
	if issue != nil {
		return issue, "created", nil
	}
	// A minute of slack for clock skew between Milo and GitHub.
	since := review.Status.IssueRequestedAt.Add(-time.Minute)
	recent, err := w.GitHub.RecentIssues(ctx, inst, org, repo, since)
	if err != nil {
		return nil, "", fmt.Errorf("listing the issues created in %s/%s since %s: %w", org, repo, since.UTC().Format(time.RFC3339), err)
	}
	marker := submissionMarker(review.Name)
	for i := range recent {
		// The marker ends the body write-back writes; the public body
		// can't carry one (issueBody strips them).
		if recent[i].ByBot && strings.HasSuffix(strings.TrimRight(recent[i].Body, " \t\r\n"), marker) {
			return &recent[i], "found", nil
		}
	}
	target, err := w.GitHub.IssueTarget(ctx, inst, org, repo, w.IssueType)
	if err != nil {
		return nil, "", fmt.Errorf("looking up %s/%s and its %q issue type: %w", org, repo, w.IssueType, err)
	}
	issue, err = w.GitHub.CreateIssue(ctx, inst, target, review.Spec.PublicTitle, w.issueBody(review))
	if err != nil {
		return nil, "", fmt.Errorf("creating the issue for submission %s: %w", review.Name, err)
	}
	w.mu.Lock()
	if w.created == nil {
		w.created = map[types.UID]*github.CreatedIssue{}
	}
	w.created[review.UID] = issue
	w.mu.Unlock()
	logf.FromContext(ctx).Info("Created the issue for an approved submission", "submission", review.Name, "issue", issue.URL)
	return issue, "created", nil
}

// addToProject adds the review's recorded issue to its source's project,
// through the project owner's installation, with no Status, and records
// the item. Adding an issue already there is a no-op on GitHub.
func (w *IssueWriter) addToProject(ctx context.Context, review *v1.SubmissionReview) error {
	is := review.Status.Issue
	if is.ProjectItem != "" || is.ID == "" {
		return nil
	}
	var src v1.FeedbackSource
	err := w.Client.Get(ctx, client.ObjectKey{Name: strings.ToLower(is.Org)}, &src)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	p := src.Spec.GitHub.Project
	if p == nil {
		return nil
	}
	w.mu.Lock()
	item, ok := w.added[review.UID]
	w.mu.Unlock()
	if ok {
		return w.recordItem(ctx, review, item)
	}
	inst, err := w.GitHub.InstallationID(ctx, p.Owner)
	if err != nil {
		return err
	}
	proj, err := w.GitHub.Project(ctx, inst, p.Owner, p.Number, "")
	if err != nil {
		return fmt.Errorf("looking up project %s/%d: %w", p.Owner, p.Number, err)
	}
	item, err = w.GitHub.AddToProject(ctx, inst, proj.ID, is.ID)
	if err != nil {
		return fmt.Errorf("adding %s to project %s/%d: %w", is.URL, p.Owner, p.Number, err)
	}
	w.mu.Lock()
	if w.added == nil {
		w.added = map[types.UID]string{}
	}
	w.added[review.UID] = item
	w.mu.Unlock()
	return w.recordItem(ctx, review, item)
}

// recordItem records the issue's project item on the review.
func (w *IssueWriter) recordItem(ctx context.Context, review *v1.SubmissionReview, item string) error {
	added := *review.Status.Issue
	added.ProjectItem = item
	err := w.applyReview(ctx, review, map[string]any{"issue": issueStatus(&added)})
	if errors.Is(err, errGone) {
		return nil
	}
	return err
}

// applyReview applies status fields to the review it read, as
// WriteBackFieldManager. An apply drops the fields its manager applied
// before and leaves out, so the claim is applied again with the issue.
func (w *IssueWriter) applyReview(ctx context.Context, review *v1.SubmissionReview, status map[string]any) error {
	if at := review.Status.IssueRequestedAt; at != nil {
		status["issueRequestedAt"] = at.UTC().Format(time.RFC3339)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "SubmissionReview",
		"metadata":   map[string]any{"name": review.Name},
		"status":     status,
	}}
	if err := applyStatusTo(ctx, w.Client, u, review.UID, review.ResourceVersion, WriteBackFieldManager); err != nil {
		return fmt.Errorf("applying the status of submission review %s: %w", review.Name, err)
	}
	return nil
}

// annotatePost annotates the post of the review's issue with the
// submission's name, once it has synced.
func (w *IssueWriter) annotatePost(ctx context.Context, review *v1.SubmissionReview) error {
	is := review.Status.Issue
	name := v1.PostName(is.Org, is.Repository, is.Number)
	var post v1.Post
	err := w.Client.Get(ctx, client.ObjectKey{Name: name}, &post)
	if apierrors.IsNotFound(err) {
		// Its creation triggers this again.
		return nil
	}
	if err != nil || post.DeletionTimestamp != nil || post.Annotations[v1.FromSubmissionAnnotation] == review.Name {
		return err
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "Post",
		"metadata": map[string]any{
			"name":        name,
			"uid":         string(post.UID),
			"annotations": map[string]any{v1.FromSubmissionAnnotation: review.Name},
		},
	}}
	err = w.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(WriteBackFieldManager), client.ForceOwnership)
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		// Gone or replaced since it was read; an event follows.
		return nil
	}
	if err != nil {
		return fmt.Errorf("annotating post %s with submission %s: %w", name, review.Name, err)
	}
	logf.FromContext(ctx).Info("Linked a post to its submission", "post", name, "submission", review.Name)
	return nil
}

// SetupWithManager reconciles approved reviews, and reviews whose issue's
// post changes.
func (w *IssueWriter) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1.SubmissionReview{}, reviewIssueIndex, func(o client.Object) []string {
		if is := o.(*v1.SubmissionReview).Status.Issue; is != nil {
			return []string{v1.PostName(is.Org, is.Repository, is.Number)}
		}
		return nil
	}); err != nil {
		return err
	}
	approved := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.(*v1.SubmissionReview).Spec.Decision == v1.ReviewDecisionApproved
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("writeback-issue").
		For(&v1.SubmissionReview{}, builder.WithPredicates(approved)).
		Watches(&v1.Post{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			var reviews v1.SubmissionReviewList
			if err := mgr.GetClient().List(ctx, &reviews, client.MatchingFields{reviewIssueIndex: o.GetName()}); err != nil {
				logf.FromContext(ctx).Error(err, "Listing the reviews of a post's issue", "post", o.GetName())
				return nil
			}
			out := make([]reconcile.Request, 0, len(reviews.Items))
			for _, r := range reviews.Items {
				out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: r.Name}})
			}
			return out
		})).
		Complete(w)
}

// VotesWriter sets each post's votes field on its source's project to the
// post's votes.total, when the source names a votesField and the issue is
// on the project, at most once per Interval per post. It reads the field
// before writing, and writes only a value that differs; a total of 0 needs
// no write while the field is empty.
type VotesWriter struct {
	Client client.Client
	GitHub Writer
	// Interval defaults to DefaultVotesInterval.
	Interval time.Duration
	// Now defaults to time.Now.
	Now func() time.Time

	mu sync.Mutex
	// written is the value each post's field is known to have.
	written map[string]int32
	// last is when each post's field was last written.
	last map[string]time.Time
	// projects caches project and field IDs, by "<owner>/<number>/<field>".
	projects map[string]*github.Project
}

func (w *VotesWriter) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// Reconcile implements reconcile.Reconciler.
func (w *VotesWriter) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var post v1.Post
	if err := w.Client.Get(ctx, req.NamespacedName, &post); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	gh := post.Status.GitHub
	if post.DeletionTimestamp != nil || post.Status.MergedInto != "" || gh == nil {
		return ctrl.Result{}, nil
	}
	total := post.Status.Votes.Total
	w.mu.Lock()
	known, ok := w.written[post.Name]
	last := w.last[post.Name]
	w.mu.Unlock()
	if ok && known == total {
		return ctrl.Result{}, nil
	}
	var src v1.FeedbackSource
	err := w.Client.Get(ctx, client.ObjectKey{Name: strings.ToLower(gh.Org)}, &src)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	p := src.Spec.GitHub.Project
	if p == nil || p.VotesField == "" {
		return ctrl.Result{}, nil
	}
	if wait := last.Add(orDefault(w.Interval, DefaultVotesInterval)).Sub(w.now()); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	res, err := w.write(ctx, &post, p, total)
	if rl, ok := errors.AsType[*github.RateLimitError](err); ok {
		writeBacks.WithLabelValues("votes", "failed").Inc()
		return ctrl.Result{RequeueAfter: max(time.Until(rl.RetryAt), time.Second)}, nil
	}
	if err != nil {
		writeBacks.WithLabelValues("votes", "failed").Inc()
		return ctrl.Result{}, fmt.Errorf("writing the votes of post %s: %w", post.Name, err)
	}
	if res != "" {
		writeBacks.WithLabelValues("votes", res).Inc()
	}
	return ctrl.Result{}, nil
}

// write sets the post's field to total if it differs, and reports
// "updated", or "" when it wrote nothing.
func (w *VotesWriter) write(ctx context.Context, post *v1.Post, p *v1.ProjectRef, total int32) (string, error) {
	gh := post.Status.GitHub
	inst, err := w.GitHub.InstallationID(ctx, p.Owner)
	if err != nil {
		return "", err
	}
	pv, err := w.GitHub.ProjectVotes(ctx, inst, gh.Org, gh.Repository, gh.Number, p.Owner, p.Number, p.VotesField)
	if errors.Is(err, github.ErrNotFound) || (err == nil && pv == nil) {
		// Gone, or not on the project: nothing to write to.
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if (pv.Votes == nil && total == 0) || (pv.Votes != nil && *pv.Votes == float64(total)) {
		w.remember(post.Name, total, false)
		return "", nil
	}
	proj, err := w.project(ctx, inst, p)
	if err != nil {
		return "", err
	}
	if err := w.GitHub.SetVotes(ctx, inst, pv.ProjectID, pv.ItemID, proj.VotesFieldID, float64(total)); err != nil {
		// The field may have been renamed or recreated: look it up again
		// next time.
		w.forgetProject(p)
		return "", err
	}
	w.remember(post.Name, total, true)
	logf.FromContext(ctx).V(1).Info("Wrote a post's votes to its project", "post", post.Name, "votes", total)
	return "updated", nil
}

func (w *VotesWriter) remember(post string, total int32, wrote bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.written == nil {
		w.written, w.last = map[string]int32{}, map[string]time.Time{}
	}
	w.written[post] = total
	if wrote {
		w.last[post] = w.now()
	}
}

func projectKey(p *v1.ProjectRef) string {
	return fmt.Sprintf("%s/%d/%s", strings.ToLower(p.Owner), p.Number, p.VotesField)
}

func (w *VotesWriter) forgetProject(p *v1.ProjectRef) {
	w.mu.Lock()
	delete(w.projects, projectKey(p))
	w.mu.Unlock()
}

// project returns the project's IDs, read once until a write with them
// fails.
func (w *VotesWriter) project(ctx context.Context, inst int64, p *v1.ProjectRef) (*github.Project, error) {
	k := projectKey(p)
	w.mu.Lock()
	cached := w.projects[k]
	w.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	proj, err := w.GitHub.Project(ctx, inst, p.Owner, p.Number, p.VotesField)
	if err != nil {
		return nil, fmt.Errorf("looking up project %s/%d and its %q field: %w", p.Owner, p.Number, p.VotesField, err)
	}
	w.mu.Lock()
	if w.projects == nil {
		w.projects = map[string]*github.Project{}
	}
	w.projects[k] = proj
	w.mu.Unlock()
	return proj, nil
}

// totalChanged passes posts as they are first seen, and updates that
// change votes.total.
var totalChanged = predicate.Funcs{
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		o, ok1 := e.ObjectOld.(*v1.Post)
		n, ok2 := e.ObjectNew.(*v1.Post)
		return ok1 && ok2 && o.Status.Votes.Total != n.Status.Votes.Total
	},
}

// SetupWithManager reconciles posts whose total changes, one at a time.
func (w *VotesWriter) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("writeback-votes").
		For(&v1.Post{}, builder.WithPredicates(totalChanged)).
		Complete(w)
}
