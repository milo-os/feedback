// Package controller holds the operator's reconcilers. Each one makes
// something that follows from a request true shortly after it: a follow for
// a new vote, a post's vote totals and delivery stage, votes moved off a
// merged post.
//
// Every step is idempotent and keyed on deterministic names, so a crash or a
// retry never duplicates a vote or a follow.
package controller

import (
	"context"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"

	"go.miloapis.com/feedback/internal/attachments"
	"go.miloapis.com/feedback/internal/milo"
)

// FieldManager is the operator's server-side apply field manager.
const FieldManager = "feedback-operator"

// Options configures the reconcilers.
type Options struct {
	// Users looks up voters' organizations and GitHub usernames. Nil skips
	// the lookups.
	Users milo.Users
	// Now returns the current time; tests replace it.
	Now func() time.Time
	// Files is the attachments bucket. Nil leaves attachments alone.
	Files *attachments.Store
	// Retention is how long a decided submission keeps its attachments.
	// Zero keeps them until the submission is deleted.
	Retention time.Duration
	// Digest configures the daily digest email. A zero value doesn't send.
	Digest DigestEmail
	// Security configures the emails about security reports. A zero value
	// doesn't send.
	Security SecurityEmail
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// Setup adds every reconciler to mgr. The indexes in package index must be
// added first.
func Setup(ctx context.Context, mgr ctrl.Manager, o Options) error {
	c := mgr.GetClient()
	for _, r := range []interface{ SetupWithManager(ctrl.Manager) error }{
		&PostVotesReconciler{Client: c, Options: o},
		&DeliveryReconciler{Client: c, Options: o},
		&VoteReconciler{Client: c, Options: o},
		&MergeReconciler{Client: c},
		&SubmissionReconciler{Client: c, Files: o.Files},
		&RetentionReconciler{Client: c, Options: o},
		&ReviewReconciler{Client: c},
		&SecurityReportReconciler{Client: c, Options: o},
		&MoveReconciler{Client: c, Options: o},
		&DigestSendReconciler{Client: c, Options: o, Email: o.Digest},
		&SecurityEmailReconciler{Client: c, Options: o, Email: o.Security},
	} {
		if err := r.SetupWithManager(mgr); err != nil {
			return err
		}
	}
	return nil
}
