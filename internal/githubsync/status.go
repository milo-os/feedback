package githubsync

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// errGone is the error of a write to an object that no longer exists. It may
// have been deleted, or deleted and created again under the same name.
var errGone = errors.New("it no longer exists")

// statusAttempts is how many times applyStatusTo applies a status to an
// object that keeps changing under it.
const statusAttempts = 5

// applyStatusTo applies u's status, as manager, to the object with uid, which
// had resourceVersion rv when it was read, and to no other.
//
// A status apply ignores metadata.uid, and never creates an object, but it
// would write to an object deleted and created again under the same name.
// So the apply carries rv: resourceVersions are never reused, so it only
// lands on the object it was read from, unchanged since. On a conflict it
// reads the object again and, if it is still the one with uid, applies
// with its new resourceVersion. If the object is gone or another has its
// name, nothing is written and the error is errGone.
func applyStatusTo(ctx context.Context, c client.Client, u *unstructured.Unstructured, uid types.UID, rv, manager string) error {
	if uid == "" || rv == "" {
		return fmt.Errorf("applying the status of %s %s: no uid and resourceVersion to apply it to", u.GetKind(), u.GetName())
	}
	var err error
	for range statusAttempts {
		obj := u.DeepCopy()
		obj.SetResourceVersion(rv)
		err = c.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.FieldOwner(manager), client.ForceOwnership)
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: %w", errGone, err)
		}
		if !apierrors.IsConflict(err) {
			return err
		}
		cur := &unstructured.Unstructured{}
		cur.SetGroupVersionKind(u.GroupVersionKind())
		if gerr := c.Get(ctx, client.ObjectKey{Name: u.GetName()}, cur); apierrors.IsNotFound(gerr) {
			return fmt.Errorf("%w: %w", errGone, err)
		} else if gerr != nil {
			return fmt.Errorf("%w; reading it again: %w", err, gerr)
		}
		if cur.GetUID() != uid {
			return fmt.Errorf("%w: another %s has its name: %w", errGone, u.GetKind(), err)
		}
		rv = cur.GetResourceVersion()
	}
	return err
}

// uidRefused reports whether the API server refused an apply that carried
// metadata.uid because no object with that uid has the name: NotFound or
// Conflict when there is no object, Invalid when another has the name.
func uidRefused(err error) bool {
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		return true
	}
	var st apierrors.APIStatus
	if !apierrors.IsInvalid(err) || !errors.As(err, &st) || st.Status().Details == nil {
		return false
	}
	for _, cause := range st.Status().Details.Causes {
		if cause.Field == "metadata.uid" {
			return true
		}
	}
	return false
}
