package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// The EmailTemplates in config/milo/notification/feedback-security-reports.yaml.
const (
	securityTeamTemplate     = "feedback-security-report-new"
	securityReceivedTemplate = "feedback-security-report-received"
	securityUpdateTemplate   = "feedback-security-report-update"
)

// SecurityEmailWindow is how old a phase change can be and still be emailed
// to the reporter. It covers an operator that was down, and keeps turning
// the emails on, or an old Email being deleted, from sending old news.
const SecurityEmailWindow = 7 * 24 * time.Hour

// SecurityEmail configures the emails about security reports. A zero
// TeamAddress turns all of them off.
type SecurityEmail struct {
	// TeamAddress is told about each new report.
	TeamAddress string
	// StaffPortalURL is the staff portal's address, which the team's email
	// links into.
	StaffPortalURL string
	// PortalURL is the cloud portal's address, which reporters' emails link
	// into. Empty tells them the datumctl command instead.
	PortalURL string
	// Namespace is the Milo namespace Emails are created in.
	Namespace string
}

// SecurityEmailReconciler emails people about security reports:
//
//   - The team's address is told about each report that is waiting in
//     Received, with a link to it in the staff portal and nothing from the
//     report itself.
//   - The reporter gets a receipt, then an email for each phase change.
//
// A reporter with an account is sent to their report to read the Security
// Team's note and reason, because staff outside the team can read the emails
// Milo sent a user. Someone without an account has nowhere else to read
// them, so theirs are in the email.
//
// Each Email is named after the report's UID and the timeline entry it is
// about. Entries can't be changed or removed, so a retry or a restart finds
// the name taken and never sends one twice.
type SecurityEmailReconciler struct {
	client.Client
	Options
	Email SecurityEmail
}

// Reconcile implements reconcile.Reconciler.
func (r *SecurityEmailReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.Email.TeamAddress == "" {
		return ctrl.Result{}, nil
	}
	var rep v1.SecurityReport
	if err := r.Get(ctx, req.NamespacedName, &rep); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// SecurityReportReconciler sets the first phase. A move that still holds
	// the report may yet delete it and start again under a new UID.
	if rep.DeletionTimestamp != nil || rep.Status.Phase == "" || controllerutil.ContainsFinalizer(&rep, MoveFinalizer) {
		return ctrl.Result{}, nil
	}

	// However old it is, a report nobody has picked up is still news. If this
	// email fails, say because the address is mistyped, the reporter still
	// gets theirs, and the error retries this one.
	var teamErr error
	if rep.Status.Phase == v1.SecurityReportPhaseReceived {
		link := strings.TrimRight(r.Email.StaffPortalURL, "/") + "/customers/feedback/security/" + url.PathEscape(rep.Name)
		teamErr = r.send(ctx, &rep, "team", securityTeamTemplate,
			map[string]any{"emailAddress": r.Email.TeamAddress}, []any{variable("ReportURL", link)})
	}

	to, external := reporterRecipient(&rep)
	if to == nil {
		return ctrl.Result{}, teamErr
	}
	oldest := r.now().Add(-SecurityEmailWindow)
	for i, e := range rep.Status.Timeline {
		if e.At.Time.Before(oldest) || (i > 0 && rep.Status.Timeline[i-1].Phase == e.Phase) {
			continue
		}
		template, vars := securityUpdateTemplate, []any{}
		if i == 0 && e.Phase == v1.SecurityReportPhaseReceived {
			template = securityReceivedTemplate
			if rep.Annotations[v1.MovedFromSubmissionAnnotation] != "" {
				vars = append(vars, variable("Moved", "true"))
			}
		} else {
			vars = append(vars, variable("Update", phaseUpdate(e.Phase)))
		}
		switch {
		case external:
			vars = append(vars, externalDetails(&rep, e)...)
		case r.Email.PortalURL != "":
			vars = append(vars, variable("ReportsURL", strings.TrimRight(r.Email.PortalURL, "/")+"/feedback/security"))
		default:
			vars = append(vars, variable("Command", "datumctl feedback security show "+rep.Name))
		}
		suffix := strconv.Itoa(i) + "-" + strings.ToLower(string(e.Phase))
		if err := r.send(ctx, &rep, suffix, template, to, vars); err != nil {
			// Stop here, so the reporter's emails arrive in order.
			return ctrl.Result{}, errors.Join(teamErr, err)
		}
	}
	return ctrl.Result{}, teamErr
}

// reporterRecipient is who a report's updates go to, and whether they have
// no Datum account. It is nil when there is no way to email them: the report
// was logged with only a GitHub username.
func reporterRecipient(rep *v1.SecurityReport) (to map[string]any, external bool) {
	switch {
	case rep.Spec.UserRef != nil && rep.Spec.UserRef.Name != "":
		return map[string]any{"userRef": map[string]any{"name": rep.Spec.UserRef.Name}}, false
	case rep.Spec.Reporter != nil && rep.Spec.Reporter.Email != "":
		return map[string]any{"emailAddress": rep.Spec.Reporter.Email}, true
	}
	return nil, false
}

// externalDetails is what someone without an account is told in the email:
// the entry's note, and the reason when it closes the report. The reason is
// the report's current one, so it is left out of an earlier entry's email.
func externalDetails(rep *v1.SecurityReport, e v1.SecurityTimelineEntry) []any {
	var vars []any
	if note := strings.TrimSpace(e.Note); note != "" {
		vars = append(vars, variable("Note", note))
	}
	closes := e.Phase == v1.SecurityReportPhaseNotApplicable || e.Phase == v1.SecurityReportPhaseDuplicate
	if reason := strings.TrimSpace(rep.Status.Reason); closes && e.Phase == rep.Status.Phase && reason != "" {
		vars = append(vars, variable("Reason", reason))
	}
	return vars
}

// phaseUpdate is a phase as a sentence to the reporter.
func phaseUpdate(p v1.SecurityReportPhase) string {
	switch p {
	case v1.SecurityReportPhaseReceived:
		return "Your report is back in our queue."
	case v1.SecurityReportPhaseTriaged:
		return "We've reviewed your report and confirmed what it describes."
	case v1.SecurityReportPhaseFixing:
		return "We're working on a fix."
	case v1.SecurityReportPhaseFixed:
		return "The issue you reported is fixed."
	case v1.SecurityReportPhaseDisclosed:
		return "We've published an advisory about the issue you reported."
	case v1.SecurityReportPhaseNotApplicable:
		return "We've reviewed your report and closed it as not applicable."
	case v1.SecurityReportPhaseDuplicate:
		return "We've closed your report, because we already knew about this issue."
	}
	return "Your report has moved to " + string(p) + "."
}

// send creates one Email about rep, unless it already exists.
func (r *SecurityEmailReconciler) send(ctx context.Context, rep *v1.SecurityReport, suffix, template string, to map[string]any, vars []any) error {
	email := &unstructured.Unstructured{}
	email.SetGroupVersionKind(emailGVK)
	email.SetNamespace(r.Email.Namespace)
	// The UID, not the name: names can be too long to add to, and can be
	// used again once a report is deleted.
	email.SetName("feedback-security-" + string(rep.UID) + "-" + suffix)
	email.Object["spec"] = map[string]any{
		"templateRef": map[string]any{"name": template},
		"recipient":   to,
		"variables":   vars,
		"priority":    "high",
	}
	err := r.Create(ctx, email)
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("creating Email %s: %w", email.GetName(), err)
	}
	log.FromContext(ctx).Info("Sent security report email", "email", email.GetName(), "template", template)
	return nil
}

// SetupWithManager registers the reconciler.
func (r *SecurityEmailReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("security-report-email").
		For(&v1.SecurityReport{}).
		Complete(r)
}
