package controller

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.miloapis.com/feedback/internal/attachments"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// DefaultAttachmentRetention is how long a decided submission keeps its
// attachments.
const DefaultAttachmentRetention = 90 * 24 * time.Hour

// RetentionReconciler deletes a submission's attachments once its decision
// is Options.Retention old. Staff need the files to decide and for a while
// after, to answer questions about the decision; nobody needs a stranger's
// screenshots and logs for ever.
//
// The submission itself stays, so its submitter still sees what they sent and
// what became of it. status.attachmentsDeletedAt says the files are gone, and
// spec.attachments still lists what they were.
//
// A submission that hasn't been decided keeps its files however old it is,
// and so does a security report: those are the Security Team's records.
type RetentionReconciler struct {
	client.Client
	Options
}

// Reconcile implements reconcile.Reconciler.
func (r *RetentionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.Retention <= 0 || r.Files == nil {
		return ctrl.Result{}, nil
	}
	var sub v1.Submission
	if err := r.Get(ctx, req.NamespacedName, &sub); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if sub.DeletionTimestamp != nil || len(sub.Spec.Attachments) == 0 || sub.Status.AttachmentsDeletedAt != nil {
		return ctrl.Result{}, nil
	}
	var review v1.SubmissionReview
	if err := r.Get(ctx, req.NamespacedName, &review); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	decided, ok := decidedAt(&review)
	if !ok {
		// Not decided yet, or not carried out. The review changing brings
		// the submission back here.
		return ctrl.Result{}, nil
	}
	now := r.now()
	if wait := decided.Add(r.Retention).Sub(now); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	// The submission keeps its attachments finalizer, so nothing copies the
	// files again, and deleting it later finds nothing left to delete.
	//
	// The files first, then the note that they are gone: if this stops in
	// between, the next run deletes nothing and writes the note, and the
	// status never says "deleted" about files that are still there.
	if err := r.Files.DeleteParent(ctx, attachments.Submission, sub.Name); err != nil {
		return ctrl.Result{}, err
	}
	at := metav1.NewTime(now)
	sub.Status.AttachmentsDeletedAt = &at
	if err := r.Status().Update(ctx, &sub); err != nil {
		return ctrl.Result{}, err
	}
	log.FromContext(ctx).Info("Deleted a submission's attachments after the retention period",
		"submission", sub.Name, "decided", decided, "attachments", len(sub.Spec.Attachments))
	return ctrl.Result{}, nil
}

// decidedAt is when a submission's decision was made, once it has been
// carried out. A move to the security track isn't one: it deletes the
// submission.
func decidedAt(review *v1.SubmissionReview) (time.Time, bool) {
	if !review.Status.Applied || review.Spec.Decision == "" || review.Spec.Decision == v1.ReviewDecisionMoveToSecurity {
		return time.Time{}, false
	}
	if review.Spec.ReviewedAt != nil {
		return review.Spec.ReviewedAt.Time, true
	}
	// A review decided before the webhook recorded the time: count from when
	// the decision was carried out.
	if cond := meta.FindStatusCondition(review.Status.Conditions, ConditionApplied); cond != nil && !cond.LastTransitionTime.IsZero() {
		return cond.LastTransitionTime.Time, true
	}
	return time.Time{}, false
}

// SetupWithManager registers the reconciler.
func (r *RetentionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// A review has its submission's name. Watching it is what notices a
	// decision being carried out: the submission's own status changes first,
	// before the review says so.
	sameName := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: obj.GetName()}}}
	})
	return ctrl.NewControllerManagedBy(mgr).Named("submission-retention").
		For(&v1.Submission{}).
		Watches(&v1.SubmissionReview{}, sameName).
		Complete(r)
}
