package controller

import (
	"context"
	"errors"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// scriptedUsers answers organization lookups with orgs, or err when it's set.
type scriptedUsers struct {
	orgs  []string
	err   error
	calls int
}

func (u *scriptedUsers) Organizations(context.Context, string) ([]string, error) {
	u.calls++
	return u.orgs, u.err
}

func (u *scriptedUsers) GitHubLogin(context.Context, string) (string, error) {
	return "gh-u1", nil
}

func TestVoteOrganizationsLookup(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	post := &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud.enhancements.1"}}
	vote := newVote(post.Name, "u1")
	key := types.NamespacedName{Name: vote.Name}
	users := &scriptedUsers{err: errors.New("Milo is down")}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.Vote{}).WithObjects(post, vote).Build()
	r := &VoteReconciler{Client: c, Options: Options{Users: users}}

	reconcile := func() (ctrl.Result, v1.VoteStatus) {
		t.Helper()
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		if err != nil {
			t.Fatal(err)
		}
		var v v1.Vote
		if err := c.Get(ctx, key, &v); err != nil {
			t.Fatal(err)
		}
		return res, v.Status
	}

	// The vote and its follow are recorded, and the lookup is tried again.
	res, st := reconcile()
	if !st.Subscribed || len(st.Organizations) != 0 || st.GitHubLogin != "gh-u1" {
		t.Fatalf("after a failed lookup: %+v", st)
	}
	if res.RequeueAfter != lookupRetry {
		t.Errorf("retry after %s, want %s", res.RequeueAfter, lookupRetry)
	}

	// A follow the voter deletes meanwhile stays deleted.
	sub := &v1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: vote.Name}}
	if err := c.Delete(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if res, _ = reconcile(); res.RequeueAfter != lookupRetry {
		t.Errorf("still failing: retry after %s, want %s", res.RequeueAfter, lookupRetry)
	}

	users.err, users.orgs = nil, []string{"acme"}
	res, st = reconcile()
	if !slices.Equal(st.Organizations, []string{"acme"}) || !res.IsZero() {
		t.Errorf("after Milo is back: organizations %v, result %+v", st.Organizations, res)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(sub), sub); client.IgnoreNotFound(err) != nil || err == nil {
		t.Errorf("the deleted follow came back: %v", err)
	}

	// Recorded organizations are kept as they were.
	calls := users.calls
	users.orgs = []string{"other"}
	if _, st = reconcile(); !slices.Equal(st.Organizations, []string{"acme"}) || users.calls != calls {
		t.Errorf("looked up again: organizations %v, %d calls", st.Organizations, users.calls-calls)
	}

	// Someone with no organizations isn't retried on a timer.
	loner := newVote(post.Name, "u2")
	if err := c.Create(ctx, loner); err != nil {
		t.Fatal(err)
	}
	users.orgs = nil
	key.Name = loner.Name
	for range 2 {
		if res, st = reconcile(); !res.IsZero() || !st.Subscribed {
			t.Errorf("no organizations: result %+v, status %+v", res, st)
		}
	}
}
