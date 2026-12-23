package githubsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// Releases and changelog entries are mirrors: kinds with no spec, whose
// labels and whole status feedback-sync writes from one GitHub item, a
// milestone or a discussion. They are written as posts are:
//
//   - each object's sync holds its lock;
//   - only a direct read of the item creates one: a listing (of a
//     repository's milestones or a category's discussions) updates objects
//     that exist and otherwise has the item read again, which decides;
//   - an update applies labels only to the object it read, by UID, so it
//     never creates one; and status only to the object and resourceVersion
//     it read (applyStatusTo), so an object deleted and created again under
//     the same name isn't given the old one's status;
//   - a read older than the one the object was last synced from is never
//     written over it.

// mirrorKind describes one mirrored kind.
type mirrorKind[T client.Object] struct {
	// kind is the API kind.
	kind string
	// lock prefixes the object's name in Syncer's locks, which posts share.
	lock string
	// newObject returns an empty object to read into.
	newObject func() T
	// status is the synced part of an object's status, for comparing with
	// what an item wants: every field feedback-sync applies, and none it
	// leaves to other writers.
	status func(T) any
	// github is the object's status.github.
	github func(T) *v1.GitHubLink
}

var releaseKind = mirrorKind[*v1.Release]{
	kind:      "Release",
	lock:      "release:",
	newObject: func() *v1.Release { return &v1.Release{} },
	status: func(r *v1.Release) any {
		// coverImage isn't synced: another writer may set it, and
		// feedback-sync's apply leaves it out, so never owns or clears it.
		st := r.Status
		st.CoverImage = ""
		return st
	},
	github: func(r *v1.Release) *v1.GitHubLink { return r.Status.GitHub },
}

var changelogKind = mirrorKind[*v1.ChangelogEntry]{
	kind:      "ChangelogEntry",
	lock:      "changelogentry:",
	newObject: func() *v1.ChangelogEntry { return &v1.ChangelogEntry{} },
	status:    func(e *v1.ChangelogEntry) any { return e.Status },
	github:    func(e *v1.ChangelogEntry) *v1.GitHubLink { return e.Status.GitHub },
}

// kindName is a kind as it reads in a message: "post", "release",
// "changelog entry".
func kindName(kind string) string {
	if kind == "ChangelogEntry" {
		return "changelog entry"
	}
	return strings.ToLower(kind)
}

// mirrorWrite is what one read of a GitHub item wants its object to be.
type mirrorWrite struct {
	name string
	// keep is false when the object shouldn't exist: why says why.
	keep bool
	why  string
	// labels and status are what the object should have when keep is set.
	// status has the kind's status type.
	labels map[string]string
	status any
	// updatedAt is when GitHub last changed the item, as of the read.
	updatedAt time.Time
}

// writeMirror makes the object named in w match it. fresh says w comes from
// a direct read of the item; when it doesn't and the object doesn't exist,
// or is gone by the time it is written, reread reads the item again and
// syncs from that. The caller holds the object's lock.
func writeMirror[T client.Object](ctx context.Context, s *Syncer, k mirrorKind[T], w mirrorWrite, fresh bool, reread func() (Result, error)) (Result, error) {
	obj := k.newObject()
	err := s.reader().Get(ctx, client.ObjectKey{Name: w.name}, obj)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("reading %s %s: %w", kindName(k.kind), w.name, err)
	}
	if exists {
		if gh := k.github(obj); gh != nil && gh.UpdatedAt != nil && w.updatedAt.UTC().Truncate(time.Second).Before(gh.UpdatedAt.Time) {
			// The object was synced from a newer read, as when a webhook read
			// the item after a sweep listed it. Writing this one would undo it.
			logf.FromContext(ctx).V(1).Info("Skipping a read older than its object", "kind", k.kind, "name", w.name)
			return Unchanged, nil
		}
	}
	if !w.keep {
		if !exists {
			return Skipped, nil
		}
		return removeMirror(ctx, s, k, w.name, w.why)
	}
	if !exists && !fresh {
		logf.FromContext(ctx).V(1).Info("Reading a new object's item before creating it", "kind", k.kind, "name", w.name)
		return reread()
	}
	if !exists {
		return createMirror(ctx, s, k, w)
	}
	if obj.GetDeletionTimestamp() != nil {
		return "", fmt.Errorf("%s %s is being deleted; it is created again on the next sync", kindName(k.kind), w.name)
	}

	res := Unchanged
	rv := obj.GetResourceVersion()
	if !sameLabels(mirrorLabels(obj.GetLabels()), w.labels) {
		got, err := s.applyLabelsTo(ctx, k.kind, w.name, w.labels, obj.GetUID())
		if err != nil {
			return goneMirror(ctx, s, k, w, fresh, reread, err)
		}
		rv = got.GetResourceVersion()
		res = Updated
	}
	if !equality.Semantic.DeepEqual(k.status(obj), w.status) {
		if err := s.applyMirrorStatus(ctx, k.kind, w.name, w.status, obj, rv); err != nil {
			return goneMirror(ctx, s, k, w, fresh, reread, err)
		}
		res = Updated
	}
	return res, nil
}

// goneMirror handles a failed update. When the object it read is gone (the
// cache still had it, or it was deleted since), an older read can't bring
// it back: the item is read again. A direct read creates it.
func goneMirror[T client.Object](ctx context.Context, s *Syncer, k mirrorKind[T], w mirrorWrite, fresh bool, reread func() (Result, error), err error) (Result, error) {
	if !errors.Is(err, errGone) {
		return "", err
	}
	if !fresh {
		logf.FromContext(ctx).V(1).Info("Reading the item of an object that is gone before creating it", "kind", k.kind, "name", w.name)
		return reread()
	}
	return createMirror(ctx, s, k, w)
}

// createMirror creates the object by applying its labels, then applies its
// status to the object the labels went to. The object may already exist
// when the read said it didn't (a stale cache, or another writer); it is
// Updated then.
func createMirror[T client.Object](ctx context.Context, s *Syncer, k mirrorKind[T], w mirrorWrite) (Result, error) {
	got, err := s.applyLabelsTo(ctx, k.kind, w.name, w.labels, "")
	if err != nil {
		return "", err
	}
	_, synced, _ := unstructured.NestedMap(got.Object, "status", "github")
	cur := k.newObject()
	cur.SetName(w.name)
	cur.SetUID(got.GetUID())
	if err := s.applyMirrorStatus(ctx, k.kind, w.name, w.status, cur, got.GetResourceVersion()); err != nil {
		if synced {
			return "", err
		}
		// Without its status the new object would list as a real one with
		// no title, so it goes again; the next sync creates it. The UID
		// precondition leaves alone an object created since.
		uid := got.GetUID()
		if derr := s.Client.Delete(ctx, cur, client.Preconditions{UID: &uid}); derr != nil && !apierrors.IsNotFound(derr) && !apierrors.IsConflict(derr) {
			return "", errors.Join(err, fmt.Errorf("removing %s %s, created without its status: %w", kindName(k.kind), w.name, derr))
		}
		return "", err
	}
	if synced {
		return Updated, nil
	}
	logf.FromContext(ctx).Info("Created "+kindName(k.kind), "name", w.name)
	return Created, nil
}

// applyMirrorStatus applies the whole of status, as FieldManager, to obj,
// which had resourceVersion rv (see applyStatusTo).
func (s *Syncer) applyMirrorStatus(ctx context.Context, kind, name string, status any, obj client.Object, rv string) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	var st map[string]any
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       kind,
		"metadata":   map[string]any{"name": name},
		"status":     st,
	}}
	if err := applyStatusTo(ctx, s.Client, u, obj.GetUID(), rv, FieldManager); err != nil {
		return fmt.Errorf("applying status to %s %s: %w", kindName(kind), name, err)
	}
	return nil
}

// removeMirror deletes an object whose item is gone or no longer belongs to
// the source, if there is one.
func removeMirror[T client.Object](ctx context.Context, s *Syncer, k mirrorKind[T], name, why string) (Result, error) {
	obj := k.newObject()
	err := s.reader().Get(ctx, client.ObjectKey{Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return Skipped, nil
	}
	if err != nil {
		return "", fmt.Errorf("reading %s %s: %w", kindName(k.kind), name, err)
	}
	if obj.GetDeletionTimestamp() != nil {
		return Deleted, nil
	}
	uid := obj.GetUID()
	err = s.Client.Delete(ctx, obj, client.Preconditions{UID: &uid})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		// Gone already, or another object has its name now.
		return Skipped, nil
	}
	if err != nil {
		return "", fmt.Errorf("deleting %s %s: %w", kindName(k.kind), name, err)
	}
	logf.FromContext(ctx).Info("Deleted "+kindName(k.kind), "name", name, "reason", why)
	return Deleted, nil
}

// mirrorLabels are the labels feedback-sync owns among a release's or
// changelog entry's labels.
func mirrorLabels(labels map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range labels {
		if k == v1.LabelOrg || k == v1.SearchTenantLabel || strings.HasPrefix(k, v1.CategoryLabelPrefix) {
			out[k] = v
		}
	}
	return out
}

// splitName parses an object name "<org>.<repository>.<number>". Org names
// and numbers have no dots; repository names may.
func splitName(name string) (org, repo string, number int32, ok bool) {
	first := strings.IndexByte(name, '.')
	last := strings.LastIndexByte(name, '.')
	if first <= 0 || last <= first+1 {
		return "", "", 0, false
	}
	n, err := strconv.ParseInt(name[last+1:], 10, 32)
	if err != nil || n <= 0 {
		return "", "", 0, false
	}
	return name[:first], name[first+1 : last], int32(n), true
}

// listOwned lists the objects of a kind named for org's items.
func listOwned[T client.Object](ctx context.Context, s *Syncer, list client.ObjectList, items func() []T, org string) ([]T, error) {
	if err := s.reader().List(ctx, list); err != nil {
		return nil, err
	}
	prefix := strings.ToLower(org) + "."
	var out []T
	for _, o := range items() {
		if strings.HasPrefix(o.GetName(), prefix) {
			out = append(out, o)
		}
	}
	return out, nil
}

// syncedTime is a GitHub time as status stores it: UTC, whole seconds.
func syncedTime(t time.Time) *metav1.Time {
	m := metav1.NewTime(t.UTC().Truncate(time.Second))
	return &m
}

// existingPost reports whether the post name exists and stands for its own
// issue: it isn't being deleted, and wasn't merged into another.
func (s *Syncer) existingPost(ctx context.Context, name string) (bool, error) {
	var post v1.Post
	err := s.reader().Get(ctx, client.ObjectKey{Name: name}, &post)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading post %s: %w", name, err)
	}
	return post.DeletionTimestamp == nil && post.Status.MergedInto == "", nil
}
