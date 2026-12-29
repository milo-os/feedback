// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

func daysIn(n int) metav1.Time { return metav1.NewTime(day0.AddDate(0, 0, n)) }

func voteBy(user, post string, day int, orgs ...string) v1.Vote {
	return v1.Vote{ObjectMeta: metav1.ObjectMeta{Name: v1.OwnedName(post, user), CreationTimestamp: daysIn(day)},
		Spec:   v1.VoteSpec{PostRef: v1.PostReference{Name: post}, UserRef: v1.UserReference{Name: user}},
		Status: v1.VoteStatus{Organizations: orgs}}
}

func followBy(user, post string, day int) v1.Subscription {
	return v1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: v1.OwnedName(post, user), CreationTimestamp: daysIn(day)},
		Spec: v1.SubscriptionSpec{PostRef: v1.PostReference{Name: post}, UserRef: v1.UserReference{Name: user}}}
}

func sentBy(user, name, title, org string, day int) v1.Submission {
	return v1.Submission{ObjectMeta: metav1.ObjectMeta{Name: name, UID: uidOf(name), CreationTimestamp: daysIn(day)},
		Spec: v1.SubmissionSpec{UserRef: v1.UserReference{Name: user}, Kind: v1.SubmissionKindIdea, Title: title, Body: "The body of " + title,
			Context: v1.SubmissionContext{Organization: org, Project: org + "-web"}}}
}

func uidOf(name string) types.UID { return types.UID("uid-" + name) }

func checked(name string, security bool) v1.SubmissionReview {
	return v1.SubmissionReview{ObjectMeta: metav1.ObjectMeta{Name: name,
		OwnerReferences: []metav1.OwnerReference{{Kind: "Submission", Name: name, UID: uidOf(name)}}},
		Status: v1.SubmissionReviewStatus{Triage: &v1.SubmissionTriage{LikelySecurityIssue: security}}}
}

// staffFake has two members of acme, somebody who left it, and a stranger.
func staffFake() *fakeAPI {
	f := roadmap()
	f.members = map[string][]string{"acme": {"ann", "bo"}, "empty": nil}
	f.staffVotes = []v1.Vote{
		voteBy("ann", wildcard, 1),
		voteBy("left", wildcard, 2, "acme"),
		voteBy("stranger", probes, 9, "other"),
	}
	f.staffFollows = []v1.Subscription{
		followBy("ann", wildcard, 1), followBy("bo", bareMet, 5), followBy("left", wildcard, 2), followBy("stranger", probes, 9),
		followBy("bo", "datum-cloud.gone.1", 0),
	}
	f.staffSubmissions = []v1.Submission{
		sentBy("ann", "sub-aaaaa", "Private networks", "acme", 1),
		sentBy("ann", "sub-bbbbb", "Leaked tokens", "acme", 2),
		sentBy("bo", "sub-ccccc", "Side project wish", "side", 3),
		sentBy("bo", "sub-ddddd", "Not looked at", "unchecked-org", 4),
		sentBy("stranger", "sub-eeeee", "Somebody else's", "other", 5),
		// Anyone can name acme in what they send.
		sentBy("outsider", "sub-fffff", "Claims to be acme", "acme", 0),
	}
	f.reviews = []v1.SubmissionReview{checked("sub-aaaaa", false), checked("sub-bbbbb", true), checked("sub-ccccc", false), checked("sub-fffff", false), {ObjectMeta: metav1.ObjectMeta{Name: "sub-ddddd"}}}
	return f
}

func noneOf(t *testing.T, got string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if strings.Contains(got, u) {
			t.Errorf("output has %q:\n%s", u, got)
		}
	}
}

func TestStaffOrganization(t *testing.T) {
	f := staffFake()
	for i := range f.posts {
		if f.posts[i].Name == bareMet {
			f.posts[i].Spec.Hidden = true
		}
	}
	r := run(t, f, nil, "staff", "organization", "acme")
	if r.err != nil {
		t.Fatal(r.err)
	}
	wantOut(t, r.out,
		"Feedback they sent", "sub-ddddd", "not checked for security yet", "bo",
		"sub-ccccc", "in review", "Side project wish", "side",
		"sub-bbbbb", "may be a security issue", "sub-aaaaa", "Private networks",
		"sub-fffff", "Claims to be acme", "outsider (not a member now)",
		"Posts they voted for or follow", bareMet, "planning", "(hidden)", wildcard, "in-progress", "requested", "2", "1", "Wildcard hostnames",
		"datum-cloud.gone.1", "no longer exists")
	noneOf(t, r.out, "Leaked tokens", "Not looked at", "unchecked-org", "The body of", "stranger", "Somebody else's", probes)

	r = run(t, f, nil, "staff", "org", "organizations/acme", "-o", "json")
	var got accountReport
	if err := json.Unmarshal([]byte(r.out), &got); err != nil || r.err != nil {
		t.Fatal(err, r.err)
	}
	if len(got.Submissions) != 5 || len(got.Posts) != 3 || got.Organization != "acme" {
		t.Fatalf("report = %+v", got)
	}
	want := []accountPerson{{User: "ann", Voted: true, Following: true}, {User: "left", Voted: true, NotAMemberNow: true}}
	if people := got.Posts[1].People; len(people) != 2 || people[0] != want[0] || people[1] != want[1] {
		t.Errorf("people = %+v, want %+v", people, want)
	}
	if s := got.Submissions[0]; s.SecurityCheck != checkNotChecked || s.Title != "" || s.Organization != "" || s.Project != "" {
		t.Errorf("unchecked submission = %+v", s)
	}
	for i, s := range got.Submissions {
		if s.NotAMemberNow != (i == 4) {
			t.Errorf("%s from %s: notAMemberNow = %v", s.Name, s.User, s.NotAMemberNow)
		}
	}
	noneOf(t, r.out, "Leaked tokens", "Not looked at", "unchecked-org", "The body of")

	r = run(t, f, nil, "staff", "organization", "empty")
	if r.err != nil || !strings.Contains(r.out, "This organization hasn't sent any feedback, or voted") {
		t.Errorf("nothing = %q, %v", r.out, r.err)
	}
	if r = run(t, f, nil, "staff", "organization", "nobody"); r.err == nil || !strings.Contains(r.err.Error(), "no organization named nobody") {
		t.Errorf("missing organization = %v", r.err)
	}
}

func TestStaffUser(t *testing.T) {
	f := staffFake()
	r := run(t, f, nil, "staff", "user", "users/ann")
	if r.err != nil {
		t.Fatal(r.err)
	}
	wantOut(t, r.out, "sub-bbbbb", "sub-aaaaa", "Private networks", wildcard, "yes", "yes")
	noneOf(t, r.out, "sub-ccccc", bareMet, "SENT FROM")
	for _, user := range f.askedFor {
		if user != "ann" {
			t.Errorf("asked for %q, want only ann", user)
		}
	}

	// Somebody else's title can't drive the terminal.
	f.staffSubmissions = []v1.Submission{sentBy("ann", "sub-aaaaa", "Red\x1b[31m\u202e\nalert", "acme", 1)}
	if r = run(t, f, nil, "staff", "user", "ann"); !strings.Contains(r.out, "Red[31m alert") {
		t.Errorf("title isn't cleaned: %q", r.out)
	}
}

// Nothing that can carry a submission's words is printed before its security
// check passes, in any format.
func TestStaffWithholdsUncheckedText(t *testing.T) {
	const name, reason = "admin-token-in-logs", "The admin token is in the logs"
	f := staffFake()
	s := sentBy("ann", name, "Token leak", "acme", 1)
	s.Status = v1.SubmissionStatus{Phase: v1.SubmissionPhaseRejected, Reason: reason}
	f.staffSubmissions = []v1.Submission{s}
	// Left behind by a deleted submission of the same name.
	stale := checked(name, false)
	stale.OwnerReferences[0].UID = "uid-deleted"
	unowned := checked(name, false)
	unowned.OwnerReferences = nil
	for _, reviews := range [][]v1.SubmissionReview{nil, {checked(name, true)}, {stale}, {unowned}} {
		f.reviews = reviews
		for _, format := range []string{"table", "json", "yaml"} {
			r := run(t, f, nil, "staff", "organization", "acme", "-o", format)
			if r.err != nil {
				t.Fatal(r.err)
			}
			noneOf(t, r.out, name, reason, "Token leak", "acme-web")
			if want := map[string]string{"table": "(withheld)", "json": `"nameWithheld": true`, "yaml": "nameWithheld: true"}[format]; !strings.Contains(r.out, want) {
				t.Errorf("%s doesn't say the name is withheld:\n%s", format, r.out)
			}
		}
	}
	f.reviews = []v1.SubmissionReview{checked(name, false)}
	wantOut(t, run(t, f, nil, "staff", "user", "ann").out, name, "not accepted", "Token leak", reason)
}

func TestStaffAccess(t *testing.T) {
	f := staffFake()
	f.submissionsErr = &forbiddenError{"submissions is forbidden"}
	r := run(t, f, nil, "staff", "user", "ann")
	if r.err != nil {
		t.Fatal(r.err)
	}
	wantOut(t, r.out, "You can't read the feedback they sent: submissions is forbidden", wildcard)

	// A failed check never lets the text through.
	f = staffFake()
	f.reviewsErr = errors.New("boom")
	if r = run(t, f, nil, "staff", "user", "ann"); r.err == nil || r.out != "" {
		t.Errorf("no reviews = %q, %v", r.out, r.err)
	}

	f = staffFake()
	f.staffErr = &forbiddenError{"votes is forbidden"}
	if r = run(t, f, nil, "staff", "user", "ann"); r.err == nil || !strings.Contains(r.err.Error(), "only for Datum staff") {
		t.Errorf("not staff = %v", r.err)
	}

	for _, bad := range []string{"", "..", "a/b", "ann,spec.x=y", "ann@example.test"} {
		f := staffFake()
		for _, kind := range []string{"user", "organization"} {
			if r := run(t, f, nil, "staff", kind, bad); !r.usage() || len(f.askedFor) > 0 {
				t.Errorf("staff %s %q = %v, want a usage error with nothing read", kind, bad, r.err)
			}
		}
	}
}

func TestStaffReadsAtThePlatform(t *testing.T) {
	m, c := newMilo(t)
	ctx := context.Background()
	items := func(items ...any) func(http.ResponseWriter, request) {
		return func(w http.ResponseWriter, _ request) { reply(w, 200, map[string]any{"items": items}) }
	}
	m.routes["GET "+feedbackAPI+"/votes"] = items(map[string]any{"metadata": map[string]any{"name": "v"}})
	m.routes["GET "+feedbackAPI+"/subscriptions"] = items()
	m.routes["GET "+feedbackAPI+"/submissionreviews"] = items()
	m.routes["GET "+feedbackAPI+"/submissions"] = func(w http.ResponseWriter, _ request) {
		reply(w, 403, map[string]any{"message": "submissions is forbidden"})
	}
	m.routes["GET "+resourceManagerAPI+"/namespaces/organization-acme/organizationmemberships"] = items(
		map[string]any{"spec": map[string]any{"userRef": map[string]any{"name": "ann"}}},
		map[string]any{"spec": map[string]any{}})

	if votes, err := c.allVotes(ctx, "ann"); err != nil || len(votes) != 1 {
		t.Errorf("allVotes() = %v, %v", votes, err)
	}
	if q := m.last(feedbackAPI + "/votes").query; !strings.Contains(q, "fieldSelector=spec.userRef.name%3Dann") {
		t.Errorf("votes query = %q", q)
	}
	if _, err := c.allSubscriptions(ctx, ""); err != nil {
		t.Error(err)
	}
	if q := m.last(feedbackAPI + "/subscriptions").query; strings.Contains(q, "fieldSelector") {
		t.Errorf("everyone's follows query = %q", q)
	}
	if _, err := c.allSubmissionReviews(ctx); err != nil {
		t.Error(err)
	}
	if _, err := c.allSubmissions(ctx, "ann"); !errors.Is(err, errForbidden) || err.Error() != "submissions is forbidden" {
		t.Errorf("allSubmissions() = %v, want forbidden", err)
	}
	if ids, err := c.organizationMembers(ctx, "acme"); err != nil || len(ids) != 1 || ids[0] != "ann" {
		t.Errorf("organizationMembers() = %v, %v", ids, err)
	}
	// An organization with nobody in it is told apart from a missing one.
	for _, org := range []string{"empty", "missing"} {
		m.routes["GET "+resourceManagerAPI+"/namespaces/organization-"+org+"/organizationmemberships"] = items()
	}
	m.routes["GET "+resourceManagerAPI+"/organizations/empty"] = items()
	if ids, err := c.organizationMembers(ctx, "empty"); err != nil || len(ids) != 0 {
		t.Errorf("organizationMembers(empty) = %v, %v", ids, err)
	}
	if _, err := c.organizationMembers(ctx, "missing"); !errors.Is(err, errNotFound) {
		t.Errorf("organizationMembers(missing) = %v, want errNotFound", err)
	}
	if _, err := c.platformPost(ctx, "a.b.1"); !errors.Is(err, errNotFound) {
		t.Errorf("platformPost(missing) = %v", err)
	}
	// Staff reads never go through the caller's own context.
	for _, p := range m.paths() {
		if strings.HasPrefix(p, userBase) {
			t.Errorf("read %s", p)
		}
	}
}
