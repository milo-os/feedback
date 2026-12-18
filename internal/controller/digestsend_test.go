package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// The digest day starts at 15:00 UTC in these tests.
var digestStart = time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)

func at(t time.Time) metav1.Time { return metav1.NewTime(t) }

func newDigestSender(t *testing.T, now time.Time, objs ...client.Object) (*DigestSendReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(emailGVK, meta.RESTScopeNamespace)
	for _, kind := range []string{"FeedbackDigest", "FeedbackProfile", "Post", "Submission", "ChangelogEntry"} {
		mapper.Add(v1.SchemeGroupVersion.WithKind(kind), meta.RESTScopeRoot)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).
		WithStatusSubresource(&v1.FeedbackDigest{}).WithObjects(objs...).Build()
	r := &DigestSendReconciler{
		Client:  c,
		Options: Options{Now: func() time.Time { return now }},
		Email:   DigestEmail{Hour: 15, PortalURL: "https://cloud.example.com/", Namespace: "milo-system", Template: "feedback-digest"},
	}
	return r, c
}

func digest(user string, items ...v1.DigestItem) *v1.FeedbackDigest {
	return &v1.FeedbackDigest{
		ObjectMeta: metav1.ObjectMeta{Name: user},
		Spec:       v1.FeedbackDigestSpec{UserRef: v1.UserReference{Name: user}, Items: items, ItemCount: int32(len(items))},
	}
}

func post(name, title string, hidden bool) *v1.Post {
	return &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.PostSpec{Hidden: hidden}, Status: v1.PostStatus{Title: title}}
}

func reconcileDigest(t *testing.T, r *DigestSendReconciler, user string) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: user}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func getEmail(t *testing.T, c client.Client, name string) (*unstructured.Unstructured, bool) {
	t.Helper()
	e := &unstructured.Unstructured{}
	e.SetGroupVersionKind(emailGVK)
	err := c.Get(context.Background(), client.ObjectKey{Namespace: "milo-system", Name: name}, e)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return e, true
}

func emailVars(t *testing.T, e *unstructured.Unstructured) map[string]string {
	t.Helper()
	list, _, _ := unstructured.NestedSlice(e.Object, "spec", "variables")
	out := map[string]string{}
	for _, v := range list {
		m := v.(map[string]any)
		out[m["name"].(string)] = m["value"].(string)
	}
	return out
}

func getDigest(t *testing.T, c client.Client, user string) *v1.FeedbackDigest {
	t.Helper()
	var d v1.FeedbackDigest
	if err := c.Get(context.Background(), client.ObjectKey{Name: user}, &d); err != nil {
		t.Fatal(err)
	}
	return &d
}

func TestDigestDay(t *testing.T) {
	for _, tc := range []struct{ now, want time.Time }{
		{digestStart, digestStart},
		{digestStart.Add(-time.Second), digestStart.AddDate(0, 0, -1)},
		{digestStart.Add(9 * time.Hour), digestStart},
	} {
		if got := digestDay(tc.now, 15); !got.Equal(tc.want) {
			t.Errorf("digestDay(%v) = %v, want %v", tc.now, got, tc.want)
		}
	}
}

// Something queued after the hour waits for the next day.
func TestDigestWaitsForTheHour(t *testing.T) {
	now := digestStart.Add(time.Hour)
	r, c := newDigestSender(t, now,
		digest("u1", v1.DigestItem{Event: v1.DigestEventPickedUp, Post: "p1", At: at(digestStart.Add(time.Minute))}),
		post("p1", "Object storage", false))

	res := reconcileDigest(t, r, "u1")
	if want := 23 * time.Hour; res.RequeueAfter != want {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, want)
	}
	if _, ok := getEmail(t, c, "feedback-digest-u1-20261218"); ok {
		t.Fatal("sent an email before the hour")
	}
}

// One email with both lists, then the digest is empty and says what was sent.
func TestDigestSendsOneEmailAndClears(t *testing.T) {
	now := digestStart.Add(2 * time.Minute)
	queued := at(digestStart.Add(-5 * time.Hour))
	r, c := newDigestSender(t, now,
		digest("u1",
			v1.DigestItem{Event: v1.DigestEventApproved, Post: "p1", At: queued},
			v1.DigestItem{Event: v1.DigestEventRejected, Submission: "sub-1", At: queued},
			v1.DigestItem{Event: v1.DigestEventReleased, Post: "p2", Changelog: "c1", At: queued},
			v1.DigestItem{Event: v1.DigestEventPickedUp, Post: "hidden", At: queued},
		),
		post("p1", "Remember the last project", false),
		post("p2", "Object storage", false),
		post("hidden", "Something staff hid", true),
		&v1.Submission{ObjectMeta: metav1.ObjectMeta{Name: "sub-1"}, Spec: v1.SubmissionSpec{Title: "Dark mode for invoices"},
			Status: v1.SubmissionStatus{Phase: v1.SubmissionPhaseRejected, Reason: "Invoices are PDFs"}},
		&v1.ChangelogEntry{ObjectMeta: metav1.ObjectMeta{Name: "c1"}, Status: v1.ChangelogEntryStatus{
			Title: "Object storage", GitHub: &v1.GitHubLink{URL: "https://github.com/datum-cloud/changelog/discussions/7"}}},
	)

	if res := reconcileDigest(t, r, "u1"); res.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v for an emptied digest", res.RequeueAfter)
	}
	e, ok := getEmail(t, c, "feedback-digest-u1-20261218")
	if !ok {
		t.Fatal("no email")
	}
	if got, _, _ := unstructured.NestedString(e.Object, "spec", "recipient", "userRef", "name"); got != "u1" {
		t.Fatalf("recipient = %q", got)
	}
	if got, _, _ := unstructured.NestedString(e.Object, "spec", "templateRef", "name"); got != "feedback-digest" {
		t.Fatalf("template = %q", got)
	}
	want := map[string]string{
		"MyFeedbackURL":        "https://cloud.example.com/feedback/mine",
		"SettingsURL":          "https://cloud.example.com/account/notifications",
		"Feedback1Title":       "Remember the last project",
		"Feedback1Note":        "Your feedback is now on the roadmap",
		"Feedback1URL":         "https://cloud.example.com/feedback/posts/p1",
		"Feedback2Title":       "Dark mode for invoices",
		"Feedback2Note":        "Not taken forward: Invoices are PDFs",
		"Feedback2URL":         "https://cloud.example.com/feedback/mine",
		"Following1Title":      "Object storage",
		"Following1Note":       "Released",
		"Following1URL":        "https://cloud.example.com/feedback/posts/p2",
		"Following1ShippedURL": "https://github.com/datum-cloud/changelog/discussions/7",
	}
	got := emailVars(t, e)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("variables = %v, want exactly %v (the hidden post is left out)", got, want)
	}
	var keys []string
	if err := json.Unmarshal([]byte(e.GetAnnotations()[digestItemsAnnotation]), &keys); err != nil || len(keys) != 4 {
		t.Fatalf("annotation covers %v (err %v), want all 4 items, the hidden one too", keys, err)
	}

	d := getDigest(t, c, "u1")
	if len(d.Spec.Items) != 0 || d.Spec.ItemCount != 0 {
		t.Fatalf("digest not cleared: %+v", d.Spec)
	}
	if d.Status.LastEmail != "feedback-digest-u1-20261218" || d.Status.LastSentAt == nil {
		t.Fatalf("status = %+v", d.Status)
	}
}

// A day never gets a second email: what arrives after it was sent waits.
func TestDigestSendsOnceADay(t *testing.T) {
	now := digestStart.Add(time.Hour)
	queued := at(digestStart.Add(-time.Hour))
	r, c := newDigestSender(t, now,
		digest("u1", v1.DigestItem{Event: v1.DigestEventPickedUp, Post: "p1", At: queued}),
		post("p1", "One", false), post("p2", "Two", false))
	reconcileDigest(t, r, "u1")

	// An item dated before the hour arrives after the email (a review made
	// at 14:00 and queued late, say).
	d := getDigest(t, c, "u1")
	d.Spec.Items = append(d.Spec.Items, v1.DigestItem{Event: v1.DigestEventClosed, Post: "p2", At: queued})
	d.Spec.ItemCount = 1
	if err := c.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	res := reconcileDigest(t, r, "u1")
	if want := 23 * time.Hour; res.RequeueAfter != want {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, want)
	}
	e, _ := getEmail(t, c, "feedback-digest-u1-20261218")
	if got := emailVars(t, e)["Following1Title"]; got != "One" {
		t.Fatalf("today's email was changed: Following1Title = %q", got)
	}
	if d := getDigest(t, c, "u1"); len(d.Spec.Items) != 1 || d.Spec.Items[0].Post != "p2" {
		t.Fatalf("want the late item kept for tomorrow, got %+v", d.Spec.Items)
	}

	// Tomorrow it goes.
	r.Options.Now = func() time.Time { return now.Add(24 * time.Hour) }
	reconcileDigest(t, r, "u1")
	if e, ok := getEmail(t, c, "feedback-digest-u1-20261219"); !ok || emailVars(t, e)["Following1Title"] != "Two" {
		t.Fatal("the late item wasn't sent the next day")
	}
}

// A crash after the Email was made but before the digest was cleared: the
// next run clears what the Email covers, sends nothing, and keeps the rest.
func TestDigestRecoversAfterACrash(t *testing.T) {
	now := digestStart.Add(time.Hour)
	sent := v1.DigestItem{Event: v1.DigestEventPickedUp, Post: "p1", At: at(digestStart.Add(-time.Hour))}
	later := v1.DigestItem{Event: v1.DigestEventReleased, Post: "p2", At: at(digestStart.Add(30 * time.Minute))}
	keys, _ := json.Marshal([]string{digestItemKey(sent)})
	email := &unstructured.Unstructured{}
	email.SetGroupVersionKind(emailGVK)
	email.SetNamespace("milo-system")
	email.SetName("feedback-digest-u1-20261218")
	email.SetAnnotations(map[string]string{digestItemsAnnotation: string(keys)})
	email.Object["spec"] = map[string]any{"templateRef": map[string]any{"name": "feedback-digest"}}

	r, c := newDigestSender(t, now, digest("u1", sent, later), post("p1", "One", false), post("p2", "Two", false), email)
	reconcileDigest(t, r, "u1")

	e, _ := getEmail(t, c, "feedback-digest-u1-20261218")
	if _, changed := e.Object["spec"].(map[string]any)["variables"]; changed {
		t.Fatal("the existing email was rewritten")
	}
	d := getDigest(t, c, "u1")
	if len(d.Spec.Items) != 1 || d.Spec.Items[0].Post != "p2" {
		t.Fatalf("want only the later item kept, got %+v", d.Spec.Items)
	}
	if d.Status.LastEmail != "feedback-digest-u1-20261218" {
		t.Fatalf("status not recorded: %+v", d.Status)
	}
}

// No email for someone who turned them off, or when every line is left out;
// the digest is cleared either way.
func TestDigestClearsWithoutSending(t *testing.T) {
	off := false
	queued := at(digestStart.Add(-time.Hour))
	for name, objs := range map[string][]client.Object{
		"emails off": {
			digest("u1", v1.DigestItem{Event: v1.DigestEventPickedUp, Post: "p1", At: queued}),
			post("p1", "One", false),
			&v1.FeedbackProfile{ObjectMeta: metav1.ObjectMeta{Name: "u1"}, Spec: v1.FeedbackProfileSpec{DigestEmails: &off}},
		},
		"nothing left to say": {
			digest("u1",
				v1.DigestItem{Event: v1.DigestEventPickedUp, Post: "hidden", At: queued},
				v1.DigestItem{Event: v1.DigestEventReleased, Post: "deleted", At: queued}),
			post("hidden", "Hidden", true),
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, c := newDigestSender(t, digestStart.Add(time.Minute), objs...)
			reconcileDigest(t, r, "u1")
			if _, ok := getEmail(t, c, "feedback-digest-u1-20261218"); ok {
				t.Fatal("sent an email")
			}
			d := getDigest(t, c, "u1")
			if len(d.Spec.Items) != 0 {
				t.Fatalf("digest not cleared: %+v", d.Spec.Items)
			}
			if d.Status.LastEmail != "" || d.Status.LastSentAt != nil {
				t.Fatalf("status claims an email was sent: %+v", d.Status)
			}
		})
	}
}

// A list longer than the template's slots ends with "and N more".
func TestDigestCapsEachList(t *testing.T) {
	queued := at(digestStart.Add(-time.Hour))
	objs := []client.Object{}
	var items []v1.DigestItem
	for i := range DigestLines + 2 {
		name := fmt.Sprintf("p%d", i)
		objs = append(objs, post(name, "Post "+name, false))
		items = append(items, v1.DigestItem{Event: v1.DigestEventPickedUp, Post: name, At: queued})
	}
	objs = append(objs, digest("u1", items...))
	r, c := newDigestSender(t, digestStart.Add(time.Minute), objs...)
	reconcileDigest(t, r, "u1")

	e, _ := getEmail(t, c, "feedback-digest-u1-20261218")
	vars := emailVars(t, e)
	if vars["FollowingMore"] != "and 2 more" {
		t.Fatalf("FollowingMore = %q", vars["FollowingMore"])
	}
	if _, ok := vars[fmt.Sprintf("Following%dTitle", DigestLines+1)]; ok {
		t.Fatal("filled a slot the template doesn't have")
	}
	if _, ok := vars["FeedbackMore"]; ok {
		t.Fatal("FeedbackMore set for an empty list")
	}
}

// Without a portal address nothing is sent and the queue is left alone.
func TestDigestOffWithoutPortalURL(t *testing.T) {
	r, c := newDigestSender(t, digestStart.Add(time.Minute),
		digest("u1", v1.DigestItem{Event: v1.DigestEventPickedUp, Post: "p1", At: at(digestStart.Add(-time.Hour))}),
		post("p1", "One", false))
	r.Email.PortalURL = ""
	reconcileDigest(t, r, "u1")
	if _, ok := getEmail(t, c, "feedback-digest-u1-20261218"); ok {
		t.Fatal("sent an email")
	}
	if d := getDigest(t, c, "u1"); len(d.Spec.Items) != 1 {
		t.Fatal("cleared the digest")
	}
}

// Against a real API server, with the CRDs as generated: one send creates
// the Email, clears the digest and records the send in its status.
func TestDigestSendAgainstAPIServer(t *testing.T) {
	now := &clock{now: time.Now().UTC()}
	hour := now.Now().Hour()
	c := startWith(t, now, func(o *Options) {
		o.Digest = DigestEmail{Hour: hour, PortalURL: "https://cloud.example.com", Namespace: "milo-system", Template: "feedback-digest"}
	})
	ctx := context.Background()
	ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "milo-system"}}}
	if err := c.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	p := post("datum-cloud.enhancements.7", "Object storage", false)
	status := p.Status
	if err := c.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	p.Status = status
	if err := c.Status().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	day := digestDay(now.Now(), hour)
	if err := c.Create(ctx, digest("u1", v1.DigestItem{Event: v1.DigestEventPickedUp, Post: p.Name, At: at(day.Add(-time.Hour))})); err != nil {
		t.Fatal(err)
	}

	name := digestEmailName("u1", day)
	eventually(t, "digest sent and recorded", func() error {
		e := &unstructured.Unstructured{}
		e.SetGroupVersionKind(emailGVK)
		if err := c.Get(ctx, client.ObjectKey{Namespace: "milo-system", Name: name}, e); err != nil {
			return err
		}
		var d v1.FeedbackDigest
		if err := c.Get(ctx, client.ObjectKey{Name: "u1"}, &d); err != nil {
			return err
		}
		if len(d.Spec.Items) != 0 {
			return errorf("digest still holds its items")
		}
		if d.Status.LastEmail != name || d.Status.LastSentAt == nil {
			return errorf("status not recorded: " + fmt.Sprintf("%+v", d.Status))
		}
		return nil
	})
}
