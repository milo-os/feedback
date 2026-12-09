package githubsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// WorkFieldManager is the field manager feedback-sync applies a post's
// status.delivery.work total, done and items with: the public sub-issues
// and pull requests behind it. The operator owns the rest of
// status.delivery, and works out the post's stage from them.
const WorkFieldManager = "feedback-sync-work"

// SyncedWork is the part of a post's status.delivery.work that
// feedback-sync owns.
type SyncedWork struct {
	// Synced is always set on what feedback-sync writes, so the operator
	// can tell no work from work not read yet (see v1.DeliveryWork).
	Synced bool          `json:"synced,omitempty"`
	Total  int32         `json:"total,omitempty"`
	Done   int32         `json:"done,omitempty"`
	Items  []v1.WorkItem `json:"items,omitempty"`
}

// empty reports whether there is no work to write.
func (w SyncedWork) empty() bool { return w.Total == 0 && w.Done == 0 && len(w.Items) == 0 }

// workOf is the synced part of a post's work.
func workOf(st *v1.PostStatus) SyncedWork {
	if st.Delivery == nil || st.Delivery.Work == nil {
		return SyncedWork{}
	}
	w := st.Delivery.Work
	return SyncedWork{Synced: w.Synced, Total: w.Total, Done: w.Done, Items: w.Items}
}

// DesiredWork maps the work GitHub returned for a post's issue to what
// feedback-sync writes. Only public work is kept: an issue or pull request
// in a repository that isn't public is left out entirely, not counted, and
// never named, so nothing about private work reaches a post.
//
// Items are the public sub-issues, in GitHub's order, then the open and
// merged pull requests that close the post itself. A pull request closed
// without merging was abandoned, so it isn't work. Total and done count
// sub-issues when there are any, otherwise those pull requests (see
// v1.DeliveryWork).
func DesiredWork(spec *v1.FeedbackSourceSpec, w *github.Work) SyncedWork {
	var out SyncedWork
	var subIssues, done int32
	for i := range w.SubIssues {
		si := &w.SubIssues[i]
		if si.Visibility != "public" {
			continue
		}
		status := State(spec, &github.Issue{State: si.State, StateReason: si.StateReason, ProjectItems: si.ProjectItems})
		out.Items = append(out.Items, v1.WorkItem{
			Kind:         "issue",
			Ref:          issueRefName(si.Ref),
			Title:        si.Title,
			State:        si.State,
			URL:          si.URL,
			Status:       status,
			PullRequests: pullRequestRefs(si.PullRequests),
		})
		if status == v1.PostStateClosed {
			continue
		}
		subIssues++
		if status == v1.PostStateShipped {
			done++
		}
	}
	var prs, merged int32
	for _, pr := range w.PullRequests {
		if pr.Visibility != "public" || (pr.State != "open" && pr.State != "merged") {
			continue
		}
		out.Items = append(out.Items, v1.WorkItem{
			Kind:  "pullRequest",
			Ref:   issueRefName(pr.Ref),
			Title: pr.Title,
			State: pr.State,
			URL:   pr.URL,
		})
		prs++
		if pr.State == "merged" {
			merged++
		}
	}
	if subIssues > 0 {
		out.Total, out.Done = subIssues, done
	} else {
		out.Total, out.Done = prs, merged
	}
	return out
}

// pullRequestRefs are the public open and merged pull requests among prs.
func pullRequestRefs(prs []github.PullRequest) []v1.PullRequestRef {
	var out []v1.PullRequestRef
	for _, pr := range prs {
		if pr.Visibility == "public" && (pr.State == "open" || pr.State == "merged") {
			out = append(out, v1.PullRequestRef{Ref: issueRefName(pr.Ref), State: pr.State})
		}
	}
	return out
}

// hasWork reports whether a post has work feedback-sync wrote, which must be
// read again to be kept current or removed.
func hasWork(st *v1.PostStatus) bool { return !workOf(st).empty() }

// SyncWork reads the work behind a post's issue and applies it to the post
// when it changed, as SyncIssue does after syncing an issue. The 👍 sweep
// calls it for posts in delivery, whose linked pull requests change without
// the issue changing. subIssues and pullRequests are how many the issue
// has, from a summary of it (see syncWork). It holds the post's lock.
func (s *Syncer) SyncWork(ctx context.Context, src *v1.FeedbackSource, post *v1.Post, subIssues, pullRequests int) (Result, error) {
	defer s.lock(post.Name)()
	gh := post.Status.GitHub
	if gh == nil || post.DeletionTimestamp != nil || post.Status.MergedInto != "" {
		return Skipped, nil
	}
	ref := github.IssueRef{Org: gh.Org, Repo: gh.Repository, Number: gh.Number}
	changed, err := s.syncWork(ctx, src, post.Name, ref, workOf(&post.Status), subIssues, pullRequests)
	if err != nil {
		return "", err
	}
	if changed {
		return Updated, nil
	}
	return Unchanged, nil
}

// syncWork reads the work behind the issue ref, the issue of post name, and
// applies it to the post where it differs from have. subIssues and
// pullRequests are how many of each the issue has, from a read of it: when
// both are 0, there is nothing to read, and work the post still has is
// removed. It reports whether it applied anything. The caller holds the
// post's lock.
func (s *Syncer) syncWork(ctx context.Context, src *v1.FeedbackSource, name string, ref github.IssueRef, have SyncedWork, subIssues, pullRequests int) (bool, error) {
	var want SyncedWork
	if subIssues > 0 || pullRequests > 0 {
		w, err := s.GitHub.Work(ctx, src.Spec.GitHub.InstallationID, ref.Org, ref.Repo, ref.Number, statusField(src), subIssues > 0)
		if errors.Is(err, github.ErrNotFound) {
			// The issue is gone or moved: syncing the issue deals with it.
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("reading the work behind %s: %w", issueRefName(ref), err)
		}
		if !sameIssue(w.Ref, ref) {
			return false, nil
		}
		if err := s.readSubIssueProjects(ctx, src, w); err != nil {
			return false, err
		}
		want = DesiredWork(&src.Spec, w)
	}
	want.Synced = true
	if equality.Semantic.DeepEqual(normalWork(have), normalWork(want)) {
		return false, nil
	}
	err := s.applyWork(ctx, name, want)
	if errors.Is(err, errGone) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	logf.FromContext(ctx).V(1).Info("Applied work items", "post", name, "items", len(want.Items), "total", want.Total, "done", want.Done)
	return true, nil
}

// normalWork treats no items and an empty list alike, for comparing.
func normalWork(w SyncedWork) SyncedWork {
	if len(w.Items) == 0 {
		w.Items = nil
	}
	for i := range w.Items {
		if len(w.Items[i].PullRequests) == 0 {
			w.Items[i].PullRequests = nil
		}
	}
	return w
}

// readSubIssueProjects reads the project items of public sub-issues
// through the project owner's installation when the project belongs to
// another org than the source's, as readProjectItems does for issues. A
// sub-issue whose items GitHub refused or didn't return fails the read:
// mapped without them, it would look off the project.
func (s *Syncer) readSubIssueProjects(ctx context.Context, src *v1.FeedbackSource, w *github.Work) error {
	p := src.Spec.GitHub.Project
	if p == nil || strings.EqualFold(p.Owner, src.Spec.GitHub.Org) {
		return nil
	}
	var ids []string
	for _, si := range w.SubIssues {
		if si.Visibility == "public" {
			ids = append(ids, si.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	items, err := s.GitHub.ProjectItems(ctx, p.Owner, ids, p.StatusField)
	if err != nil {
		return fmt.Errorf("reading the %s project for sub-issues of %s: %w", p.Owner, issueRefName(w.Ref), err)
	}
	for i := range w.SubIssues {
		si := &w.SubIssues[i]
		if si.Visibility != "public" {
			continue
		}
		got, ok := items[si.ID]
		if !ok {
			return fmt.Errorf("reading the %s project: the %s installation didn't return sub-issue %s", p.Owner, p.Owner, issueRefName(si.Ref))
		}
		si.ProjectItems = got
	}
	return nil
}

// applyWork applies w to post name's status.delivery.work as
// WorkFieldManager. Empty work is applied as no fields, which removes what
// the manager wrote before.
//
// Unlike the issue's own fields, it isn't pinned to the post it was read
// from: the work was just read from GitHub, under the post's lock, for the
// issue the post's name names, so it is right for any post with that name.
// A status apply never creates a post; if the post is gone the error is
// errGone.
func (s *Syncer) applyWork(ctx context.Context, name string, w SyncedWork) error {
	raw, err := json.Marshal(w)
	if err != nil {
		return err
	}
	var work map[string]any
	if err := json.Unmarshal(raw, &work); err != nil {
		return err
	}
	status := map[string]any{"delivery": map[string]any{"work": work}}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "Post",
		"metadata":   map[string]any{"name": name},
		"status":     status,
	}}
	err = s.Client.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(WorkFieldManager), client.ForceOwnership)
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("applying work to post %s: %w: %w", name, errGone, err)
	}
	if err != nil {
		return fmt.Errorf("applying work to post %s: %w", name, err)
	}
	return nil
}

// withWork syncs the work behind a post after its issue was synced with
// result res, and returns the result of both. A post is read for work when
// its issue has sub-issues or closing pull requests, or it has work to
// remove; one whose work was never synced is marked synced. The caller
// holds the post's lock.
func (s *Syncer) withWork(ctx context.Context, src *v1.FeedbackSource, name string, is *github.Issue, have SyncedWork, res Result) (Result, error) {
	if is.SubIssues == 0 && is.PullRequests == 0 && have.empty() && have.Synced {
		return res, nil
	}
	changed, err := s.syncWork(ctx, src, name, github.IssueRef{Org: is.Org, Repo: is.Repo, Number: is.Number}, have, is.SubIssues, is.PullRequests)
	if err != nil {
		return "", err
	}
	if changed && res == Unchanged {
		return Updated, nil
	}
	return res, nil
}

// Parents returns the posts that list the issue ref as a work item: the
// posts it is a sub-issue of. It reads them from the Syncer's reader,
// usually the informer cache, so the lookup costs no request; webhook
// events look up every issue they name, so it lists without copying, and
// the posts it returns must not be changed.
func (s *Syncer) Parents(ctx context.Context, ref github.IssueRef) ([]*v1.Post, error) {
	var list v1.PostList
	if err := s.reader().List(ctx, &list, client.UnsafeDisableDeepCopy); err != nil {
		return nil, fmt.Errorf("listing posts: %w", err)
	}
	k := issueRefName(ref)
	var out []*v1.Post
	for i := range list.Items {
		p := &list.Items[i]
		if p.DeletionTimestamp != nil || p.Status.GitHub == nil {
			continue
		}
		if slices.ContainsFunc(workOf(&p.Status).Items, func(it v1.WorkItem) bool { return it.Kind == "issue" && it.Ref == k }) {
			out = append(out, p)
		}
	}
	return out, nil
}

// prRefs are the refs of pull requests.
func prRefs(prs []v1.PullRequestRef) []string {
	out := make([]string, len(prs))
	for i, pr := range prs {
		out[i] = pr.Ref
	}
	return out
}

// parseIssueRef parses "<org>/<repo>#<number>", as work items name issues
// and pull requests.
func parseIssueRef(s string) (github.IssueRef, bool) {
	repo, num, ok := strings.Cut(s, "#")
	org, name, ok2 := strings.Cut(repo, "/")
	n, err := strconv.ParseInt(num, 10, 32)
	if !ok || !ok2 || org == "" || name == "" || err != nil || n <= 0 {
		return github.IssueRef{}, false
	}
	return github.IssueRef{Org: org, Repo: name, Number: int32(n)}, true
}
