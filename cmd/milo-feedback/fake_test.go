// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// fakeAPI is Datum Cloud for one user, in memory.
type fakeAPI struct {
	posts       []v1.Post
	votes       map[string]bool
	follows     map[string]bool
	submissions []v1.Submission
	reports     []v1.SecurityReport

	// searchHits are the names a search returns; searchErr fails it.
	searchHits []string
	searchErr  error
	// selectors and queries record what was asked for.
	selectors, queries []string
	// uploads records "<resource> <name> <type>" for each file sent.
	uploads   []string
	uploadErr error
	createErr error

	// What staff see across every user. staffErr fails the votes list, and
	// submissionsErr the submissions list.
	staffVotes       []v1.Vote
	staffFollows     []v1.Subscription
	staffSubmissions []v1.Submission
	reviews          []v1.SubmissionReview
	reviewsErr       error
	members          map[string][]string
	staffErr         error
	submissionsErr   error
	// askedFor records the user of each staff list.
	askedFor []string
}

func (f *fakeAPI) allVotes(_ context.Context, user string) ([]v1.Vote, error) {
	f.askedFor = append(f.askedFor, user)
	return slices.Clone(f.staffVotes), f.staffErr
}

func (f *fakeAPI) allSubscriptions(_ context.Context, user string) ([]v1.Subscription, error) {
	f.askedFor = append(f.askedFor, user)
	return slices.Clone(f.staffFollows), nil
}

func (f *fakeAPI) allSubmissions(_ context.Context, user string) ([]v1.Submission, error) {
	f.askedFor = append(f.askedFor, user)
	return slices.Clone(f.staffSubmissions), f.submissionsErr
}

func (f *fakeAPI) allSubmissionReviews(context.Context) ([]v1.SubmissionReview, error) {
	return f.reviews, f.reviewsErr
}

func (f *fakeAPI) platformPost(ctx context.Context, name string) (*v1.Post, error) {
	return f.getPost(ctx, name)
}

func (f *fakeAPI) organizationMembers(_ context.Context, organization string) ([]string, error) {
	ids, ok := f.members[organization]
	if !ok {
		return nil, errNotFound
	}
	return ids, nil
}

func newFake(posts ...v1.Post) *fakeAPI {
	return &fakeAPI{posts: posts, votes: map[string]bool{}, follows: map[string]bool{}}
}

var day0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// post is a post with what the commands print.
func post(name, title string, state v1.PostState, votes int32, changedDaysAgo int) v1.Post {
	p := v1.Post{ObjectMeta: metav1.ObjectMeta{Name: name}}
	p.Status.Title, p.Status.State, p.Status.Votes.Total = title, state, votes
	p.Status.GitHub = &v1.GitHubIssue{URL: "https://github.com/x/" + name, CreatedAt: metav1.NewTime(day0)}
	p.Status.Delivery = &v1.DeliveryStatus{Stage: v1.DeliveryStageRequested, History: []v1.DeliveryEvent{
		{Stage: v1.DeliveryStageRequested, At: metav1.NewTime(day0.AddDate(0, 0, 14-changedDaysAgo))},
	}}
	return p
}

func (f *fakeAPI) listPosts(_ context.Context, selector string) ([]v1.Post, error) {
	f.selectors = append(f.selectors, selector)
	return slices.Clone(f.posts), nil
}

func (f *fakeAPI) getPost(_ context.Context, name string) (*v1.Post, error) {
	for i := range f.posts {
		if f.posts[i].Name == name {
			return &f.posts[i], nil
		}
	}
	return nil, errNotFound
}

func (f *fakeAPI) searchPosts(_ context.Context, query string, limit int) ([]string, error) {
	f.queries = append(f.queries, query)
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	hits := f.searchHits
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func sorted(set map[string]bool) []string {
	var names []string
	for name := range set {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (f *fakeAPI) listVotes(context.Context) ([]v1.Vote, error) {
	var out []v1.Vote
	for _, name := range sorted(f.votes) {
		out = append(out, v1.Vote{Spec: v1.VoteSpec{PostRef: v1.PostReference{Name: name}}})
	}
	return out, nil
}

func (f *fakeAPI) createVote(_ context.Context, post string) error {
	if f.votes[post] {
		return errExists
	}
	// The operator follows the post for a voter.
	f.votes[post], f.follows[post] = true, true
	return nil
}

func (f *fakeAPI) deleteVote(_ context.Context, post string) error {
	if !f.votes[post] {
		return errNotFound
	}
	delete(f.votes, post)
	return nil
}

func (f *fakeAPI) listSubscriptions(context.Context) ([]v1.Subscription, error) {
	var out []v1.Subscription
	for _, name := range sorted(f.follows) {
		out = append(out, v1.Subscription{Spec: v1.SubscriptionSpec{PostRef: v1.PostReference{Name: name}}})
	}
	return out, nil
}

func (f *fakeAPI) createSubscription(_ context.Context, post string) error {
	if f.follows[post] {
		return errExists
	}
	f.follows[post] = true
	return nil
}

func (f *fakeAPI) deleteSubscription(_ context.Context, post string) error {
	if !f.follows[post] {
		return errNotFound
	}
	delete(f.follows, post)
	return nil
}

func (f *fakeAPI) listSubmissions(context.Context) ([]v1.Submission, error) {
	return slices.Clone(f.submissions), nil
}

func (f *fakeAPI) createSubmission(_ context.Context, spec v1.SubmissionSpec) (*v1.Submission, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	s := v1.Submission{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("sub-%d", len(f.submissions)+1), CreationTimestamp: metav1.NewTime(day0)}, Spec: spec}
	f.submissions = append(f.submissions, s)
	return &s, nil
}

func (f *fakeAPI) listSecurityReports(context.Context) ([]v1.SecurityReport, error) {
	return slices.Clone(f.reports), nil
}

func (f *fakeAPI) getSecurityReport(_ context.Context, name string) (*v1.SecurityReport, error) {
	for i := range f.reports {
		if f.reports[i].Name == name {
			return &f.reports[i], nil
		}
	}
	return nil, errNotFound
}

func (f *fakeAPI) createSecurityReport(_ context.Context, spec v1.SecurityReportSpec) (*v1.SecurityReport, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	r := v1.SecurityReport{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("sec-%d", len(f.reports)+1), CreationTimestamp: metav1.NewTime(day0)}, Spec: spec}
	f.reports = append(f.reports, r)
	return &r, nil
}

func (f *fakeAPI) upload(_ context.Context, resource, name, contentType string, data []byte) (v1.AttachmentReference, error) {
	if f.uploadErr != nil {
		return v1.AttachmentReference{}, f.uploadErr
	}
	f.uploads = append(f.uploads, fmt.Sprintf("%s %s %s %d", resource, name, contentType, len(data)))
	return v1.AttachmentReference{UploadRef: fmt.Sprintf("att-%d", len(f.uploads)), Name: name, ContentType: contentType}, nil
}

func (f *fakeAPI) clientVersion(context.Context) string { return "datumctl@v9.9.9, feedback@test" }

// result is what one run of the plugin printed and returned.
type result struct {
	out, notes string
	err        error
}

// usage reports whether the run failed as a usage error.
func (r result) usage() bool {
	_, ok := errors.AsType[*usageError](r.err)
	return ok
}

// run runs the plugin with args against the fake. typed is what the person
// types; nil means there is no terminal.
func run(t *testing.T, f *fakeAPI, typed *string, args ...string) result {
	t.Helper()
	t.Setenv("DATUM_ORG", "acme")
	t.Setenv("DATUM_PROJECT", "web")
	var out, notes bytes.Buffer
	term := &terminal{err: &notes, in: bufio.NewReader(strings.NewReader(""))}
	if typed != nil {
		term.interactive, term.in = true, bufio.NewReader(strings.NewReader(*typed))
	}
	root := newRootCommand(&out, func() (api, error) { return f, nil }, term)
	root.SetArgs(args)
	root.SetErr(&notes)
	root.SetIn(strings.NewReader("from stdin\n"))
	root.SetContext(context.Background())
	err := root.Execute()
	return result{out: out.String(), notes: notes.String(), err: err}
}

func typed(s string) *string { return &s }

// wantOut fails unless the output has every one of want, in order.
func wantOut(t *testing.T, got string, want ...string) {
	t.Helper()
	rest := got
	for _, w := range want {
		i := strings.Index(rest, w)
		if i < 0 {
			t.Fatalf("output doesn't have %q (in order):\n%s", w, got)
		}
		rest = rest[i+len(w):]
	}
}
