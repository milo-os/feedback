package githubsync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// SweepReactions is the 👍 sweep. It reads a summary of the issue of each of
// the source's open posts, 100 issues per query, and then, post by post:
//
//   - re-syncs the post through SyncIssue when the summary says it's out of
//     date: the issue was updated after the post's last sync, closed,
//     transferred, or not returned at all, its repository is no longer
//     public or was renamed, or its labels differ from the post's (a label
//     renamed or removed doesn't move the issue's update time);
//   - reads who reacted 👍 and applies it to the post, only when the count
//     differs from the post's status.votes.github;
//   - for posts planned or picked up, reads the issue's project Status and
//     re-syncs the post when it maps to another state. A project Status
//     change doesn't move an issue's updatedAt, so incremental sweeps
//     can't see it;
//   - reads the work behind posts planned or picked up, and behind posts
//     whose issue has gained or lost work, and applies it (SyncWork).
//     Pull requests aren't webhook-driven, and linking one doesn't
//     always move the issue's updatedAt.
//
// It returns how many open posts it checked. Failures of single posts are
// returned as an *ItemsFailedError once the sweep has finished; a rate
// limit stops it where it is.
func (r *SourceReconciler) SweepReactions(ctx context.Context, src *v1.FeedbackSource) (int, error) {
	gh := src.Spec.GitHub
	count := func(res Result) { syncedPosts.WithLabelValues(src.Name, string(res)).Inc() }

	var list v1.PostList
	if err := r.Syncer.reader().List(ctx, &list); err != nil {
		return 0, fmt.Errorf("listing posts: %w", err)
	}
	prefix := strings.ToLower(gh.Org) + "."
	var posts []*v1.Post
	for i := range list.Items {
		p := &list.Items[i]
		if p.DeletionTimestamp == nil && p.Status.MergedInto == "" && ownedBy(p, gh.Org, prefix) &&
			p.Status.GitHub != nil && p.Status.GitHub.State == "open" && p.Status.GitHub.Number > 0 {
			posts = append(posts, p)
		}
	}
	slices.SortFunc(posts, func(a, b *v1.Post) int { return strings.Compare(a.Name, b.Name) })
	if len(posts) == 0 {
		return 0, nil
	}
	refs := make([]github.IssueRef, len(posts))
	for i, p := range posts {
		refs[i] = github.IssueRef{Org: p.Status.GitHub.Org, Repo: p.Status.GitHub.Repository, Number: p.Status.GitHub.Number}
	}
	sums, err := r.Syncer.GitHub.IssueSummaries(ctx, gh.InstallationID, refs)
	if err != nil {
		return 0, err
	}

	var itemErrs []error
	resync, resyncFailed := make([]bool, len(posts)), make([]bool, len(posts))
	var reacted, planned []int
	for i, p := range posts {
		s := sums[i]
		if s == nil || !sameIssue(s.Ref, refs[i]) || s.State != "open" || s.Visibility != "public" ||
			s.UpdatedAt.UTC().Truncate(time.Second).After(p.Status.GitHub.UpdatedAt.Time) ||
			labelsChanged(s, p.Status.Labels) {
			resync[i] = true
			if s == nil || !sameIssue(s.Ref, refs[i]) {
				// SyncIssue finds out whether it's gone or moved.
				continue
			}
		}
		// Reactors' logins go on a post everyone can read, so only while
		// the issue is public. When it isn't, the re-sync removes the post.
		if s.Visibility == "public" && int32(s.ThumbsUp) != p.Status.Votes.GitHub {
			reacted = append(reacted, i)
		}
		if gh.Project != nil && !resync[i] && inDelivery(p) {
			planned = append(planned, i)
		}
	}

	if len(planned) > 0 {
		ids := make([]string, len(planned))
		for j, i := range planned {
			ids[j] = sums[i].ID
		}
		items, err := r.Syncer.GitHub.ProjectItems(ctx, gh.Project.Owner, ids, statusField(src))
		if _, ok := errors.AsType[*github.RateLimitError](err); ok {
			return len(posts), err
		}
		if err != nil {
			// Posts whose items didn't come back are checked next time.
			itemErrs = append(itemErrs, fmt.Errorf("reading the %s project: %w", gh.Project.Owner, err))
		}
		for _, i := range planned {
			got, ok := items[sums[i].ID]
			if !ok {
				continue
			}
			want := State(&src.Spec, &github.Issue{State: "open", ProjectItems: got})
			if want != posts[i].Status.State {
				resync[i] = true
			}
		}
	}

	for i, p := range posts {
		if !resync[i] {
			continue
		}
		res, err := r.Syncer.SyncIssue(ctx, src, refs[i].Repo, refs[i].Number)
		if _, ok := errors.AsType[*github.RateLimitError](err); ok {
			count("failed")
			return len(posts), err
		}
		if err != nil {
			count("failed")
			itemErrs = append(itemErrs, err)
			// Its reactions wait for the post to be up to date.
			resyncFailed[i] = true
			continue
		}
		count(res)
		logf.FromContext(ctx).V(1).Info("Re-synced a post the 👍 sweep found out of date", "post", p.Name, "result", res)
	}

	for i, p := range posts {
		if resync[i] || sums[i] == nil || !workDue(p, sums[i]) {
			continue
		}
		res, err := r.Syncer.SyncWork(ctx, src, p, sums[i].SubIssues, sums[i].PullRequests)
		if _, ok := errors.AsType[*github.RateLimitError](err); ok {
			count("failed")
			return len(posts), err
		}
		if err != nil {
			count("failed")
			itemErrs = append(itemErrs, err)
			continue
		}
		if res == Updated {
			count(res)
		}
	}

	for _, i := range reacted {
		if resyncFailed[i] {
			continue
		}
		_, err := r.Syncer.SyncReactions(ctx, src, posts[i])
		if _, ok := errors.AsType[*github.RateLimitError](err); ok {
			return len(posts), err
		}
		if err != nil {
			itemErrs = append(itemErrs, err)
		}
	}
	if len(itemErrs) > 0 {
		return len(posts), &ItemsFailedError{Err: errors.Join(itemErrs...)}
	}
	return len(posts), nil
}

// workDue reports whether the 👍 sweep reads the work behind an open post:
// it is planned or picked up and has work, whose pull requests change
// without its issue changing; or its issue has work and the post none, or
// the other way round, as when a pull request was linked to it; or its
// work was never synced, which the operator waits for.
func workDue(p *v1.Post, s *github.IssueSummary) bool {
	has := hasWork(&p.Status)
	if s.SubIssues == 0 && s.PullRequests == 0 {
		return has || !workOf(&p.Status).Synced
	}
	return !has || inDelivery(p)
}

// labelsChanged reports whether an issue's labels differ from those its
// post has, as when a label was renamed or removed: neither moves the
// issue's update time. A post keeps at most the first 100 labels, and a
// summary has the first few, so it checks the count and that each label it
// has is on the post.
func labelsChanged(s *github.IssueSummary, have []string) bool {
	if min(s.LabelCount, 100) != len(have) {
		return true
	}
	return slices.ContainsFunc(s.Labels, func(l string) bool { return !containsFold(have, l) })
}

func sameIssue(a, b github.IssueRef) bool {
	return strings.EqualFold(a.Org, b.Org) && strings.EqualFold(a.Repo, b.Repo) && a.Number == b.Number
}

// inDelivery reports whether a post is planned or picked up: its delivery
// stage says so, or, until the operator derives one, its state is one that
// maps to those stages (planning, on-deck, in-progress).
func inDelivery(p *v1.Post) bool {
	if d := p.Status.Delivery; d != nil && (d.Stage == v1.DeliveryStagePlanned || d.Stage == v1.DeliveryStagePickedUp) {
		return true
	}
	switch p.Status.State {
	case v1.PostStatePlanning, v1.PostStateOnDeck, v1.PostStateInProgress:
		return true
	}
	return false
}

// SyncReactions reads who reacted 👍 to a post's issue and applies the count
// and the reactions to status.votes.github and githubReactions, as
// ReactionsFieldManager. The operator counts them into the post's total.
//
// It holds the post's lock, like every other sync of it, and applies only
// to the post it was given (see applyStatusTo): if that post is gone or was
// replaced by another of the same name, nothing is written. A transferred
// issue is left to SyncIssue.
func (s *Syncer) SyncReactions(ctx context.Context, src *v1.FeedbackSource, post *v1.Post) (Result, error) {
	defer s.lock(post.Name)()
	gh := post.Status.GitHub
	if gh == nil {
		return Skipped, nil
	}
	rs, err := s.GitHub.ThumbsUp(ctx, src.Spec.GitHub.InstallationID, gh.Org, gh.Repository, gh.Number)
	if errors.Is(err, github.ErrNotFound) {
		return Skipped, nil
	}
	if err != nil {
		return "", err
	}
	if !sameIssue(rs.Ref, github.IssueRef{Org: gh.Org, Repo: gh.Repository, Number: gh.Number}) {
		return Skipped, nil
	}
	want := v1.PostVotes{GitHub: int32(rs.Total)}
	for _, u := range rs.Users {
		want.GitHubReactions = append(want.GitHubReactions, v1.GitHubReaction{Login: u.Login, At: metav1.NewTime(u.At.UTC().Truncate(time.Second))})
	}
	have := v1.PostVotes{GitHub: post.Status.Votes.GitHub, GitHubReactions: post.Status.Votes.GitHubReactions}
	if equality.Semantic.DeepEqual(have, want) {
		return Unchanged, nil
	}

	votes := map[string]any{"github": int64(want.GitHub)}
	if len(want.GitHubReactions) > 0 {
		list := make([]any, 0, len(want.GitHubReactions))
		for _, r := range want.GitHubReactions {
			list = append(list, map[string]any{"login": r.Login, "at": r.At.UTC().Format(time.RFC3339)})
		}
		votes["githubReactions"] = list
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "Post",
		"metadata":   map[string]any{"name": post.Name},
		"status":     map[string]any{"votes": votes},
	}}
	err = applyStatusTo(ctx, s.Client, u, post.UID, post.ResourceVersion, ReactionsFieldManager)
	if errors.Is(err, errGone) {
		// The post is gone or was replaced; a later sweep reads the new
		// one's reactions.
		return Skipped, nil
	}
	if err != nil {
		return "", fmt.Errorf("applying reactions to post %s: %w", post.Name, err)
	}
	logf.FromContext(ctx).V(1).Info("Applied 👍 reactions", "post", post.Name, "count", want.GitHub)
	return Updated, nil
}
