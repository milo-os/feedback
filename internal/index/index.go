// Package index registers the cache field indexes the reconcilers and
// webhooks share.
package index

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

const (
	// Post indexes votes and subscriptions by spec.postRef.name.
	Post = "spec.postRef.name"
	// Owner indexes user-owned objects by spec.userRef.name.
	Owner = "spec.userRef.name"
	// FromSubmission indexes posts by the submission they were created from
	// (v1alpha1.FromSubmissionAnnotation).
	FromSubmission = "metadata.annotations.fromSubmission"
	// MergedInto indexes posts by status.mergedInto.
	MergedInto = "status.mergedInto"
	// Posts indexes releases and changelog entries by the posts in
	// status.posts.
	Posts = "status.posts"
	// IssueRefs indexes changelog entries by status.issueRefs.
	IssueRefs = "status.issueRefs"
	// WorkItem indexes posts by the refs of their work items and of the
	// pull requests that close them (status.delivery.work.items).
	WorkItem = "status.delivery.work.items.ref"
)

// Add registers every index with mgr. Call it once, before mgr starts.
func Add(ctx context.Context, mgr manager.Manager) error {
	idx := mgr.GetFieldIndexer()
	for _, i := range []struct {
		obj   client.Object
		field string
		fn    client.IndexerFunc
	}{
		{&v1.Vote{}, Post, func(o client.Object) []string { return []string{o.(*v1.Vote).Spec.PostRef.Name} }},
		{&v1.Subscription{}, Post, func(o client.Object) []string { return []string{o.(*v1.Subscription).Spec.PostRef.Name} }},
		{&v1.Submission{}, Owner, func(o client.Object) []string { return []string{o.(*v1.Submission).Spec.UserRef.Name} }},
		{&v1.Post{}, MergedInto, func(o client.Object) []string {
			if into := o.(*v1.Post).Status.MergedInto; into != "" {
				return []string{into}
			}
			return nil
		}},
		{&v1.Release{}, Posts, func(o client.Object) []string { return o.(*v1.Release).Status.Posts }},
		{&v1.ChangelogEntry{}, Posts, func(o client.Object) []string { return o.(*v1.ChangelogEntry).Status.Posts }},
		{&v1.ChangelogEntry{}, IssueRefs, func(o client.Object) []string { return o.(*v1.ChangelogEntry).Status.IssueRefs }},
		{&v1.Post{}, WorkItem, func(o client.Object) []string {
			d := o.(*v1.Post).Status.Delivery
			if d == nil || d.Work == nil {
				return nil
			}
			var refs []string
			for _, it := range d.Work.Items {
				refs = append(refs, it.Ref)
				for _, pr := range it.PullRequests {
					refs = append(refs, pr.Ref)
				}
			}
			return refs
		}},
		{&v1.Post{}, FromSubmission, func(o client.Object) []string {
			if s := o.GetAnnotations()[v1.FromSubmissionAnnotation]; s != "" {
				return []string{s}
			}
			return nil
		}},
	} {
		if err := idx.IndexField(ctx, i.obj, i.field, i.fn); err != nil {
			return err
		}
	}
	return nil
}
