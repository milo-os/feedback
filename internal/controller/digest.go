package controller

import (
	"context"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// maxDigestItems is the most items a FeedbackDigest holds (its MaxItems).
// The oldest are dropped first.
const maxDigestItems = 500

// queueDigest adds items to the user's FeedbackDigest, named after the
// user, creating it if need be. A digest holds one line per post: an item
// replaces any earlier one for its post. Nothing is queued for a user who
// turned digest emails off in their FeedbackProfile.
//
// The digest is read and written back at the resourceVersion read, so two
// writers never lose each other's items: the loser gets a conflict and is
// retried.
func queueDigest(ctx context.Context, c client.Client, user string, items []v1.DigestItem) error {
	var profile v1.FeedbackProfile
	err := c.Get(ctx, client.ObjectKey{Name: user}, &profile)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil && profile.Spec.DigestEmails != nil && !*profile.Spec.DigestEmails {
		return nil
	}

	var d v1.FeedbackDigest
	err = c.Get(ctx, client.ObjectKey{Name: user}, &d)
	if apierrors.IsNotFound(err) {
		d = v1.FeedbackDigest{
			ObjectMeta: metav1.ObjectMeta{Name: user},
			Spec:       v1.FeedbackDigestSpec{UserRef: v1.UserReference{Name: user}},
		}
		d.Spec.Items = addDigestItems(nil, items)
		d.Spec.ItemCount = int32(len(d.Spec.Items))
		return c.Create(ctx, &d)
	}
	if err != nil {
		return err
	}
	want := addDigestItems(d.Spec.Items, items)
	if slices.Equal(want, d.Spec.Items) {
		return nil
	}
	d.Spec.Items = want
	d.Spec.ItemCount = int32(len(want))
	return c.Update(ctx, &d)
}

// addDigestItems returns have with items added, each replacing an earlier
// item for its post or submission, oldest first and at most maxDigestItems.
func addDigestItems(have, items []v1.DigestItem) []v1.DigestItem {
	out := slices.Clone(have)
	for _, it := range items {
		out = slices.DeleteFunc(out, func(x v1.DigestItem) bool {
			return (it.Post != "" && x.Post == it.Post) || (it.Submission != "" && x.Submission == it.Submission)
		})
		out = append(out, it)
	}
	if n := len(out); n > maxDigestItems {
		out = out[n-maxDigestItems:]
	}
	return out
}
