package githubsync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"go.miloapis.com/feedback/internal/ghwebhook"
	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// WebhookFieldManager is the field manager a FeedbackSource's lastWebhookAt
// is applied with. Sweeps apply the rest of its status as FieldManager, and
// an apply drops what its manager applied before and left out, so the two
// mustn't share one.
const WebhookFieldManager = "feedback-sync-webhook"

// DefaultStatusInterval is how often lastWebhookAt is written at most.
const DefaultStatusInterval = time.Minute

// Outcome is what handling a webhook event did.
type Outcome string

const (
	// OutcomeSynced means the event's item was re-read and its post,
	// release or changelog entry synced.
	OutcomeSynced Outcome = "synced"
	// OutcomeSweep means a sweep of the event's source was asked for.
	OutcomeSweep Outcome = "sweep"
	// OutcomeIgnored means the event can't change any post: no source
	// includes its org or repository, or it's for something feedback-sync
	// doesn't sync yet.
	OutcomeIgnored Outcome = "ignored"
)

// WebhookHandler handles the events feedback-webhook queues. It trusts
// nothing in an event but the item it names: it re-reads that item from
// GitHub through the same Syncer sweeps use, so both write posts the same
// way.
type WebhookHandler struct {
	// Client writes FeedbackSource status.
	Client client.Client
	Syncer *Syncer
	// Sweep asks for a sweep of the named source, for events about a
	// whole repository. Nil ignores those events.
	Sweep func(ctx context.Context, source string) error
	// StatusInterval is how often lastWebhookAt is written at most.
	// Defaults to DefaultStatusInterval.
	StatusInterval time.Duration

	mu sync.Mutex
	// written is when lastWebhookAt was last written, by source.
	written map[string]time.Time
}

// Handle handles one event. An error means it should be tried again later;
// a *github.RateLimitError says when.
func (h *WebhookHandler) Handle(ctx context.Context, ev *ghwebhook.Event) (Outcome, error) {
	var src *v1.FeedbackSource
	var outcome Outcome
	var err error
	switch ev.Kind {
	case ghwebhook.KindIssue:
		if src, err = h.source(ctx, ev.Org); src != nil {
			var res Result
			outcome, res, err = h.syncIssue(ctx, src, ev.Repo, ev.Number)
			if err == nil && releaseMayChange(ev, res) {
				err = h.syncRelease(ctx, src, ev.Repo, ev.Milestone)
			}
			if err == nil && ev.Name == "issues" {
				var synced bool
				if synced, err = h.syncParents(ctx, github.IssueRef{Org: ev.Org, Repo: ev.Repo, Number: ev.Number}); synced {
					outcome = OutcomeSynced
				}
			}
		}
	case ghwebhook.KindProjectItem:
		var ref *github.IssueRef
		if ref, err = h.findIssue(ctx, ev); ref != nil {
			if src, err = h.source(ctx, ref.Org); src != nil {
				outcome, _, err = h.syncIssue(ctx, src, ref.Repo, ref.Number)
				// A sub-issue's project Status can pick up its parent.
				if err == nil {
					var synced bool
					if synced, err = h.syncParents(ctx, *ref); synced {
						outcome = OutcomeSynced
					}
				}
			}
		}
	case ghwebhook.KindMilestone:
		if src, err = h.source(ctx, ev.Org); src != nil {
			outcome = OutcomeIgnored
			if milestonesRepo(src, ev.Repo) {
				if err = h.syncRelease(ctx, src, ev.Repo, ev.Number); err == nil {
					outcome = OutcomeSynced
				}
			}
		}
	case ghwebhook.KindDiscussion:
		if src, err = h.source(ctx, ev.Org); src != nil {
			outcome = OutcomeIgnored
			if cl := src.Spec.GitHub.Changelog; cl != nil && strings.EqualFold(cl.Repository, ev.Repo) {
				if err = h.syncChangelogEntry(ctx, src, ev.Number); err == nil {
					outcome = OutcomeSynced
				}
			}
		}
	case ghwebhook.KindRepository:
		if src, err = h.source(ctx, ev.Org); src != nil {
			outcome = OutcomeIgnored
			if changesIssues(ev) && h.Sweep != nil {
				if err = h.Sweep(ctx, src.Name); err == nil {
					outcome = OutcomeSweep
				}
			}
		}
	default:
		src, err = h.source(ctx, ev.Org)
		outcome = OutcomeIgnored
	}
	if err != nil {
		return "", err
	}
	if src == nil {
		return OutcomeIgnored, nil
	}
	h.markWebhook(ctx, src)
	return outcome, nil
}

// changesIssues reports whether an event about a whole repository can
// change which of its issues a source includes, or how they map: the
// repository's visibility, name or existence, or a label's name.
func changesIssues(ev *ghwebhook.Event) bool {
	switch ev.Name {
	case "repository":
		return slices.Contains([]string{"privatized", "publicized", "deleted", "renamed", "transferred", "archived", "unarchived"}, ev.Action)
	case "label":
		return ev.Action == "edited" || ev.Action == "deleted"
	}
	return false
}

// releaseMayChange reports whether an issues event can change which posts
// its milestone's release has: the issue was added to or removed from the
// milestone, or its post was created or deleted.
func releaseMayChange(ev *ghwebhook.Event, res Result) bool {
	if ev.Milestone <= 0 || ev.Name != "issues" {
		return false
	}
	return ev.Action == "milestoned" || ev.Action == "demilestoned" ||
		res == Created || res == Deleted || res == Moved
}

// milestonesRepo reports whether repo is the source's milestones repository.
func milestonesRepo(src *v1.FeedbackSource, repo string) bool {
	ms := src.Spec.GitHub.Milestones
	return ms != nil && strings.EqualFold(ms.Repository, repo)
}

// syncRelease syncs the release for a milestone, if repo is the source's
// milestones repository.
func (h *WebhookHandler) syncRelease(ctx context.Context, src *v1.FeedbackSource, repo string, number int32) error {
	if !milestonesRepo(src, repo) {
		return nil
	}
	res, err := h.Syncer.SyncRelease(ctx, src, number)
	if err != nil {
		syncedReleases.WithLabelValues(src.Name, "failed").Inc()
		return err
	}
	syncedReleases.WithLabelValues(src.Name, string(res)).Inc()
	logf.FromContext(ctx).V(1).Info("Synced a milestone from a webhook", "source", src.Name, "repo", repo, "number", number, "result", res)
	return nil
}

// syncChangelogEntry syncs the changelog entry for a discussion in the
// source's changelog repository. A discussion in another category is read
// too: it may just have been moved into the changelog one.
func (h *WebhookHandler) syncChangelogEntry(ctx context.Context, src *v1.FeedbackSource, number int32) error {
	res, err := h.Syncer.SyncChangelogEntry(ctx, src, number)
	if err != nil {
		syncedChangelogEntries.WithLabelValues(src.Name, "failed").Inc()
		return err
	}
	syncedChangelogEntries.WithLabelValues(src.Name, string(res)).Inc()
	logf.FromContext(ctx).V(1).Info("Synced a discussion from a webhook", "source", src.Name, "number", number, "result", res)
	return nil
}

// source returns the FeedbackSource for org, or nil when there is none.
// Sources are named after their org in lower case.
func (h *WebhookHandler) source(ctx context.Context, org string) (*v1.FeedbackSource, error) {
	if org == "" {
		return nil, nil
	}
	var src v1.FeedbackSource
	err := h.Syncer.reader().Get(ctx, client.ObjectKey{Name: strings.ToLower(org)}, &src)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the %s FeedbackSource: %w", strings.ToLower(org), err)
	}
	if src.DeletionTimestamp != nil || !strings.EqualFold(src.Spec.GitHub.Org, org) {
		return nil, nil
	}
	return &src, nil
}

// syncIssue syncs one issue, unless the source can't include it and it has
// no post, which saves a GitHub read for every event in a repository the
// source leaves out.
func (h *WebhookHandler) syncIssue(ctx context.Context, src *v1.FeedbackSource, repo string, number int32) (Outcome, Result, error) {
	if !repositorySelected(src.Spec.GitHub.Repositories, repo) {
		var post v1.Post
		err := h.Syncer.reader().Get(ctx, client.ObjectKey{Name: v1.PostName(src.Spec.GitHub.Org, repo, number)}, &post)
		if apierrors.IsNotFound(err) {
			return OutcomeIgnored, Skipped, nil
		}
		if err != nil {
			return "", "", fmt.Errorf("reading the post for %s/%s#%d: %w", src.Spec.GitHub.Org, repo, number, err)
		}
	}
	res, err := h.Syncer.SyncIssue(ctx, src, repo, number)
	if err != nil {
		syncedPosts.WithLabelValues(src.Name, "failed").Inc()
		return "", "", err
	}
	syncedPosts.WithLabelValues(src.Name, string(res)).Inc()
	logf.FromContext(ctx).V(1).Info("Synced an issue from a webhook", "source", src.Name, "repo", repo, "number", number, "result", res)
	return OutcomeSynced, res, nil
}

// syncParents re-syncs the posts the issue ref is a sub-issue of, after an
// event about it, so their work items, and so their delivery stage, follow
// it straight away. Pull requests aren't webhook-driven: the 👍 sweep
// refreshes them. It reports whether there were any.
func (h *WebhookHandler) syncParents(ctx context.Context, ref github.IssueRef) (bool, error) {
	parents, err := h.Syncer.Parents(ctx, ref)
	if err != nil {
		return false, err
	}
	var errs []error
	for _, p := range parents {
		src, err := h.source(ctx, p.Status.GitHub.Org)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if src == nil {
			continue
		}
		logf.FromContext(ctx).V(1).Info("Re-syncing the post a sub-issue belongs to", "post", p.Name, "subIssue", issueRefName(ref))
		if _, _, err := h.syncIssue(ctx, src, p.Status.GitHub.Repository, p.Status.GitHub.Number); err != nil {
			errs = append(errs, err)
		}
	}
	return len(parents) > 0, errors.Join(errs...)
}

// findIssue finds the issue a project item event is about. The project's
// org's installation sends the event, but the issue may be in another
// source's org, and an installation may not see another org's issues, so
// each source's installation is asked in turn, the sender's first. It
// returns nil when none can see it.
func (h *WebhookHandler) findIssue(ctx context.Context, ev *ghwebhook.Event) (*github.IssueRef, error) {
	var list v1.FeedbackSourceList
	if err := h.Syncer.reader().List(ctx, &list); err != nil {
		return nil, fmt.Errorf("listing FeedbackSources: %w", err)
	}
	ids := []int64{ev.InstallationID}
	for i := range list.Items {
		if id := list.Items[i].Spec.GitHub.InstallationID; id != 0 && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		if id == 0 {
			continue
		}
		ref, err := h.Syncer.GitHub.IssueByNodeID(ctx, id, ev.NodeID)
		if errors.Is(err, github.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("finding project item content %s: %w", ev.NodeID, err)
		}
		return ref, nil
	}
	return nil, nil
}

func (h *WebhookHandler) statusInterval() time.Duration {
	if h.StatusInterval > 0 {
		return h.StatusInterval
	}
	return DefaultStatusInterval
}

// markWebhook sets the source's lastWebhookAt, at most once a
// StatusInterval, on src only (see applyStatusTo). A failed write is logged, not returned: the event was
// handled, and the next one writes it.
func (h *WebhookHandler) markWebhook(ctx context.Context, src *v1.FeedbackSource) {
	now := h.Syncer.now().UTC().Truncate(time.Second)
	h.mu.Lock()
	last, ok := h.written[src.Name]
	h.mu.Unlock()
	if ok && now.Sub(last) < h.statusInterval() {
		return
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "FeedbackSource",
		"metadata":   map[string]any{"name": src.Name},
		"status":     map[string]any{"lastWebhookAt": metav1.NewTime(now).Format(time.RFC3339)},
	}}
	err := applyStatusTo(ctx, h.Client, u, src.UID, src.ResourceVersion, WebhookFieldManager)
	if errors.Is(err, errGone) {
		logf.FromContext(ctx).V(1).Info("Not writing lastWebhookAt to a source that is gone", "source", src.Name, "reason", err.Error())
		return
	}
	if err != nil {
		logf.FromContext(ctx).Error(err, "Writing lastWebhookAt", "source", src.Name)
		return
	}
	h.mu.Lock()
	if h.written == nil {
		h.written = map[string]time.Time{}
	}
	h.written[src.Name] = now
	h.mu.Unlock()
}
