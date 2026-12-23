package githubsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// FieldManager is the field manager feedback-sync applies a post's labels and
// GitHub-derived status with. An apply drops the fields its manager applied
// before and left out, so any other sync writer (vote counts, releases)
// needs a manager of its own, and none may share one with the operator.
const FieldManager = "feedback-sync"

// ReactionsFieldManager is the field manager the 👍 sweep applies a post's
// status.votes.github and githubReactions with.
const ReactionsFieldManager = "feedback-sync-reactions"

// GitHub is what Syncer reads from GitHub.
type GitHub interface {
	// Issue reads one issue through the installation. It returns
	// github.ErrNotFound when the issue or its repository is gone or can't
	// be seen.
	Issue(ctx context.Context, installationID int64, owner, repo string, number int32, statusField string) (*github.Issue, error)
	// ProjectItems reads issues' project items through the app's
	// installation on org.
	ProjectItems(ctx context.Context, org string, ids []string, statusField string) (map[string][]github.ProjectItem, error)
	// SearchIssues returns every issue matching an issue search.
	SearchIssues(ctx context.Context, installationID int64, query, statusField string, now time.Time) ([]github.Issue, error)
	// RateLimit is the installation's rate limit after its last request,
	// or nil before any.
	RateLimit(installationID int64) *github.RateLimit
	// InstallationID returns the app's installation on org.
	InstallationID(ctx context.Context, org string) (int64, error)
	// IssueByNodeID finds an issue by its GraphQL node ID through the
	// installation. It returns github.ErrNotFound when there is no such
	// issue or the installation can't see it.
	IssueByNodeID(ctx context.Context, installationID int64, id string) (*github.IssueRef, error)
	// IssueSummaries reads the state, update time and 👍 count of issues
	// through the installation, in the order of refs. An issue GitHub
	// didn't return is nil.
	IssueSummaries(ctx context.Context, installationID int64, refs []github.IssueRef) ([]*github.IssueSummary, error)
	// ThumbsUp reads an issue's 👍 reactions through the installation. It
	// returns github.ErrNotFound as Issue does.
	ThumbsUp(ctx context.Context, installationID int64, owner, repo string, number int32) (*github.Reactions, error)
	// Milestone reads one milestone and the issues on it through the
	// installation. It returns github.ErrNotFound when the milestone or
	// its repository is gone or can't be seen.
	Milestone(ctx context.Context, installationID int64, owner, repo string, number int32) (*github.Milestone, error)
	// Milestones lists a repository's milestones, open and closed, with the
	// issues on each. It returns github.ErrNotFound when the repository is
	// gone or can't be seen.
	Milestones(ctx context.Context, installationID int64, owner, repo string) ([]github.Milestone, error)
	// Discussion reads one discussion through the installation. It returns
	// github.ErrNotFound as Milestone does.
	Discussion(ctx context.Context, installationID int64, owner, repo string, number int32) (*github.Discussion, error)
	// DiscussionCategory lists the discussions in a repository's category,
	// named by slug or name. It returns github.ErrNotFound as Milestones
	// does.
	DiscussionCategory(ctx context.Context, installationID int64, owner, repo, category string) (*github.DiscussionCategory, error)
	// Repositories reads the name and visibility of repositories through
	// the installation, in the order of refs. A repository GitHub didn't
	// return is nil.
	Repositories(ctx context.Context, installationID int64, refs []github.RepositoryRef) ([]*github.Repository, error)
	// Work reads an issue's sub-issues, when subIssues is set, and the
	// pull requests that close it, through the installation. It returns
	// github.ErrNotFound as Issue does.
	Work(ctx context.Context, installationID int64, owner, repo string, number int32, statusField string, subIssues bool) (*github.Work, error)
	// File reads a text file from a repository's default branch through
	// the installation. It returns github.ErrNotFound when the file or its
	// repository is gone or can't be seen.
	File(ctx context.Context, installationID int64, owner, repo, path string) (*github.File, error)
	// ClosingIssues reads the issues each pull request closes through the
	// installation, in the order of refs.
	ClosingIssues(ctx context.Context, installationID int64, refs []github.PullRequestRef) ([][]github.IssueRef, error)
	// IssueRepositories lists the org's public repositories that can be
	// given issues, through the installation.
	IssueRepositories(ctx context.Context, installationID int64, org string) ([]github.IssueRepository, error)
}

// App adapts a github.App to GitHub.
type App struct{ *github.App }

// Issue implements GitHub.
func (a App) Issue(ctx context.Context, installationID int64, owner, repo string, number int32, statusField string) (*github.Issue, error) {
	return a.Client(installationID).Issue(ctx, owner, repo, number, statusField)
}

// ProjectItems implements GitHub.
func (a App) ProjectItems(ctx context.Context, org string, ids []string, statusField string) (map[string][]github.ProjectItem, error) {
	id, err := a.InstallationID(ctx, org)
	if err != nil {
		return nil, err
	}
	return a.Client(id).ProjectItems(ctx, ids, statusField)
}

// SearchIssues implements GitHub.
func (a App) SearchIssues(ctx context.Context, installationID int64, query, statusField string, now time.Time) ([]github.Issue, error) {
	return a.Client(installationID).SearchIssues(ctx, query, statusField, now)
}

// IssueByNodeID implements GitHub.
func (a App) IssueByNodeID(ctx context.Context, installationID int64, id string) (*github.IssueRef, error) {
	return a.Client(installationID).IssueByNodeID(ctx, id)
}

// IssueSummaries implements GitHub.
func (a App) IssueSummaries(ctx context.Context, installationID int64, refs []github.IssueRef) ([]*github.IssueSummary, error) {
	return a.Client(installationID).IssueSummaries(ctx, refs)
}

// ThumbsUp implements GitHub.
func (a App) ThumbsUp(ctx context.Context, installationID int64, owner, repo string, number int32) (*github.Reactions, error) {
	return a.Client(installationID).ThumbsUp(ctx, owner, repo, number)
}

// Milestone implements GitHub.
func (a App) Milestone(ctx context.Context, installationID int64, owner, repo string, number int32) (*github.Milestone, error) {
	return a.Client(installationID).Milestone(ctx, owner, repo, number)
}

// Milestones implements GitHub.
func (a App) Milestones(ctx context.Context, installationID int64, owner, repo string) ([]github.Milestone, error) {
	return a.Client(installationID).Milestones(ctx, owner, repo)
}

// Discussion implements GitHub.
func (a App) Discussion(ctx context.Context, installationID int64, owner, repo string, number int32) (*github.Discussion, error) {
	return a.Client(installationID).Discussion(ctx, owner, repo, number)
}

// DiscussionCategory implements GitHub.
func (a App) DiscussionCategory(ctx context.Context, installationID int64, owner, repo, category string) (*github.DiscussionCategory, error) {
	return a.Client(installationID).DiscussionCategory(ctx, owner, repo, category)
}

// Repositories implements GitHub.
func (a App) Repositories(ctx context.Context, installationID int64, refs []github.RepositoryRef) ([]*github.Repository, error) {
	return a.Client(installationID).Repositories(ctx, refs)
}

// Work implements GitHub.
func (a App) Work(ctx context.Context, installationID int64, owner, repo string, number int32, statusField string, subIssues bool) (*github.Work, error) {
	return a.Client(installationID).Work(ctx, owner, repo, number, statusField, subIssues)
}

// File implements GitHub.
func (a App) File(ctx context.Context, installationID int64, owner, repo, path string) (*github.File, error) {
	return a.Client(installationID).File(ctx, owner, repo, path)
}

// ClosingIssues implements GitHub.
func (a App) ClosingIssues(ctx context.Context, installationID int64, refs []github.PullRequestRef) ([][]github.IssueRef, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	return a.Client(installationID).ClosingIssues(ctx, refs)
}

// IssueRepositories implements GitHub.
func (a App) IssueRepositories(ctx context.Context, installationID int64, org string) ([]github.IssueRepository, error) {
	return a.Client(installationID).IssueRepositories(ctx, org)
}

// RateLimit implements GitHub.
func (a App) RateLimit(installationID int64) *github.RateLimit {
	return a.Client(installationID).RateLimit()
}

// Syncer writes posts from GitHub issues, and releases and changelog
// entries from milestones and discussions.
type Syncer struct {
	// Client writes to Milo.
	Client client.Client
	// Reader reads posts, usually from a cache. Defaults to Client.
	Reader client.Reader
	GitHub GitHub
	// Now defaults to time.Now.
	Now func() time.Time

	mu sync.Mutex
	// locks serialise syncing each post, release and changelog entry,
	// between sweeps and webhook events. Posts are keyed by name; releases
	// and changelog entries by name after a prefix, as a release can have
	// a post's name.
	locks map[string]*postLock
}

type postLock struct {
	mu   sync.Mutex
	refs int
}

// lock locks syncing the post name and returns its unlock.
func (s *Syncer) lock(name string) func() {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = map[string]*postLock{}
	}
	l := s.locks[name]
	if l == nil {
		l = &postLock{}
		s.locks[name] = l
	}
	l.refs++
	s.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		if l.refs--; l.refs == 0 {
			delete(s.locks, name)
		}
	}
}

// Result says what syncing an issue did to its post.
type Result string

const (
	// Created means a new post was created.
	Created Result = "created"
	// Updated means the post's labels or status were applied.
	Updated Result = "updated"
	// Unchanged means the post already matched the issue.
	Unchanged Result = "unchanged"
	// Deleted means the issue no longer matches and its post was deleted.
	Deleted Result = "deleted"
	// Skipped means the issue doesn't match and has no post, or belongs to
	// another org's source.
	Skipped Result = "skipped"
	// Moved means the issue was transferred and its post marked as merged
	// into the post for its new location.
	Moved Result = "moved"
)

func (s *Syncer) reader() client.Reader {
	if s.Reader != nil {
		return s.Reader
	}
	return s.Client
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func statusField(src *v1.FeedbackSource) string {
	if p := src.Spec.GitHub.Project; p != nil {
		return p.StatusField
	}
	return ""
}

// SyncIssue re-reads one issue from GitHub and makes its post match it:
// creates the post, applies changes to it, or deletes it when the issue no
// longer matches the source (a label removed, the repository made private or
// excluded, the issue or repository deleted). Sweeps and webhook consumers
// both sync items through here.
//
// A transferred issue keeps its old post, marked as merged into the post for
// its new location, so the operator moves its votes and follows there. The
// new location is synced too when it is in the source's org; another org's
// posts are left to that org's source. When the new location won't have a
// post (a private or excluded repository, or an org no source includes it
// from), the old post is deleted instead.
//
// Syncing a post is serialised with every other sync of it: see Sync.
func (s *Syncer) SyncIssue(ctx context.Context, src *v1.FeedbackSource, repo string, number int32) (Result, error) {
	defer s.lock(v1.PostName(src.Spec.GitHub.Org, repo, number))()
	return s.syncIssue(ctx, src, repo, number)
}

// syncIssue is SyncIssue with the post's lock held.
func (s *Syncer) syncIssue(ctx context.Context, src *v1.FeedbackSource, repo string, number int32) (Result, error) {
	org := src.Spec.GitHub.Org
	name := v1.PostName(org, repo, number)
	is, err := s.GitHub.Issue(ctx, src.Spec.GitHub.InstallationID, org, repo, number, statusField(src))
	if errors.Is(err, github.ErrNotFound) {
		return s.remove(ctx, name, "the issue no longer exists or can't be seen")
	}
	if err != nil {
		return "", fmt.Errorf("reading %s/%s#%d: %w", org, repo, number, err)
	}
	if v1.PostName(is.Org, is.Repo, is.Number) != name {
		// GitHub answers for a transferred issue from its new location.
		return s.syncMoved(ctx, src, name, is)
	}
	results, err := s.sync(ctx, src, []*github.Issue{is}, true, name)
	if err != nil {
		return "", err
	}
	return results[0], nil
}

// syncMoved handles an issue GitHub answered for from a new location. The
// result is the old post's, unless that post had nothing to do (it's gone,
// or was already marked moved), when it is the new location's.
func (s *Syncer) syncMoved(ctx context.Context, src *v1.FeedbackSource, name string, is *github.Issue) (Result, error) {
	target := v1.PostName(is.Org, is.Repo, is.Number)
	var targetRes Result
	if strings.EqualFold(is.Org, src.Spec.GitHub.Org) {
		results, err := s.sync(ctx, src, []*github.Issue{is}, true, name)
		if err != nil {
			return "", err
		}
		targetRes = results[0]
		if !kept(targetRes) {
			return s.remove(ctx, name, "the issue moved to a repository the source doesn't include")
		}
	} else {
		included, err := s.includedByItsSource(ctx, is)
		if err != nil {
			return "", err
		}
		if !included {
			return s.remove(ctx, name, fmt.Sprintf("the issue moved to %s, where no source includes it", is.Org))
		}
	}
	res, err := s.markMoved(ctx, name, target)
	if err != nil {
		return "", err
	}
	if res != Moved && targetRes != "" {
		return targetRes, nil
	}
	return res, nil
}

// includedByItsSource reports whether the FeedbackSource for an issue's org
// includes it, so it has a post or will have one after that source's next
// sweep.
func (s *Syncer) includedByItsSource(ctx context.Context, is *github.Issue) (bool, error) {
	var other v1.FeedbackSource
	err := s.reader().Get(ctx, client.ObjectKey{Name: strings.ToLower(is.Org)}, &other)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the %s FeedbackSource: %w", strings.ToLower(is.Org), err)
	}
	ok, _ := Match(&other.Spec.GitHub, is)
	return ok, nil
}

// kept reports whether a result leaves the issue with a post.
func kept(res Result) bool {
	return res == Created || res == Updated || res == Unchanged
}

// Sync makes the posts for issues already read from GitHub match them, as
// SyncIssue does for one. A sweep calls it with the issues a search
// returned. The results are in the order of issues. An issue that fails to
// sync has an empty result; the rest are still synced, and the errors are
// returned joined.
//
// The issues may be older than what other syncs have since read, and
// GitHub's search index lags behind changes: an issue whose repository was
// just made private can still be returned as public. So they never create
// a post. When the post doesn't exist, its issue is read again, as
// SyncIssue does, and that read decides. And no update creates one: an
// update applies only to the post it read, by UID, so a post the cache
// still has after it was deleted isn't brought back, and one created again
// under the same name isn't given the old one's status (see applyLabels and
// applyStatusTo). Neither needs anything remembered, so both hold in a new
// process.
//
// Each post's sync holds its lock, so another sync can't land between
// these checks and the write.
func (s *Syncer) Sync(ctx context.Context, src *v1.FeedbackSource, issues []*github.Issue) ([]Result, error) {
	return s.sync(ctx, src, issues, false, "")
}

// sync syncs issues. fresh says they were just read directly from GitHub,
// not from a search. The caller holds the lock of post locked, if any; sync
// takes every other post's.
func (s *Syncer) sync(ctx context.Context, src *v1.FeedbackSource, issues []*github.Issue, fresh bool, locked string) ([]Result, error) {
	refused, err := s.readProjectItems(ctx, src, issues)
	if refused == nil {
		return nil, err
	}
	results := make([]Result, len(issues))
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	for i, is := range issues {
		if err := ctx.Err(); err != nil {
			return results, errors.Join(append(errs, err)...)
		}
		if refused[is.ID] {
			// Without its project items, the issue's status is unknown.
			continue
		}
		res, err := s.syncLocked(ctx, src, is, fresh, locked)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		results[i] = res
	}
	return results, errors.Join(errs...)
}

// readProjectItems reads project items from the project owner's
// installation when the project belongs to another org: an installation
// only sees its own org's projects. It returns the IDs of issues whose items
// GitHub refused or didn't return, which mustn't be synced as if they
// weren't on the project, or nil if it couldn't read any.
func (s *Syncer) readProjectItems(ctx context.Context, src *v1.FeedbackSource, issues []*github.Issue) (map[string]bool, error) {
	refused := map[string]bool{}
	p := src.Spec.GitHub.Project
	if p == nil || strings.EqualFold(p.Owner, src.Spec.GitHub.Org) || len(issues) == 0 {
		return refused, nil
	}
	ids := make([]string, 0, len(issues))
	for _, is := range issues {
		ids = append(ids, is.ID)
	}
	items, err := s.GitHub.ProjectItems(ctx, p.Owner, ids, p.StatusField)
	if inc, ok := errors.AsType[*github.IncompleteError](err); ok {
		for _, id := range inc.IDs {
			refused[id] = true
		}
	} else if err != nil {
		return nil, fmt.Errorf("reading the %s project: %w", p.Owner, err)
	}
	var missing []string
	for _, is := range issues {
		if refused[is.ID] {
			continue
		}
		got, ok := items[is.ID]
		if !ok {
			refused[is.ID] = true
			missing = append(missing, fmt.Sprintf("%s/%s#%d", is.Org, is.Repo, is.Number))
			continue
		}
		is.ProjectItems = got
	}
	if len(missing) > 0 {
		err = errors.Join(err, fmt.Errorf("the %s installation didn't return %s", p.Owner, strings.Join(missing, ", ")))
	}
	if err != nil {
		return refused, fmt.Errorf("reading the %s project: %w", p.Owner, err)
	}
	return refused, nil
}

// syncLocked syncs one issue holding its post's lock, unless the caller
// already holds it.
func (s *Syncer) syncLocked(ctx context.Context, src *v1.FeedbackSource, is *github.Issue, fresh bool, locked string) (Result, error) {
	if name := v1.PostName(is.Org, is.Repo, is.Number); name != locked {
		defer s.lock(name)()
	}
	return s.syncOne(ctx, src, is, fresh)
}

func (s *Syncer) syncOne(ctx context.Context, src *v1.FeedbackSource, is *github.Issue, fresh bool) (Result, error) {
	name := v1.PostName(is.Org, is.Repo, is.Number)
	if !strings.EqualFold(is.Org, src.Spec.GitHub.Org) {
		// Another org's source owns this issue's post.
		return Skipped, nil
	}
	return s.write(ctx, src, is, name, fresh)
}

// write makes post name match is. fresh is as for sync.
func (s *Syncer) write(ctx context.Context, src *v1.FeedbackSource, is *github.Issue, name string, fresh bool) (Result, error) {
	var post v1.Post
	err := s.reader().Get(ctx, client.ObjectKey{Name: name}, &post)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("reading post %s: %w", name, err)
	}
	if exists && olderThanPost(is, &post) {
		// The post was synced from a newer read, as when a webhook read the
		// issue after a sweep's search did. Writing this one would undo it.
		logf.FromContext(ctx).V(1).Info("Skipping an issue read older than its post", "post", name)
		return Unchanged, nil
	}
	if ok, why := Match(&src.Spec.GitHub, is); !ok {
		if !exists {
			return Skipped, nil
		}
		return s.remove(ctx, name, why)
	}
	if !exists && !fresh {
		// Only a current read creates a post: search may still return an
		// issue that is no longer public.
		logf.FromContext(ctx).V(1).Info("Reading a new post's issue before creating it", "post", name)
		return s.syncIssue(ctx, src, is.Repo, is.Number)
	}
	want := Desired(&src.Spec, is)
	if !exists {
		return s.createWithWork(ctx, src, name, is, want)
	}
	if post.DeletionTimestamp != nil {
		return "", fmt.Errorf("post %s is being deleted; it is created again on the next sync", name)
	}

	res, err := s.update(ctx, &post, want.Labels, want.Status, Updated)
	if errors.Is(err, errGone) {
		// The cache still had a post that has since been deleted.
		if !fresh {
			// An older read can't bring it back: a current one decides.
			logf.FromContext(ctx).V(1).Info("Reading the issue of a post that is gone before creating it", "post", name)
			return s.syncIssue(ctx, src, is.Repo, is.Number)
		}
		return s.createWithWork(ctx, src, name, is, want)
	}
	if err != nil {
		return "", err
	}
	return s.withWork(ctx, src, name, is, workOf(&post.Status), res)
}

// createWithWork creates a post, then syncs the work behind it.
func (s *Syncer) createWithWork(ctx context.Context, src *v1.FeedbackSource, name string, is *github.Issue, want DesiredPost) (Result, error) {
	res, err := s.create(ctx, name, want)
	if err != nil {
		return "", err
	}
	return s.withWork(ctx, src, name, is, SyncedWork{}, res)
}

// update applies labels and status to post where they differ from them,
// and reports changed if it applied either. It only ever writes to post
// itself: if post is gone, or another post has its name, the error is
// errGone and nothing is written.
func (s *Syncer) update(ctx context.Context, post *v1.Post, labels map[string]string, st SyncedStatus, changed Result) (Result, error) {
	res := Unchanged
	rv := post.ResourceVersion
	if !sameLabels(syncLabels(post.Labels), labels) {
		got, err := s.applyLabels(ctx, post.Name, labels, post.UID)
		if err != nil {
			return "", err
		}
		rv = got.GetResourceVersion()
		res = changed
	}
	if !equality.Semantic.DeepEqual(fromPost(&post.Status), st) {
		if err := s.applyStatus(ctx, post.Name, st, post.UID, rv); err != nil {
			return "", err
		}
		res = changed
	}
	return res, nil
}

// olderThanPost reports whether an issue was read before the read its post
// was last synced from. GitHub's updatedAt has whole seconds, and a project
// Status change doesn't move it, so an equal time is synced.
func olderThanPost(is *github.Issue, post *v1.Post) bool {
	gh := post.Status.GitHub
	return gh != nil && is.UpdatedAt.UTC().Truncate(time.Second).Before(gh.UpdatedAt.Time)
}

// create creates the post by applying its labels, which keeps every field
// feedback-sync sets owned by its apply, then applies its status to the
// post the labels went to. The post may already exist when the read said it
// didn't (a stale cache, or another writer); it is Updated then.
func (s *Syncer) create(ctx context.Context, name string, want DesiredPost) (Result, error) {
	got, err := s.applyLabels(ctx, name, want.Labels, "")
	if err != nil {
		return "", err
	}
	if err := s.applyStatus(ctx, name, want.Status, got.GetUID(), got.GetResourceVersion()); err != nil {
		return "", err
	}
	if _, synced, _ := unstructured.NestedMap(got.Object, "status", "github"); synced {
		return Updated, nil
	}
	logf.FromContext(ctx).Info("Created post", "post", name)
	return Created, nil
}

// markMoved marks the post of a transferred issue as merged into the post
// for its new location, and closed. It keeps the rest of what sync wrote, so
// the post still describes the issue.
func (s *Syncer) markMoved(ctx context.Context, name, target string) (Result, error) {
	var post v1.Post
	err := s.reader().Get(ctx, client.ObjectKey{Name: name}, &post)
	if apierrors.IsNotFound(err) {
		return Skipped, nil
	}
	if err != nil {
		return "", fmt.Errorf("reading post %s: %w", name, err)
	}
	if post.DeletionTimestamp != nil {
		return Skipped, nil
	}
	labels := syncLabels(post.Labels)
	labels[v1.LabelState] = string(v1.PostStateClosed)
	labels[v1.SearchTenantLabel] = v1.SearchTenantRoot
	st := fromPost(&post.Status)
	st.State = v1.PostStateClosed
	st.MergedInto = target

	res, err := s.update(ctx, &post, labels, st, Moved)
	if errors.Is(err, errGone) {
		return Skipped, nil
	}
	if res == Moved {
		logf.FromContext(ctx).Info("Marked a transferred issue's post as merged", "post", name, "into", target)
	}
	return res, err
}

func (s *Syncer) labelMerged(ctx context.Context, name string) error {
	defer s.lock(name)()
	var post v1.Post
	if err := s.reader().Get(ctx, client.ObjectKey{Name: name}, &post); err != nil {
		return client.IgnoreNotFound(err)
	}
	if post.DeletionTimestamp != nil || post.Status.MergedInto == "" {
		return nil
	}
	labels := syncLabels(post.Labels)
	labels[v1.SearchTenantLabel] = v1.SearchTenantRoot
	_, err := s.update(ctx, &post, labels, fromPost(&post.Status), Updated)
	if errors.Is(err, errGone) {
		return nil
	}
	return err
}

// remove deletes a post that no longer matches, if there is one. The
// operator keeps its votes for 30 days in case it comes back.
func (s *Syncer) remove(ctx context.Context, name, why string) (Result, error) {
	var post v1.Post
	err := s.reader().Get(ctx, client.ObjectKey{Name: name}, &post)
	if apierrors.IsNotFound(err) {
		return Skipped, nil
	}
	if err != nil {
		return "", fmt.Errorf("reading post %s: %w", name, err)
	}
	if post.DeletionTimestamp != nil {
		return Deleted, nil
	}
	err = s.Client.Delete(ctx, &post, client.Preconditions{UID: &post.UID})
	if apierrors.IsNotFound(err) {
		return Skipped, nil
	}
	if err != nil {
		return "", fmt.Errorf("deleting post %s: %w", name, err)
	}
	logf.FromContext(ctx).Info("Deleted post", "post", name, "reason", why)
	return Deleted, nil
}

// syncLabels are the labels feedback-sync owns among a post's labels.
func syncLabels(labels map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range labels {
		if k == v1.LabelOrg || k == v1.LabelState || k == v1.SearchTenantLabel || strings.HasPrefix(k, v1.CategoryLabelPrefix) {
			out[k] = v
		}
	}
	return out
}

func sameLabels(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// applyLabels applies the labels feedback-sync owns to post name, and
// returns the post as the API server has it after the apply. An apply
// creates the post if it doesn't exist, so with uid it applies only to
// that post: the API server refuses it, rather than create the post, when
// the post is gone or another has its name (errGone).
func (s *Syncer) applyLabels(ctx context.Context, name string, labels map[string]string, uid types.UID) (*unstructured.Unstructured, error) {
	return s.applyLabelsTo(ctx, "Post", name, labels, uid)
}

// applyLabelsTo is applyLabels for an object of any feedback kind that
// feedback-sync writes: Post, Release or ChangelogEntry.
func (s *Syncer) applyLabelsTo(ctx context.Context, kind, name string, labels map[string]string, uid types.UID) (*unstructured.Unstructured, error) {
	l := make(map[string]any, len(labels))
	for k, v := range labels {
		l[k] = v
	}
	meta := map[string]any{"name": name, "labels": l}
	if uid != "" {
		meta["uid"] = string(uid)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       kind,
		"metadata":   meta,
	}}
	err := s.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(FieldManager), client.ForceOwnership)
	if uid != "" && uidRefused(err) {
		return nil, fmt.Errorf("applying labels to %s %s: %w: %w", kindName(kind), name, errGone, err)
	}
	if err != nil {
		return nil, fmt.Errorf("applying labels to %s %s: %w", kindName(kind), name, err)
	}
	return u, nil
}

// applyStatus applies st to post name, the one with uid and, when it was
// read, resourceVersion rv (see applyStatusTo).
func (s *Syncer) applyStatus(ctx context.Context, name string, st SyncedStatus, uid types.UID, rv string) error {
	now := metav1.NewTime(s.now().UTC().Truncate(time.Second))
	st.LastSyncedAt = &now
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	var status map[string]any
	if err := json.Unmarshal(raw, &status); err != nil {
		return err
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "Post",
		"metadata":   map[string]any{"name": name},
		"status":     status,
	}}
	if err := applyStatusTo(ctx, s.Client, u, uid, rv, FieldManager); err != nil {
		return fmt.Errorf("applying status to post %s: %w", name, err)
	}
	return nil
}

// DesiredPost is what feedback-sync writes to an issue's post.
type DesiredPost struct {
	Labels map[string]string
	Status SyncedStatus
}

// SyncedStatus is the part of a post's status that feedback-sync owns.
// The operator owns votes, delivery and conditions.
type SyncedStatus struct {
	Title      string          `json:"title,omitempty"`
	Summary    string          `json:"summary,omitempty"`
	BodyHTML   string          `json:"bodyHTML,omitempty"`
	State      v1.PostState    `json:"state,omitempty"`
	Categories []string        `json:"categories,omitempty"`
	Labels     []string        `json:"labels,omitempty"`
	IssueType  string          `json:"issueType,omitempty"`
	GitHub     *v1.GitHubIssue `json:"github,omitempty"`
	// MergedInto is set when the issue was transferred: the post for its
	// new location.
	MergedInto   string       `json:"mergedInto,omitempty"`
	LastSyncedAt *metav1.Time `json:"lastSyncedAt,omitempty"`
}

// fromPost is the synced part of a post's status, without lastSyncedAt, for
// comparing with what an issue wants.
func fromPost(st *v1.PostStatus) SyncedStatus {
	return SyncedStatus{
		Title:      st.Title,
		Summary:    st.Summary,
		BodyHTML:   st.BodyHTML,
		State:      st.State,
		Categories: st.Categories,
		Labels:     st.Labels,
		IssueType:  st.IssueType,
		GitHub:     st.GitHub,
		MergedInto: st.MergedInto,
	}
}

// Desired maps an issue that matches the source to its post's labels and
// status.
func Desired(spec *v1.FeedbackSourceSpec, is *github.Issue) DesiredPost {
	state := State(spec, is)
	categories := Categories(spec.CategoryMapping, is.Labels)
	labels := slices.Clone(is.Labels)
	slices.Sort(labels)
	labels = slices.Compact(labels)
	return DesiredPost{
		Labels: PostLabels(is.Org, state, categories),
		Status: SyncedStatus{
			Title:      is.Title,
			Summary:    Summary(is.BodyText),
			BodyHTML:   SanitizeHTML(is.BodyHTML),
			State:      state,
			Categories: categories,
			Labels:     labels,
			IssueType:  is.IssueType,
			GitHub: &v1.GitHubIssue{
				Org:         is.Org,
				Repository:  is.Repo,
				Number:      is.Number,
				URL:         is.URL,
				State:       is.State,
				StateReason: is.StateReason,
				CreatedAt:   metav1.NewTime(is.CreatedAt.UTC().Truncate(time.Second)),
				UpdatedAt:   metav1.NewTime(is.UpdatedAt.UTC().Truncate(time.Second)),
			},
		},
	}
}

// IssueRef parses the repository and number of a post's issue from its
// status, or failing that from its name, "<org>.<repository>.<number>".
func IssueRef(post *v1.Post) (repo string, number int32, ok bool) {
	if gh := post.Status.GitHub; gh != nil && gh.Repository != "" && gh.Number > 0 {
		return gh.Repository, gh.Number, true
	}
	first := strings.IndexByte(post.Name, '.')
	last := strings.LastIndexByte(post.Name, '.')
	if first < 0 || last <= first+1 {
		return "", 0, false
	}
	n, err := strconv.ParseInt(post.Name[last+1:], 10, 32)
	if err != nil || n <= 0 {
		return "", 0, false
	}
	return post.Name[first+1 : last], int32(n), true
}
