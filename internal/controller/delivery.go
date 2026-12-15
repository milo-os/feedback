package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.miloapis.com/feedback/internal/index"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// DeliveryFieldManager applies a post's status.delivery stage,
// highestNotified, history and work.partShipped, and its
// feedback.miloapis.com/stage label. feedback-sync applies the rest of
// status.delivery.work as feedback-sync-work.
const DeliveryFieldManager = "feedback-operator-delivery"

// maxHistory bounds status.delivery.history: a post whose stage keeps
// moving back and forth keeps its latest changes.
const maxHistory = 50

// rank orders the stages a post moves through. closed is terminal and has
// no rank.
var rank = map[v1.DeliveryStage]int{
	v1.DeliveryStageRequested: 1,
	v1.DeliveryStagePlanned:   2,
	v1.DeliveryStagePickedUp:  3,
	v1.DeliveryStageReleased:  4,
}

// deliveryInputs is what a post's stage is worked out from, beside the
// post: the releases it is on and the changelog entries that link it or
// its work.
type deliveryInputs struct {
	// releases are the releases whose posts include the post.
	releases []v1.Release
	// entries are the changelog entries that link the post.
	entries []v1.ChangelogEntry
	// workEntries are the changelog entries that link one of the post's
	// work items but not the post.
	workEntries []v1.ChangelogEntry
}

// deriveStage works out a post's stage, the highest whose condition holds,
// and what caused it:
//
//   - closed: the issue was closed as not planned or a duplicate;
//   - released: its status is shipped (Done on the project, or closed as
//     completed), a release it is on has shipped, or a changelog entry
//     links it;
//   - picked-up: its status is in-progress, or any work item is in
//     progress: a sub-issue in progress or shipped, or with an open pull
//     request that closes it, or an open or merged pull request that
//     closes the post;
//   - planned: its status is planning or on-deck;
//   - requested: anything else.
//
// Work items are public only; feedback-sync never writes private ones.
func deriveStage(post *v1.Post, in deliveryInputs) (v1.DeliveryStage, string) {
	st := post.Status
	if st.State == v1.PostStateClosed {
		return v1.DeliveryStageClosed, "issue closed as not planned"
	}
	if st.State == v1.PostStateShipped {
		return v1.DeliveryStageReleased, "status shipped"
	}
	for _, r := range in.releases {
		if r.Status.Shipped {
			return v1.DeliveryStageReleased, "release " + r.Name + " shipped"
		}
	}
	if len(in.entries) > 0 {
		return v1.DeliveryStageReleased, "changelog " + in.entries[0].Name
	}
	if st.State == v1.PostStateInProgress {
		return v1.DeliveryStagePickedUp, "status in-progress"
	}
	if cause := workInProgress(st.Delivery); cause != "" {
		return v1.DeliveryStagePickedUp, cause
	}
	if st.State == v1.PostStatePlanning || st.State == v1.PostStateOnDeck {
		return v1.DeliveryStagePlanned, "status " + string(st.State)
	}
	return v1.DeliveryStageRequested, ""
}

// workInProgress describes the first work item that is in progress, or is
// "" when none is.
func workInProgress(d *v1.DeliveryStatus) string {
	if d == nil || d.Work == nil {
		return ""
	}
	for _, it := range d.Work.Items {
		switch it.Kind {
		case "issue":
			if it.Status == v1.PostStateInProgress || it.Status == v1.PostStateShipped {
				return it.Ref + " " + string(it.Status)
			}
			for _, pr := range it.PullRequests {
				if pr.State == "open" {
					return pr.Ref + " open, closes " + it.Ref
				}
			}
		case "pullRequest":
			if it.State == "open" || it.State == "merged" {
				return it.Ref + " " + it.State
			}
		}
	}
	return ""
}

// announce is what a change of a post's delivery tells followers.
type announce struct {
	event     v1.DigestEvent
	changelog string
}

// nextDelivery returns a post's delivery after its stage was derived as
// stage, and what to queue for its followers, given its delivery now.
//
//   - History gets an event when the stage changes.
//   - highestNotified moves up to a stage past it. Only picked-up and
//     released are announced: moving into planned never is. closed is
//     announced once, whatever came before, and nothing is announced
//     after it.
//   - A stage going backwards (work paused, an issue reopened) is shown in
//     the stage and history, and nothing is announced until it passes
//     highestNotified again.
//   - A changelog entry that links a work item but not the post is
//     recorded in work.partShipped with the items it links, and announced
//     as part-shipped while the post isn't released or closed, unless every
//     item was announced before. A renamed entry takes over its old record.
//   - A post's first delivery records its stage and part-shipped entries
//     without announcing them: they happened before anyone could be told,
//     as for posts that existed before delivery tracking.
func nextDelivery(post *v1.Post, stage v1.DeliveryStage, cause string, workEntries []v1.ChangelogEntry, now time.Time) (operatorDelivery, []announce) {
	cur := currentDelivery(post.Status.Delivery)
	first := cur.Stage == ""
	next := cur
	next.History = slices.Clone(cur.History)
	next.PartShipped = slices.Clone(cur.PartShipped)
	at := metav1.NewTime(now.UTC().Truncate(time.Second))
	if stage != cur.Stage {
		ev := v1.DeliveryEvent{Stage: stage, At: at, Cause: cause}
		if first && stage == v1.DeliveryStageRequested && post.Status.GitHub != nil && !post.Status.GitHub.CreatedAt.IsZero() {
			ev.At = post.Status.GitHub.CreatedAt
		}
		next.Stage = stage
		next.History = append(next.History, ev)
		if n := len(next.History); n > maxHistory {
			next.History = next.History[n-maxHistory:]
		}
	}

	var out []announce
	switch {
	case first:
		next.HighestNotified = stage
	case next.HighestNotified == v1.DeliveryStageClosed:
	case stage == v1.DeliveryStageClosed:
		next.HighestNotified = stage
		out = append(out, announce{event: v1.DigestEventClosed})
	case rank[stage] > rank[next.HighestNotified]:
		next.HighestNotified = stage
		switch stage {
		case v1.DeliveryStagePickedUp:
			out = append(out, announce{event: v1.DigestEventPickedUp})
		case v1.DeliveryStageReleased:
			a := announce{event: v1.DigestEventReleased}
			if strings.HasPrefix(cause, "changelog ") {
				a.changelog = strings.TrimPrefix(cause, "changelog ")
			}
			out = append(out, a)
		}
	}

	shipping := stage != v1.DeliveryStageReleased && stage != v1.DeliveryStageClosed
	work := map[string]bool{}
	for _, ref := range workRefs(post) {
		work[strings.ToLower(ref)] = true
	}
	current := map[string]bool{}
	for _, e := range workEntries {
		current[e.Name] = true
	}
	announced := map[string]bool{}
	for _, p := range next.PartShipped {
		for _, it := range p.Items {
			announced[it] = true
		}
	}
	for _, e := range workEntries {
		var items []string
		for _, ref := range e.Status.IssueRefs {
			if r := strings.ToLower(ref); work[r] {
				items = append(items, r)
			}
		}
		slices.Sort(items)
		items = slices.Compact(items)
		if i := slices.IndexFunc(next.PartShipped, func(p v1.PartShipped) bool { return p.Changelog == e.Name }); i >= 0 {
			// Known: keep the items it links, so it is recognised if
			// renamed.
			next.PartShipped[i].Items = union(next.PartShipped[i].Items, items)
			for _, it := range items {
				announced[it] = true
			}
			continue
		}
		if len(items) > 0 && !slices.ContainsFunc(items, func(it string) bool { return !announced[it] }) {
			// Every item it links was announced: the entry was renamed, or
			// another entry shipped the same work. A record whose entry no
			// longer links the work moves to this one, so it names an entry
			// that exists; nothing is announced either way.
			if j := slices.IndexFunc(next.PartShipped, func(p v1.PartShipped) bool {
				return !current[p.Changelog] && slices.ContainsFunc(p.Items, func(it string) bool { return slices.Contains(items, it) })
			}); j >= 0 {
				next.PartShipped[j].Changelog = e.Name
				next.PartShipped[j].Items = union(next.PartShipped[j].Items, items)
			}
			continue
		}
		ps := v1.PartShipped{Changelog: e.Name, At: e.Status.PublishedAt, Items: items}
		if ps.At.IsZero() {
			ps.At = at
		}
		next.PartShipped = append(next.PartShipped, ps)
		for _, it := range items {
			announced[it] = true
		}
		if !first && shipping {
			out = append(out, announce{event: v1.DigestEventPartShipped, changelog: e.Name})
		}
	}
	return next, out
}

// union is a and b, sorted and once each.
func union(a, b []string) []string {
	out := append(slices.Clone(a), b...)
	slices.Sort(out)
	return slices.Compact(out)
}

// operatorDelivery is the part of a post's status.delivery the operator
// owns.
type operatorDelivery struct {
	Stage           v1.DeliveryStage   `json:"stage,omitempty"`
	HighestNotified v1.DeliveryStage   `json:"highestNotified,omitempty"`
	History         []v1.DeliveryEvent `json:"history,omitempty"`
	PartShipped     []v1.PartShipped   `json:"-"`
}

func currentDelivery(d *v1.DeliveryStatus) operatorDelivery {
	if d == nil {
		return operatorDelivery{}
	}
	out := operatorDelivery{Stage: d.Stage, HighestNotified: d.HighestNotified, History: d.History}
	if d.Work != nil {
		out.PartShipped = d.Work.PartShipped
	}
	return out
}

func (d operatorDelivery) normal() operatorDelivery {
	if len(d.History) == 0 {
		d.History = nil
	}
	if len(d.PartShipped) == 0 {
		d.PartShipped = nil
	}
	return d
}

// DeliveryReconciler keeps each post's delivery stage current: it works it
// out from the post's status and work items, which feedback-sync writes,
// and from the releases and changelog entries that link it, records stage
// changes, and queues digest events for followers when a stage is first
// reached. It applies status.delivery's stage, highestNotified, history and
// work.partShipped, and the stage label, as DeliveryFieldManager.
type DeliveryReconciler struct {
	client.Client
	Options
}

// Reconcile implements reconcile.Reconciler.
func (r *DeliveryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var post v1.Post
	if err := r.Get(ctx, req.NamespacedName, &post); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// A merged post's follows move to the post it was merged into, which
	// tells them what happens next. A post sync hasn't written yet has
	// nothing to derive from.
	if post.DeletionTimestamp != nil || post.Status.MergedInto != "" || post.Status.GitHub == nil {
		return ctrl.Result{}, nil
	}
	// The first look at a post records its stage without announcing it.
	// feedback-sync writes an open post's work in a second apply, so the
	// first look waits for it, or work that was already there would be
	// announced when it arrived. A closed post's work can't move it on.
	if w := workOfPost(&post); post.Status.GitHub.State == "open" && !w.Synced && currentDelivery(post.Status.Delivery).Stage == "" {
		return ctrl.Result{}, nil
	}
	in, err := r.inputs(ctx, &post)
	if err != nil {
		return ctrl.Result{}, err
	}
	stage, cause := deriveStage(&post, in)
	next, out := nextDelivery(&post, stage, cause, in.workEntries, r.now())

	// Followers are told before highestNotified moves, so a failure
	// between the two tells them again rather than not at all; a digest
	// holds one line per post, so telling them twice is harmless. Nothing
	// is announced while the post is hidden, since followers can't open
	// it, but its stage and highestNotified are still kept.
	if len(out) > 0 && !post.Spec.Hidden {
		if err := r.queue(ctx, post.Name, out); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !equality.Semantic.DeepEqual(currentDelivery(post.Status.Delivery).normal(), next.normal()) {
		if err := r.applyDelivery(ctx, &post, next); err != nil {
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				// The post changed or went since it was read: the
				// reconcile its change triggers works it out again.
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		if next.Stage != currentDelivery(post.Status.Delivery).Stage {
			logf.FromContext(ctx).Info("Post moved to a new delivery stage", "post", post.Name, "stage", next.Stage, "cause", cause, "announced", len(out))
		}
	}
	if post.Labels[v1.LabelStage] != string(next.Stage) {
		if err := r.applyStageLabel(ctx, &post, next.Stage); err != nil {
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) || apierrors.IsInvalid(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// workOfPost is a post's work, or none.
func workOfPost(p *v1.Post) v1.DeliveryWork {
	if p.Status.Delivery == nil || p.Status.Delivery.Work == nil {
		return v1.DeliveryWork{}
	}
	return *p.Status.Delivery.Work
}

// inputs reads the releases and changelog entries that link a post or its
// work, from the cache's indexes.
func (r *DeliveryReconciler) inputs(ctx context.Context, post *v1.Post) (deliveryInputs, error) {
	var in deliveryInputs
	var releases v1.ReleaseList
	if err := r.List(ctx, &releases, client.MatchingFields{index.Posts: post.Name}); err != nil {
		return in, err
	}
	for _, rel := range releases.Items {
		if rel.DeletionTimestamp == nil {
			in.releases = append(in.releases, rel)
		}
	}
	var entries v1.ChangelogEntryList
	if err := r.List(ctx, &entries, client.MatchingFields{index.Posts: post.Name}); err != nil {
		return in, err
	}
	for _, e := range entries.Items {
		if e.DeletionTimestamp == nil {
			in.entries = append(in.entries, e)
		}
	}
	slices.SortFunc(in.releases, func(a, b v1.Release) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(in.entries, byPublished)

	seen := map[string]bool{}
	for _, ref := range workRefs(post) {
		var linked v1.ChangelogEntryList
		if err := r.List(ctx, &linked, client.MatchingFields{index.IssueRefs: ref}); err != nil {
			return in, err
		}
		for _, e := range linked.Items {
			if e.DeletionTimestamp != nil || seen[e.Name] || slices.Contains(e.Status.Posts, post.Name) {
				continue
			}
			seen[e.Name] = true
			in.workEntries = append(in.workEntries, e)
		}
	}
	slices.SortFunc(in.workEntries, byPublished)
	return in, nil
}

// byPublished orders changelog entries oldest first, then by name.
func byPublished(a, b v1.ChangelogEntry) int {
	if c := a.Status.PublishedAt.Compare(b.Status.PublishedAt.Time); c != 0 {
		return c
	}
	return strings.Compare(a.Name, b.Name)
}

// workRefs are the refs of a post's work items and the pull requests that
// close them, as changelog entries name issues.
func workRefs(post *v1.Post) []string {
	d := post.Status.Delivery
	if d == nil || d.Work == nil {
		return nil
	}
	var out []string
	for _, it := range d.Work.Items {
		out = append(out, it.Ref)
		for _, pr := range it.PullRequests {
			out = append(out, pr.Ref)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// applyDelivery applies the operator's delivery fields to the post it read,
// at the resourceVersion it read: the stage was worked out from that
// version, so an apply to a newer one is refused with a conflict.
func (r *DeliveryReconciler) applyDelivery(ctx context.Context, post *v1.Post, d operatorDelivery) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	var delivery map[string]any
	if err := json.Unmarshal(raw, &delivery); err != nil {
		return err
	}
	if len(d.PartShipped) > 0 {
		list := make([]any, 0, len(d.PartShipped))
		for _, p := range d.PartShipped {
			rec := map[string]any{"changelog": p.Changelog, "at": p.At.UTC().Format(time.RFC3339)}
			if len(p.Items) > 0 {
				rec["items"] = p.Items
			}
			list = append(list, rec)
		}
		delivery["work"] = map[string]any{"partShipped": list}
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "Post",
		"metadata":   map[string]any{"name": post.Name, "resourceVersion": post.ResourceVersion},
		"status":     map[string]any{"delivery": delivery},
	}}
	return r.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(DeliveryFieldManager), client.ForceOwnership)
}

// applyStageLabel applies the feedback.miloapis.com/stage label to the post
// with the post's UID, so the apply can't create a post that was deleted.
func (r *DeliveryReconciler) applyStageLabel(ctx context.Context, post *v1.Post, stage v1.DeliveryStage) error {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "Post",
		"metadata": map[string]any{
			"name":   post.Name,
			"uid":    string(post.UID),
			"labels": map[string]any{v1.LabelStage: string(stage)},
		},
	}}
	return r.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(DeliveryFieldManager), client.ForceOwnership)
}

// queue adds each announcement to the digest of every follower of the post
// who hasn't turned digest emails off.
func (r *DeliveryReconciler) queue(ctx context.Context, post string, out []announce) error {
	var subs v1.SubscriptionList
	if err := r.List(ctx, &subs, client.MatchingFields{index.Post: post}); err != nil {
		return err
	}
	at := metav1.NewTime(r.now().UTC().Truncate(time.Second))
	items := make([]v1.DigestItem, 0, len(out))
	for _, a := range out {
		items = append(items, v1.DigestItem{Event: a.event, Post: post, Changelog: a.changelog, At: at})
	}
	for _, s := range subs.Items {
		if s.DeletionTimestamp != nil {
			continue
		}
		if err := queueDigest(ctx, r.Client, s.Spec.UserRef.Name, items); err != nil {
			return fmt.Errorf("queueing %s for %s: %w", post, s.Spec.UserRef.Name, err)
		}
	}
	return nil
}

// SetupWithManager registers the reconciler for posts, and for the
// releases and changelog entries that link them or their work.
func (r *DeliveryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).
		Named("post-delivery").
		For(&v1.Post{}).
		Watches(&v1.Release{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return requests(obj.(*v1.Release).Status.Posts)
		})).
		Watches(&v1.ChangelogEntry{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			e := obj.(*v1.ChangelogEntry)
			names := slices.Clone(e.Status.Posts)
			for _, ref := range e.Status.IssueRefs {
				var posts v1.PostList
				if err := c.List(ctx, &posts, client.MatchingFields{index.WorkItem: ref}); err != nil {
					logf.FromContext(ctx).Error(err, "Listing the posts a changelog entry links work of", "changelogEntry", e.Name)
					continue
				}
				for _, p := range posts.Items {
					names = append(names, p.Name)
				}
			}
			return requests(names)
		})).
		Complete(r)
}

// requests are reconcile requests for posts, once each. names may be an
// object's list from the cache, so it is copied before it is sorted.
func requests(names []string) []reconcile.Request {
	names = slices.Clone(names)
	slices.Sort(names)
	names = slices.Compact(names)
	out := make([]reconcile.Request, 0, len(names))
	for _, n := range names {
		if n != "" {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: n}})
		}
	}
	return out
}
