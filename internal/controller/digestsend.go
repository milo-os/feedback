package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// DigestLines is how many lines each list of a digest email shows. More
// than that ends the list with "and N more", linking to My feedback. The
// EmailTemplate in config/milo/notification has this many slots per list.
const DigestLines = 10

// digestItemsAnnotation is on each digest Email: the digest items it
// covers, so a digest whose Email was created but not yet cleared is
// cleared of exactly those items and no others.
const digestItemsAnnotation = "feedback.miloapis.com/digest-items"

// emailGVK is Milo's Email. It is created as unstructured, so the operator
// needs no informer for it and no dependency on Milo's API types.
var emailGVK = schema.GroupVersionKind{Group: "notification.miloapis.com", Version: "v1alpha1", Kind: "Email"}

// DigestEmail configures the daily digest email. A zero PortalURL turns
// sending off, so the queue only grows, as before.
type DigestEmail struct {
	// Hour is the UTC hour of the day digests are sent at, 0 to 23.
	Hour int
	// PortalURL is the cloud portal's address, e.g. https://cloud.datum.net.
	// Every line links into it, and so does the way out of the emails.
	PortalURL string
	// Namespace is the Milo namespace Emails are created in.
	Namespace string
	// Template is the name of the feedback digest EmailTemplate.
	Template string
}

// DigestSendReconciler turns each user's FeedbackDigest into at most one
// Milo Email a day.
//
// A day is the 24 hours from DigestEmail.Hour UTC. A digest is due in a day
// when it holds an item queued before the day began, so something queued
// at 10:00 goes out at the hour that day and something queued just after
// the hour waits for the next one. A digest whose Email was missed, say
// because the operator was down at the hour, goes out when it is back.
//
// The Email is named after the user and the day, so a day never gets two.
// Its annotation lists the items it covers. Once it exists the digest is
// cleared of those items and status.lastSentAt and status.lastEmail are
// set. A crash between the two finds the Email on the next run and only
// clears the digest. Items queued after the Email was made stay for the
// next day.
//
// Each line is built when the email is sent: a post that is gone or hidden
// by then is left out, since its followers can't open it. A digest left
// with nothing to say is cleared without an email, and so is the digest of
// someone who turned digest emails off after the items were queued.
type DigestSendReconciler struct {
	client.Client
	Options
	Email DigestEmail
}

// Reconcile implements reconcile.Reconciler.
func (r *DigestSendReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.Email.PortalURL == "" {
		return ctrl.Result{}, nil
	}
	var d v1.FeedbackDigest
	if err := r.Get(ctx, req.NamespacedName, &d); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if d.DeletionTimestamp != nil || len(d.Spec.Items) == 0 {
		return ctrl.Result{}, nil
	}
	now := r.now().UTC()
	day := digestDay(now, r.Email.Hour)
	next := day.Add(24 * time.Hour)
	if !slices.ContainsFunc(d.Spec.Items, func(it v1.DigestItem) bool { return it.At.Time.Before(day) }) {
		return ctrl.Result{RequeueAfter: next.Sub(now)}, nil
	}

	name := digestEmailName(d.Name, day)
	covered, err := r.existingEmail(ctx, name)
	if err != nil {
		return ctrl.Result{}, err
	}
	sent := covered != nil
	if !sent {
		var email *unstructured.Unstructured
		email, covered, err = r.build(ctx, &d, name)
		if err != nil {
			return ctrl.Result{}, err
		}
		if email != nil {
			if err := r.Create(ctx, email); err != nil && !apierrors.IsAlreadyExists(err) {
				return ctrl.Result{}, fmt.Errorf("creating Email %s: %w", name, err)
			} else if apierrors.IsAlreadyExists(err) {
				// Another run made it first: clear what that one covered.
				if covered, err = r.existingEmail(ctx, name); err != nil {
					return ctrl.Result{}, err
				}
			}
			sent = true
			log.FromContext(ctx).Info("Sent feedback digest", "user", d.Name, "email", name, "items", len(covered))
		}
	}

	// Clear the items the Email covers, at the resourceVersion read, so an
	// item queued meanwhile is never lost: the update conflicts and the
	// next run finds the Email and clears again.
	keep := slices.DeleteFunc(slices.Clone(d.Spec.Items), func(it v1.DigestItem) bool { return covered[digestItemKey(it)] })
	if len(keep) != len(d.Spec.Items) {
		d.Spec.Items = keep
		d.Spec.ItemCount = int32(len(keep))
		if err := r.Update(ctx, &d); err != nil {
			return ctrl.Result{}, err
		}
	}
	if sent && d.Status.LastEmail != name {
		at := metav1.NewTime(now.Truncate(time.Second))
		d.Status.LastSentAt, d.Status.LastEmail = &at, name
		if err := r.Status().Update(ctx, &d); err != nil {
			return ctrl.Result{}, err
		}
	}
	if len(keep) > 0 {
		return ctrl.Result{RequeueAfter: next.Sub(now)}, nil
	}
	return ctrl.Result{}, nil
}

// digestDay is the start of the digest day now is in: the most recent
// hour:00 UTC at or before now.
func digestDay(now time.Time, hour int) time.Time {
	day := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, time.UTC)
	if now.Before(day) {
		day = day.AddDate(0, 0, -1)
	}
	return day
}

// digestEmailName names a user's Email for one digest day.
func digestEmailName(user string, day time.Time) string {
	return "feedback-digest-" + user + "-" + day.Format("20060102")
}

// digestItemKey identifies an item in an Email's annotation.
func digestItemKey(it v1.DigestItem) string {
	return strings.Join([]string{string(it.Event), it.Post, it.Submission, it.Changelog, it.At.UTC().Format(time.RFC3339)}, "|")
}

// existingEmail returns the items the named Email covers, or nil when there
// is no such Email.
func (r *DigestSendReconciler) existingEmail(ctx context.Context, name string) (map[string]bool, error) {
	email := &unstructured.Unstructured{}
	email.SetGroupVersionKind(emailGVK)
	err := r.Get(ctx, client.ObjectKey{Namespace: r.Email.Namespace, Name: name}, email)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading Email %s: %w", name, err)
	}
	var keys []string
	if raw := email.GetAnnotations()[digestItemsAnnotation]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &keys); err != nil {
			return nil, fmt.Errorf("reading %s on Email %s: %w", digestItemsAnnotation, name, err)
		}
	}
	covered := make(map[string]bool, len(keys))
	for _, k := range keys {
		covered[k] = true
	}
	return covered, nil
}

// digestLine is one line of a digest email.
type digestLine struct {
	title, note, url, shippedURL string
}

// build makes the Email for d, and returns the items it covers: every item,
// including those left out because their post is gone or hidden. It returns
// a nil Email when there is nothing to send: no line survived, or the user
// turned digest emails off.
func (r *DigestSendReconciler) build(ctx context.Context, d *v1.FeedbackDigest, name string) (*unstructured.Unstructured, map[string]bool, error) {
	covered := make(map[string]bool, len(d.Spec.Items))
	keys := make([]string, 0, len(d.Spec.Items))
	for _, it := range d.Spec.Items {
		k := digestItemKey(it)
		covered[k] = true
		keys = append(keys, k)
	}

	var profile v1.FeedbackProfile
	if err := r.Get(ctx, client.ObjectKey{Name: d.Name}, &profile); err != nil && !apierrors.IsNotFound(err) {
		return nil, nil, err
	}
	if off := profile.Spec.DigestEmails; off != nil && !*off {
		return nil, covered, nil
	}

	var yours, following []digestLine
	for _, it := range d.Spec.Items {
		line, ok, err := r.line(ctx, it)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			continue
		}
		switch it.Event {
		case v1.DigestEventApproved, v1.DigestEventMerged, v1.DigestEventRejected:
			yours = append(yours, line)
		default:
			following = append(following, line)
		}
	}
	if len(yours) == 0 && len(following) == 0 {
		return nil, covered, nil
	}

	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, nil, err
	}
	email := &unstructured.Unstructured{}
	email.SetGroupVersionKind(emailGVK)
	email.SetNamespace(r.Email.Namespace)
	email.SetName(name)
	email.SetAnnotations(map[string]string{digestItemsAnnotation: string(raw)})
	email.SetLabels(map[string]string{"feedback.miloapis.com/user": d.Name})
	vars := digestVariables(yours, following, r.portal("/feedback/mine"), r.portal("/account/notifications"))
	email.Object["spec"] = map[string]any{
		"templateRef": map[string]any{"name": r.Email.Template},
		"recipient":   map[string]any{"userRef": map[string]any{"name": d.Name}},
		"variables":   vars,
		"priority":    "low",
	}
	return email, covered, nil
}

// line builds the line for one item. ok is false when the item is left
// out: its post or submission is gone, or its post is hidden.
func (r *DigestSendReconciler) line(ctx context.Context, it v1.DigestItem) (digestLine, bool, error) {
	if it.Event == v1.DigestEventRejected {
		var sub v1.Submission
		if err := r.Get(ctx, client.ObjectKey{Name: it.Submission}, &sub); err != nil {
			return digestLine{}, false, client.IgnoreNotFound(err)
		}
		note := "Not taken forward"
		if reason := strings.TrimSpace(sub.Status.Reason); reason != "" {
			note += ": " + reason
		}
		return digestLine{title: sub.Spec.Title, note: note, url: r.portal("/feedback/mine")}, true, nil
	}

	var post v1.Post
	if err := r.Get(ctx, client.ObjectKey{Name: it.Post}, &post); err != nil {
		return digestLine{}, false, client.IgnoreNotFound(err)
	}
	if post.Spec.Hidden || post.Status.Title == "" {
		return digestLine{}, false, nil
	}
	line := digestLine{title: post.Status.Title, url: r.portal("/feedback/posts/" + url.PathEscape(post.Name))}
	switch it.Event {
	case v1.DigestEventApproved:
		line.note = "Your feedback is now on the roadmap"
	case v1.DigestEventMerged:
		line.note = "Your feedback was added to this request"
	case v1.DigestEventPickedUp:
		line.note = "Picked up"
	case v1.DigestEventPartShipped:
		line.note = "Part of it has shipped"
	case v1.DigestEventReleased:
		line.note = "Released"
	case v1.DigestEventClosed:
		line.note = "Closed"
	default:
		return digestLine{}, false, nil
	}
	if it.Changelog != "" {
		var entry v1.ChangelogEntry
		if err := r.Get(ctx, client.ObjectKey{Name: it.Changelog}, &entry); client.IgnoreNotFound(err) != nil {
			return digestLine{}, false, err
		} else if err == nil && entry.Status.GitHub != nil {
			line.shippedURL = entry.Status.GitHub.URL
		}
	}
	return line, true, nil
}

func (r *DigestSendReconciler) portal(path string) string {
	return strings.TrimRight(r.Email.PortalURL, "/") + path
}

// digestVariables are the Email's variables. Each list fills up to
// DigestLines numbered slots, Feedback1Title to Feedback10Title and
// Following1Title to Following10Title, each with its Note and URL, and
// FollowingNShippedURL for a line with a changelog entry. Unused slots are
// left out: Milo refuses an empty value, and the template skips a missing
// one. FeedbackMore and FollowingMore say how many lines didn't fit.
func digestVariables(yours, following []digestLine, mine, settings string) []any {
	vars := []any{
		variable("MyFeedbackURL", mine),
		variable("SettingsURL", settings),
	}
	for _, list := range []struct {
		prefix string
		lines  []digestLine
	}{{"Feedback", yours}, {"Following", following}} {
		for i, l := range list.lines {
			if i == DigestLines {
				vars = append(vars, variable(list.prefix+"More", fmt.Sprintf("and %d more", len(list.lines)-DigestLines)))
				break
			}
			n := list.prefix + strconv.Itoa(i+1)
			vars = append(vars, variable(n+"Title", l.title), variable(n+"Note", l.note), variable(n+"URL", l.url))
			if l.shippedURL != "" {
				vars = append(vars, variable(n+"ShippedURL", l.shippedURL))
			}
		}
	}
	return vars
}

func variable(name, value string) map[string]any {
	return map[string]any{"name": name, "value": value}
}

// SetupWithManager registers the reconciler.
func (r *DigestSendReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("digest-send").
		For(&v1.FeedbackDigest{}).
		Complete(r)
}
