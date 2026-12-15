package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

func deliveryPost(state v1.PostState, items ...v1.WorkItem) *v1.Post {
	p := &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud.enhancements.912"}}
	p.Status.State = state
	p.Status.GitHub = &v1.GitHubIssue{Org: "datum-cloud", Repository: "enhancements", Number: 912, CreatedAt: metav1.NewTime(time.Date(2026, 9, 30, 14, 12, 0, 0, time.UTC))}
	if len(items) > 0 {
		p.Status.Delivery = &v1.DeliveryStatus{Work: &v1.DeliveryWork{Items: items}}
	}
	return p
}

func TestDeriveStage(t *testing.T) {
	sub := func(status v1.PostState, prs ...v1.PullRequestRef) v1.WorkItem {
		return v1.WorkItem{Kind: "issue", Ref: "datum-cloud/compute#311", State: "open", Status: status, PullRequests: prs}
	}
	pr := func(state string) v1.WorkItem {
		return v1.WorkItem{Kind: "pullRequest", Ref: "datum-cloud/enhancements#950", State: state}
	}
	shipped := v1.Release{ObjectMeta: metav1.ObjectMeta{Name: "hedy-2-0"}, Status: v1.ReleaseStatus{Shipped: true}}
	open := v1.Release{ObjectMeta: metav1.ObjectMeta{Name: "ada-3-0"}}
	entry := v1.ChangelogEntry{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud.datum.303"}}

	for _, tc := range []struct {
		name  string
		post  *v1.Post
		in    deliveryInputs
		want  v1.DeliveryStage
		cause string
	}{
		{"no status", deliveryPost(v1.PostStateNone), deliveryInputs{}, v1.DeliveryStageRequested, ""},
		{"backlog", deliveryPost(v1.PostStateBacklog), deliveryInputs{}, v1.DeliveryStageRequested, ""},
		{"planning", deliveryPost(v1.PostStatePlanning), deliveryInputs{}, v1.DeliveryStagePlanned, "status planning"},
		{"on deck", deliveryPost(v1.PostStateOnDeck), deliveryInputs{}, v1.DeliveryStagePlanned, "status on-deck"},
		{"in progress", deliveryPost(v1.PostStateInProgress), deliveryInputs{}, v1.DeliveryStagePickedUp, "status in-progress"},
		{"sub-issue in progress", deliveryPost(v1.PostStatePlanning, sub(v1.PostStateInProgress)), deliveryInputs{}, v1.DeliveryStagePickedUp, "datum-cloud/compute#311 in-progress"},
		{"sub-issue done", deliveryPost(v1.PostStateBacklog, sub(v1.PostStateShipped)), deliveryInputs{}, v1.DeliveryStagePickedUp, "datum-cloud/compute#311 shipped"},
		{"sub-issue with an open pull request", deliveryPost(v1.PostStateNone, sub(v1.PostStateNone, v1.PullRequestRef{Ref: "datum-cloud/compute#318", State: "open"})), deliveryInputs{},
			v1.DeliveryStagePickedUp, "datum-cloud/compute#318 open, closes datum-cloud/compute#311"},
		{"sub-issue with only a merged pull request", deliveryPost(v1.PostStateNone, sub(v1.PostStateNone, v1.PullRequestRef{Ref: "datum-cloud/compute#318", State: "merged"})), deliveryInputs{},
			v1.DeliveryStageRequested, ""},
		{"sub-issue not started", deliveryPost(v1.PostStatePlanning, sub(v1.PostStateBacklog)), deliveryInputs{}, v1.DeliveryStagePlanned, "status planning"},
		{"sub-issue closed as not planned", deliveryPost(v1.PostStateNone, sub(v1.PostStateClosed)), deliveryInputs{}, v1.DeliveryStageRequested, ""},
		{"open pull request", deliveryPost(v1.PostStateNone, pr("open")), deliveryInputs{}, v1.DeliveryStagePickedUp, "datum-cloud/enhancements#950 open"},
		{"merged pull request", deliveryPost(v1.PostStateNone, pr("merged")), deliveryInputs{}, v1.DeliveryStagePickedUp, "datum-cloud/enhancements#950 merged"},
		{"shipped", deliveryPost(v1.PostStateShipped), deliveryInputs{}, v1.DeliveryStageReleased, "status shipped"},
		{"release shipped", deliveryPost(v1.PostStateInProgress), deliveryInputs{releases: []v1.Release{open, shipped}}, v1.DeliveryStageReleased, "release hedy-2-0 shipped"},
		{"release open", deliveryPost(v1.PostStateOnDeck), deliveryInputs{releases: []v1.Release{open}}, v1.DeliveryStagePlanned, "status on-deck"},
		{"changelog", deliveryPost(v1.PostStateNone), deliveryInputs{entries: []v1.ChangelogEntry{entry}}, v1.DeliveryStageReleased, "changelog datum-cloud.datum.303"},
		{"changelog of work only", deliveryPost(v1.PostStateNone), deliveryInputs{workEntries: []v1.ChangelogEntry{entry}}, v1.DeliveryStageRequested, ""},
		{"closed not planned", deliveryPost(v1.PostStateClosed, sub(v1.PostStateInProgress)), deliveryInputs{releases: []v1.Release{shipped}, entries: []v1.ChangelogEntry{entry}},
			v1.DeliveryStageClosed, "issue closed as not planned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, cause := deriveStage(tc.post, tc.in)
			if got != tc.want || cause != tc.cause {
				t.Errorf("deriveStage() = %s, %q; want %s, %q", got, cause, tc.want, tc.cause)
			}
		})
	}
}

// TestPartShippedFollowsWorkItems: part-shipped is announced once per work
// item, so an entry renamed (a changelog file's heading fixed) or another
// entry for the same work tells no one again, and a renamed entry takes
// over its record.
func TestPartShippedFollowsWorkItems(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	post := deliveryPost(v1.PostStateNone)
	post.Status.Delivery = &v1.DeliveryStatus{
		Stage: v1.DeliveryStagePickedUp, HighestNotified: v1.DeliveryStagePickedUp,
		Work: &v1.DeliveryWork{Items: []v1.WorkItem{{Kind: "issue", Ref: "acme/dns#620"}, {Kind: "issue", Ref: "acme/dns#700"}}},
	}
	entry := func(name string, refs ...string) v1.ChangelogEntry {
		return v1.ChangelogEntry{ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: v1.ChangelogEntryStatus{PublishedAt: metav1.NewTime(now.Add(-time.Hour)), IssueRefs: refs}}
	}
	step := func(work ...v1.ChangelogEntry) []announce {
		t.Helper()
		d, out := nextDelivery(post, v1.DeliveryStagePickedUp, "status in-progress", work, now)
		post.Status.Delivery.Work.PartShipped = d.PartShipped
		return out
	}
	records := func() string {
		var out []string
		for _, p := range post.Status.Delivery.Work.PartShipped {
			out = append(out, p.Changelog+"="+strings.Join(p.Items, ","))
		}
		return strings.Join(out, " ")
	}

	typo := "acme.docs.2026-12-11-record-sets-folow-a-move"
	fixed := "acme.docs.2026-12-11-record-sets-follow-a-move"
	if out := step(entry(typo, "acme/dns#620", "acme/other#1")); len(out) != 1 || out[0].changelog != typo {
		t.Fatalf("first entry announced %v", out)
	}
	// The heading's typo is fixed: the entry is renamed. No second notice,
	// and the record names the entry that exists.
	if out := step(entry(fixed, "acme/dns#620")); len(out) != 0 {
		t.Errorf("renamed entry announced again: %v", out)
	}
	if got := records(); got != fixed+"=acme/dns#620" {
		t.Errorf("records = %s", got)
	}
	// Another entry for the same work, next to it: nothing announced, and
	// the record stays with the first.
	if out := step(entry(fixed, "acme/dns#620"), entry("acme.datum.310", "acme/dns#620")); len(out) != 0 {
		t.Errorf("a second entry for shipped work announced %v", out)
	}
	// An entry that ships more of the work is announced.
	if out := step(entry(fixed, "acme/dns#620"), entry("acme.datum.311", "ACME/DNS#620", "acme/dns#700")); len(out) != 1 || out[0].changelog != "acme.datum.311" {
		t.Errorf("new work announced %v", out)
	}
	if got := records(); got != fixed+"=acme/dns#620 acme.datum.311=acme/dns#620,acme/dns#700" {
		t.Errorf("records = %s", got)
	}

	// A record from before items were kept gets them when its entry is
	// seen, so it is recognised if renamed later.
	post.Status.Delivery.Work.PartShipped = []v1.PartShipped{{Changelog: "acme.datum.1", At: metav1.NewTime(now)}}
	if out := step(entry("acme.datum.1", "acme/dns#620")); len(out) != 0 {
		t.Errorf("a known entry announced %v", out)
	}
	if got := records(); got != "acme.datum.1=acme/dns#620" {
		t.Errorf("records = %s", got)
	}
}

func TestNextDelivery(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	entry := func(name string) v1.ChangelogEntry {
		return v1.ChangelogEntry{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: v1.ChangelogEntryStatus{PublishedAt: metav1.NewTime(now.Add(-time.Hour))}}
	}
	// step derives the next delivery from the last, as the reconciler does
	// on each change.
	post := deliveryPost(v1.PostStateNone)
	step := func(stage v1.DeliveryStage, cause string, work ...v1.ChangelogEntry) []announce {
		t.Helper()
		d, out := nextDelivery(post, stage, cause, work, now)
		if post.Status.Delivery == nil {
			post.Status.Delivery = &v1.DeliveryStatus{}
		}
		post.Status.Delivery.Stage, post.Status.Delivery.HighestNotified, post.Status.Delivery.History = d.Stage, d.HighestNotified, d.History
		if len(d.PartShipped) > 0 {
			post.Status.Delivery.Work = &v1.DeliveryWork{PartShipped: d.PartShipped}
		}
		return out
	}
	events := func(out []announce) []v1.DigestEvent {
		var evs []v1.DigestEvent
		for _, a := range out {
			evs = append(evs, a.event)
		}
		return evs
	}

	// The first stage is recorded, at the issue's creation for requested,
	// and announced to no one.
	if out := step(v1.DeliveryStageRequested, ""); len(out) != 0 {
		t.Errorf("first stage announced %v", out)
	}
	d := post.Status.Delivery
	if d.HighestNotified != v1.DeliveryStageRequested || len(d.History) != 1 || !d.History[0].At.Equal(&post.Status.GitHub.CreatedAt) {
		t.Errorf("delivery = %+v", d)
	}

	// Planned is never announced.
	if out := step(v1.DeliveryStagePlanned, "status planning"); len(out) != 0 {
		t.Errorf("planned announced %v", out)
	}
	if out := step(v1.DeliveryStagePickedUp, "status in-progress"); !slices.Equal(events(out), []v1.DigestEvent{v1.DigestEventPickedUp}) {
		t.Errorf("picked-up announced %v", events(out))
	}
	// Part of the work ships, then the same entry again.
	if out := step(v1.DeliveryStagePickedUp, "status in-progress", entry("datum-cloud.datum.303")); len(out) != 1 || out[0] != (announce{event: v1.DigestEventPartShipped, changelog: "datum-cloud.datum.303"}) {
		t.Errorf("part shipped announced %v", out)
	}
	if out := step(v1.DeliveryStagePickedUp, "status in-progress", entry("datum-cloud.datum.303")); len(out) != 0 {
		t.Errorf("part shipped announced again: %v", out)
	}
	if ps := post.Status.Delivery.Work.PartShipped; len(ps) != 1 || !ps[0].At.Equal(&metav1.Time{Time: now.Add(-time.Hour)}) {
		t.Errorf("partShipped = %+v", ps)
	}
	// Work pauses: the stage goes back, and nothing is announced until it
	// passes picked-up again.
	if out := step(v1.DeliveryStagePlanned, "status planning"); len(out) != 0 {
		t.Errorf("going back announced %v", out)
	}
	if out := step(v1.DeliveryStagePickedUp, "status in-progress"); len(out) != 0 {
		t.Errorf("picked-up announced twice: %v", out)
	}
	if out := step(v1.DeliveryStageReleased, "changelog datum-cloud.datum.400"); len(out) != 1 || out[0] != (announce{event: v1.DigestEventReleased, changelog: "datum-cloud.datum.400"}) {
		t.Errorf("released announced %v", out)
	}
	// Once released, part-shipped isn't announced.
	if out := step(v1.DeliveryStageReleased, "changelog datum-cloud.datum.400", entry("datum-cloud.datum.401")); len(out) != 0 {
		t.Errorf("part shipped announced after release: %v", out)
	}
	// Closed is announced once, even from released, and nothing after it.
	if out := step(v1.DeliveryStageClosed, "issue closed as not planned"); !slices.Equal(events(out), []v1.DigestEvent{v1.DigestEventClosed}) {
		t.Errorf("closed announced %v", events(out))
	}
	if out := step(v1.DeliveryStageReleased, "status shipped"); len(out) != 0 {
		t.Errorf("announced %v after closed", out)
	}
	if out := step(v1.DeliveryStageClosed, "issue closed as not planned"); len(out) != 0 {
		t.Errorf("closed announced twice: %v", out)
	}
	want := []v1.DeliveryStage{"requested", "planned", "picked-up", "planned", "picked-up", "released", "closed", "released", "closed"}
	var got []v1.DeliveryStage
	for _, ev := range post.Status.Delivery.History {
		got = append(got, ev.Stage)
	}
	if !slices.Equal(got, want) {
		t.Errorf("history = %v, want %v", got, want)
	}

	// A post first seen picked up, with part of its work shipped, records
	// both and announces neither.
	post = deliveryPost(v1.PostStateInProgress)
	if out := step(v1.DeliveryStagePickedUp, "status in-progress", entry("datum-cloud.datum.303")); len(out) != 0 {
		t.Errorf("first delivery announced %v", out)
	}
	if d := post.Status.Delivery; d.HighestNotified != v1.DeliveryStagePickedUp || len(d.Work.PartShipped) != 1 || !d.History[0].At.Equal(&metav1.Time{Time: now}) {
		t.Errorf("delivery = %+v", d)
	}
}

func TestNextDeliveryBoundsHistory(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	post := deliveryPost(v1.PostStateNone)
	post.Status.Delivery = &v1.DeliveryStatus{Stage: v1.DeliveryStagePlanned, HighestNotified: v1.DeliveryStagePickedUp}
	for i := range maxHistory + 5 {
		post.Status.Delivery.History = append(post.Status.Delivery.History, v1.DeliveryEvent{Stage: v1.DeliveryStagePlanned, At: metav1.NewTime(now.Add(time.Duration(i) * time.Minute))})
	}
	d, _ := nextDelivery(post, v1.DeliveryStagePickedUp, "", nil, now)
	if len(d.History) != maxHistory || d.History[maxHistory-1].Stage != v1.DeliveryStagePickedUp {
		t.Errorf("history has %d events ending %+v, want the latest %d", len(d.History), d.History[len(d.History)-1], maxHistory)
	}
}

func TestAddDigestItems(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))
	have := []v1.DigestItem{
		{Event: v1.DigestEventPickedUp, Post: "a", At: at},
		{Event: v1.DigestEventApproved, Submission: "s", At: at},
		{Event: v1.DigestEventPickedUp, Post: "b", At: at},
	}
	got := addDigestItems(have, []v1.DigestItem{{Event: v1.DigestEventReleased, Post: "a", At: at}})
	want := []v1.DigestItem{have[1], have[2], {Event: v1.DigestEventReleased, Post: "a", At: at}}
	if !slices.Equal(got, want) {
		t.Errorf("addDigestItems() = %+v, want %+v", got, want)
	}
	if have[0].Event != v1.DigestEventPickedUp {
		t.Error("addDigestItems changed its input")
	}
	// Part-shipped never replaces a stage the post reached, in the same
	// call or an earlier one; a later part-shipped replaces an earlier one.
	pickedUp := v1.DigestItem{Event: v1.DigestEventPickedUp, Post: "c", At: at}
	shippedA := v1.DigestItem{Event: v1.DigestEventPartShipped, Post: "c", Changelog: "A", At: at}
	shippedB := v1.DigestItem{Event: v1.DigestEventPartShipped, Post: "c", Changelog: "B", At: at}
	for _, tt := range []struct {
		have, add, want []v1.DigestItem
	}{
		{nil, []v1.DigestItem{pickedUp, shippedA, shippedB}, []v1.DigestItem{pickedUp}},
		{[]v1.DigestItem{pickedUp}, []v1.DigestItem{shippedA}, []v1.DigestItem{pickedUp}},
		{nil, []v1.DigestItem{shippedA, shippedB}, []v1.DigestItem{shippedB}},
		{[]v1.DigestItem{shippedA}, []v1.DigestItem{pickedUp}, []v1.DigestItem{pickedUp}},
	} {
		if got := addDigestItems(tt.have, tt.add); !slices.Equal(got, tt.want) {
			t.Errorf("addDigestItems(%+v, %+v) = %+v, want %+v", tt.have, tt.add, got, tt.want)
		}
	}

	var many []v1.DigestItem
	for i := range maxDigestItems {
		many = append(many, v1.DigestItem{Event: v1.DigestEventPickedUp, Post: fmt.Sprint(i), At: at})
	}
	got = addDigestItems(many, []v1.DigestItem{{Event: v1.DigestEventClosed, Post: "new", At: at}})
	if len(got) != maxDigestItems || got[0].Post != "1" || got[len(got)-1].Post != "new" {
		t.Errorf("addDigestItems() over the limit kept %d, first %s", len(got), got[0].Post)
	}
}

// updatePostStatus changes a post's status as feedback-sync would, retrying
// conflicts with the operator's writes.
func updatePostStatus(t *testing.T, c client.Client, name string, change func(*v1.PostStatus)) {
	t.Helper()
	eventually(t, "updating post "+name, func() error {
		var p v1.Post
		if err := c.Get(context.Background(), types.NamespacedName{Name: name}, &p); err != nil {
			return err
		}
		change(&p.Status)
		return c.Status().Update(context.Background(), &p)
	})
}

func digestItems(c client.Client, user string) ([]v1.DigestItem, error) {
	var d v1.FeedbackDigest
	err := c.Get(context.Background(), types.NamespacedName{Name: user}, &d)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return d.Spec.Items, err
}

func wantStage(t *testing.T, c client.Client, name string, stage v1.DeliveryStage) *v1.Post {
	t.Helper()
	var p v1.Post
	eventually(t, fmt.Sprintf("post %s at %s", name, stage), func() error {
		if err := c.Get(context.Background(), types.NamespacedName{Name: name}, &p); err != nil {
			return err
		}
		if d := p.Status.Delivery; d == nil || d.Stage != stage || p.Labels[v1.LabelStage] != string(stage) {
			return fmt.Errorf("delivery %+v, label %q", p.Status.Delivery, p.Labels[v1.LabelStage])
		}
		return nil
	})
	return &p
}

func wantDigest(t *testing.T, c client.Client, user string, want ...v1.DigestItem) {
	t.Helper()
	eventually(t, "digest of "+user, func() error {
		got, err := digestItems(c, user)
		if err != nil {
			return err
		}
		if !slices.EqualFunc(got, want, func(a, b v1.DigestItem) bool {
			return a.Event == b.Event && a.Post == b.Post && a.Changelog == b.Changelog
		}) {
			return fmt.Errorf("items %+v, want %+v", got, want)
		}
		return nil
	})
}

// TestDeliveryWaitsForSyncedWork: the first look at an open post waits for
// feedback-sync to have read its work, so work it already had isn't
// announced; and nothing is announced while a post is hidden, though its
// stage moves on.
func TestDeliveryWaitsForSyncedWork(t *testing.T) {
	now := &clock{now: time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)}
	c := start(t, now)
	ctx := context.Background()
	name := "datum-cloud.enhancements.913"
	if err := c.Create(ctx, &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, &v1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: v1.OwnedName(name, "u1")}, Spec: v1.SubscriptionSpec{PostRef: v1.PostReference{Name: name}, UserRef: v1.UserReference{Name: "u1"}, Reason: v1.SubscriptionReasonManual}}); err != nil {
		t.Fatal(err)
	}
	updatePostStatus(t, c, name, func(st *v1.PostStatus) {
		st.State = v1.PostStateBacklog
		st.GitHub = &v1.GitHubIssue{Org: "datum-cloud", Repository: "enhancements", Number: 913, URL: "https://github.com/datum-cloud/enhancements/issues/913", State: "open"}
	})
	// Without its work synced, the operator leaves the post alone.
	for range 10 {
		var p v1.Post
		if err := c.Get(ctx, types.NamespacedName{Name: name}, &p); err != nil {
			t.Fatal(err)
		}
		if p.Status.Delivery != nil || p.Labels[v1.LabelStage] != "" {
			t.Fatalf("delivery %+v, label %q before the work was synced", p.Status.Delivery, p.Labels[v1.LabelStage])
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The work arrives, already picked up: the first look records it
	// without telling anyone.
	updatePostStatus(t, c, name, func(st *v1.PostStatus) {
		st.Delivery = &v1.DeliveryStatus{Work: &v1.DeliveryWork{Synced: true, Total: 1, Items: []v1.WorkItem{{
			Kind: "issue", Ref: "datum-cloud/compute#400", State: "open", Status: v1.PostStateInProgress,
		}}}}
	})
	if d := wantStage(t, c, name, v1.DeliveryStagePickedUp).Status.Delivery; d.HighestNotified != v1.DeliveryStagePickedUp {
		t.Errorf("delivery = %+v", d)
	}

	// Hidden, the post closes: its stage and highestNotified move on, and
	// its follower isn't told.
	var p v1.Post
	if err := c.Get(ctx, types.NamespacedName{Name: name}, &p); err != nil {
		t.Fatal(err)
	}
	p.Spec.Hidden = true
	if err := c.Update(ctx, &p); err != nil {
		t.Fatal(err)
	}
	updatePostStatus(t, c, name, func(st *v1.PostStatus) { st.State = v1.PostStateClosed })
	if d := wantStage(t, c, name, v1.DeliveryStageClosed).Status.Delivery; d.HighestNotified != v1.DeliveryStageClosed {
		t.Errorf("delivery = %+v", d)
	}
	if items, err := digestItems(c, "u1"); err != nil || len(items) != 0 {
		t.Errorf("digest of u1 = %+v, %v; want nothing", items, err)
	}
}

// TestDeliveryReconciler follows a post from request to release and back,
// and checks what its followers are told.
func TestDeliveryReconciler(t *testing.T) {
	now := &clock{now: time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)}
	c := start(t, now)
	ctx := context.Background()
	name := "datum-cloud.enhancements.912"
	if err := c.Create(ctx, &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
	created := metav1.NewTime(time.Date(2026, 9, 30, 14, 12, 0, 0, time.UTC))
	updatePostStatus(t, c, name, func(st *v1.PostStatus) {
		st.State = v1.PostStateBacklog
		st.GitHub = &v1.GitHubIssue{Org: "datum-cloud", Repository: "enhancements", Number: 912, URL: "https://github.com/datum-cloud/enhancements/issues/912", State: "open", CreatedAt: created}
		st.Delivery = &v1.DeliveryStatus{Work: &v1.DeliveryWork{Synced: true}}
	})
	p := wantStage(t, c, name, v1.DeliveryStageRequested)
	if d := p.Status.Delivery; d.HighestNotified != v1.DeliveryStageRequested || len(d.History) != 1 || !d.History[0].At.Equal(&created) {
		t.Errorf("delivery = %+v", d)
	}

	// u1 follows; u2 follows with digest emails off.
	off := false
	for _, obj := range []client.Object{
		&v1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: v1.OwnedName(name, "u1")}, Spec: v1.SubscriptionSpec{PostRef: v1.PostReference{Name: name}, UserRef: v1.UserReference{Name: "u1"}, Reason: v1.SubscriptionReasonManual}},
		&v1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: v1.OwnedName(name, "u2")}, Spec: v1.SubscriptionSpec{PostRef: v1.PostReference{Name: name}, UserRef: v1.UserReference{Name: "u2"}, Reason: v1.SubscriptionReasonManual}},
		&v1.FeedbackProfile{ObjectMeta: metav1.ObjectMeta{Name: "u2"}, Spec: v1.FeedbackProfileSpec{UserRef: v1.UserReference{Name: "u2"}, DigestEmails: &off}},
	} {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}

	updatePostStatus(t, c, name, func(st *v1.PostStatus) { st.State = v1.PostStatePlanning })
	wantStage(t, c, name, v1.DeliveryStagePlanned)

	// A sub-issue gets an open pull request.
	updatePostStatus(t, c, name, func(st *v1.PostStatus) {
		st.Delivery.Work = &v1.DeliveryWork{Synced: true, Total: 1, Items: []v1.WorkItem{{
			Kind: "issue", Ref: "datum-cloud/compute#311", State: "open", Status: v1.PostStateBacklog,
			PullRequests: []v1.PullRequestRef{{Ref: "datum-cloud/compute#318", State: "open"}},
		}}}
	})
	p = wantStage(t, c, name, v1.DeliveryStagePickedUp)
	if h := p.Status.Delivery.History; h[len(h)-1].Cause != "datum-cloud/compute#318 open, closes datum-cloud/compute#311" {
		t.Errorf("cause = %q", h[len(h)-1].Cause)
	}
	wantDigest(t, c, "u1", v1.DigestItem{Event: v1.DigestEventPickedUp, Post: name})
	// u1's digest is sent, which empties it: a part-shipped line wouldn't
	// replace the picked-up one still waiting.
	eventually(t, "sending u1's digest", func() error {
		var d v1.FeedbackDigest
		if err := c.Get(ctx, types.NamespacedName{Name: "u1"}, &d); err != nil {
			return err
		}
		d.Spec.Items, d.Spec.ItemCount = nil, 0
		return c.Update(ctx, &d)
	})

	// A changelog entry ships the sub-issue but doesn't link the post.
	entry := &v1.ChangelogEntry{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud.datum.303"}}
	if err := c.Create(ctx, entry); err != nil {
		t.Fatal(err)
	}
	entry.Status = v1.ChangelogEntryStatus{Title: "BMC inventory", PublishedAt: metav1.NewTime(now.Now().Add(-time.Hour)), IssueRefs: []string{"datum-cloud/compute#311"}}
	if err := c.Status().Update(ctx, entry); err != nil {
		t.Fatal(err)
	}
	wantDigest(t, c, "u1", v1.DigestItem{Event: v1.DigestEventPartShipped, Post: name, Changelog: entry.Name})
	eventually(t, "partShipped", func() error {
		var p v1.Post
		if err := c.Get(ctx, types.NamespacedName{Name: name}, &p); err != nil {
			return err
		}
		if w := p.Status.Delivery.Work; len(w.PartShipped) != 1 || len(w.Items) != 1 {
			return fmt.Errorf("work = %+v, want the item kept and one entry part-shipped", w)
		}
		return nil
	})

	// The release the post is on ships.
	rel := &v1.Release{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud.enhancements.14"}}
	if err := c.Create(ctx, rel); err != nil {
		t.Fatal(err)
	}
	rel.Status = v1.ReleaseStatus{Title: "Hedy: 2.0", Shipped: true, Posts: []string{name}}
	if err := c.Status().Update(ctx, rel); err != nil {
		t.Fatal(err)
	}
	wantStage(t, c, name, v1.DeliveryStageReleased)
	wantDigest(t, c, "u1", v1.DigestItem{Event: v1.DigestEventReleased, Post: name})

	// The release is reopened: the stage goes back, and no one is told.
	rel.Status.Shipped = false
	if err := c.Status().Update(ctx, rel); err != nil {
		t.Fatal(err)
	}
	p = wantStage(t, c, name, v1.DeliveryStagePickedUp)
	if p.Status.Delivery.HighestNotified != v1.DeliveryStageReleased {
		t.Errorf("highestNotified = %s", p.Status.Delivery.HighestNotified)
	}
	wantDigest(t, c, "u1", v1.DigestItem{Event: v1.DigestEventReleased, Post: name})

	// The issue is closed as not planned.
	updatePostStatus(t, c, name, func(st *v1.PostStatus) { st.State = v1.PostStateClosed })
	wantStage(t, c, name, v1.DeliveryStageClosed)
	wantDigest(t, c, "u1", v1.DigestItem{Event: v1.DigestEventClosed, Post: name})
	if items, err := digestItems(c, "u2"); err != nil || len(items) != 0 {
		t.Errorf("u2, with digest emails off, has %+v, %v", items, err)
	}

	var got v1.Post
	if err := c.Get(ctx, types.NamespacedName{Name: name}, &got); err != nil {
		t.Fatal(err)
	}
	var stages []v1.DeliveryStage
	for _, ev := range got.Status.Delivery.History {
		stages = append(stages, ev.Stage)
	}
	if want := []v1.DeliveryStage{"requested", "planned", "picked-up", "released", "picked-up", "closed"}; !slices.Equal(stages, want) {
		t.Errorf("history = %v, want %v", stages, want)
	}
	for _, m := range got.ManagedFields {
		if m.Manager == DeliveryFieldManager && m.Subresource == "" && m.Operation != metav1.ManagedFieldsOperationApply {
			t.Errorf("%s wrote the post with %s", DeliveryFieldManager, m.Operation)
		}
	}
}
