package controller

import (
	"bytes"
	"context"
	"errors"
	htmltemplate "html/template"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

var reportedAt = time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)

const secret = "SECRET"

func step(p v1.SecurityReportPhase, after time.Duration, note string) v1.SecurityTimelineEntry {
	return v1.SecurityTimelineEntry{Phase: p, At: at(reportedAt.Add(after)), Note: note}
}

// securityReport is a report from u1 whose every private field holds secret.
func securityReport(steps ...v1.SecurityTimelineEntry) *v1.SecurityReport {
	rep := &v1.SecurityReport{
		ObjectMeta: metav1.ObjectMeta{Name: "sec-1", UID: "uid-1"},
		Spec: v1.SecurityReportSpec{
			UserRef: &v1.UserReference{Name: "u1"}, Title: secret, Description: secret, Affected: secret,
			StepsToReproduce: secret, Impact: secret, Attachments: []v1.AttachmentReference{{Name: secret}},
		},
		Status: v1.SecurityReportStatus{Timeline: steps, Reason: secret},
	}
	if len(steps) > 0 {
		rep.Status.Phase = steps[len(steps)-1].Phase
	}
	return rep
}

func securityEmails(t *testing.T, now time.Time, cfg SecurityEmail, rep *v1.SecurityReport) map[string]*unstructured.Unstructured {
	t.Helper()
	r := newSecurityEmailer(t, now, cfg, rep, interceptor.Funcs{})
	// Twice: a second run must find what the first sent.
	for range 2 {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: rep.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
	}
	return sentSecurityEmails(t, r)
}

func newSecurityEmailer(t *testing.T, now time.Time, cfg SecurityEmail, rep *v1.SecurityReport, funcs interceptor.Funcs) *SecurityEmailReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(emailGVK, meta.RESTScopeNamespace)
	mapper.Add(v1.SchemeGroupVersion.WithKind("SecurityReport"), meta.RESTScopeRoot)
	c := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(rep).WithInterceptorFuncs(funcs).Build()
	return &SecurityEmailReconciler{Client: c, Options: Options{Now: func() time.Time { return now }}, Email: cfg}
}

// sentSecurityEmails is every Email r created, by what its name adds to the
// report's.
func sentSecurityEmails(t *testing.T, r *SecurityEmailReconciler) map[string]*unstructured.Unstructured {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(emailGVK)
	if err := r.List(context.Background(), list, client.InNamespace("milo-system")); err != nil {
		t.Fatal(err)
	}
	out := map[string]*unstructured.Unstructured{}
	for i := range list.Items {
		out[strings.TrimPrefix(list.Items[i].GetName(), "feedback-security-uid-1-")] = &list.Items[i]
	}
	return out
}

var securityOn = SecurityEmail{
	TeamAddress: "security@example.com", StaffPortalURL: "https://staff.example.com/",
	PortalURL: "https://cloud.example.com/", Namespace: "milo-system",
}

func wantEmails(t *testing.T, got map[string]*unstructured.Unstructured, want ...string) {
	t.Helper()
	if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, slices.Sorted(slices.Values(want))) {
		t.Fatalf("emails = %v, want %v", names, want)
	}
}

func recipient(e *unstructured.Unstructured) string {
	if addr, _, _ := unstructured.NestedString(e.Object, "spec", "recipient", "emailAddress"); addr != "" {
		return addr
	}
	user, _, _ := unstructured.NestedString(e.Object, "spec", "recipient", "userRef", "name")
	return "user:" + user
}

func TestSecurityEmailNewReport(t *testing.T) {
	got := securityEmails(t, reportedAt, securityOn, securityReport(step(v1.SecurityReportPhaseReceived, 0, secret)))
	wantEmails(t, got, "team", "0-received")
	if to := recipient(got["team"]); to != "security@example.com" {
		t.Errorf("team email goes to %q", to)
	}
	if vars := emailVars(t, got["team"]); len(vars) != 1 || vars["ReportURL"] != "https://staff.example.com/customers/feedback/security/sec-1" {
		t.Errorf("team email variables = %v, want only the link", vars)
	}
	if to := recipient(got["0-received"]); to != "user:u1" {
		t.Errorf("receipt goes to %q", to)
	}
	if vars := emailVars(t, got["0-received"]); len(vars) != 1 || vars["ReportsURL"] != "https://cloud.example.com/feedback/security" {
		t.Errorf("receipt variables = %v, want only the link", vars)
	}
}

// Nothing the reporter or the Security Team wrote may be in an email to
// someone with an account, or to the team.
func TestSecurityEmailKeepsReportPrivate(t *testing.T) {
	got := securityEmails(t, reportedAt.Add(2*time.Hour), securityOn, securityReport(
		step(v1.SecurityReportPhaseReceived, 0, secret), step(v1.SecurityReportPhaseTriaged, time.Hour, secret),
		step(v1.SecurityReportPhaseDuplicate, 2*time.Hour, secret)))
	wantEmails(t, got, "0-received", "1-triaged", "2-duplicate")
	for name, e := range got {
		raw, err := e.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("email %s has text from the report: %s", name, raw)
		}
	}
}

func TestSecurityEmailPhases(t *testing.T) {
	rep := securityReport(
		step(v1.SecurityReportPhaseReceived, 0, ""), step(v1.SecurityReportPhaseTriaged, time.Hour, ""),
		// A note without a phase change isn't a phase change.
		step(v1.SecurityReportPhaseTriaged, 2*time.Hour, "more"),
		step(v1.SecurityReportPhaseFixing, 3*time.Hour, ""),
		// Going back to a phase is told again.
		step(v1.SecurityReportPhaseTriaged, 4*time.Hour, ""))
	got := securityEmails(t, reportedAt.Add(5*time.Hour), securityOn, rep)
	wantEmails(t, got, "0-received", "1-triaged", "3-fixing", "4-triaged")
	if got := emailVars(t, got["3-fixing"])["Update"]; got != "We're working on a fix." {
		t.Errorf("Update = %q", got)
	}

	// A week later only the last two are recent enough.
	got = securityEmails(t, reportedAt.Add(SecurityEmailWindow+150*time.Minute), securityOn, rep)
	wantEmails(t, got, "3-fixing", "4-triaged")
}

// Turning the emails on tells the team about a report nobody picked up,
// however old, but doesn't send its reporter a late receipt.
func TestSecurityEmailOldUnreadReport(t *testing.T) {
	got := securityEmails(t, reportedAt.AddDate(0, 1, 0), securityOn, securityReport(step(v1.SecurityReportPhaseReceived, 0, "")))
	wantEmails(t, got, "team")
}

// A team email Milo refuses doesn't hold back the reporter's, and is retried.
func TestSecurityEmailTeamAddressFails(t *testing.T) {
	refuse := true
	rep := securityReport(step(v1.SecurityReportPhaseReceived, 0, ""))
	r := newSecurityEmailer(t, reportedAt, securityOn, rep, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if refuse && strings.HasSuffix(obj.GetName(), "-team") {
				return errors.New("invalid email address")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: rep.Name}}
	if _, err := r.Reconcile(context.Background(), req); err == nil {
		t.Fatal("Reconcile succeeded, want the error so it is retried")
	}
	wantEmails(t, sentSecurityEmails(t, r), "0-received")
	refuse = false
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	wantEmails(t, sentSecurityEmails(t, r), "team", "0-received")
}

func TestSecurityEmailExternalReporter(t *testing.T) {
	rep := securityReport(step(v1.SecurityReportPhaseReceived, 0, ""), step(v1.SecurityReportPhaseTriaged, time.Hour, "looking"),
		step(v1.SecurityReportPhaseNotApplicable, 2*time.Hour, "thanks"))
	rep.Spec.UserRef, rep.Spec.Reporter = nil, &v1.ExternalReporter{Email: "ext@example.com"}
	rep.Status.Reason = "out of scope"
	got := securityEmails(t, reportedAt.Add(2*time.Hour), securityOn, rep)
	wantEmails(t, got, "0-received", "1-triaged", "2-notapplicable")
	if to := recipient(got["1-triaged"]); to != "ext@example.com" {
		t.Errorf("update goes to %q", to)
	}
	if vars := emailVars(t, got["1-triaged"]); vars["Note"] != "looking" || vars["Reason"] != "" || vars["ReportsURL"] != "" || vars["Command"] != "" {
		t.Errorf("triaged variables = %v, want the note only", vars)
	}
	if vars := emailVars(t, got["2-notapplicable"]); vars["Note"] != "thanks" || vars["Reason"] != "out of scope" {
		t.Errorf("closing variables = %v, want the note and the reason", vars)
	}

	rep = securityReport(step(v1.SecurityReportPhaseReceived, 0, ""))
	rep.Spec.UserRef, rep.Spec.Reporter = nil, &v1.ExternalReporter{GitHubLogin: "ext"}
	wantEmails(t, securityEmails(t, reportedAt, securityOn, rep), "team")
}

func TestSecurityEmailWithoutPortal(t *testing.T) {
	cfg := securityOn
	cfg.PortalURL = ""
	got := securityEmails(t, reportedAt, cfg, securityReport(step(v1.SecurityReportPhaseReceived, 0, "")))
	if vars := emailVars(t, got["0-received"]); len(vars) != 1 || vars["Command"] != "datumctl feedback security show sec-1" {
		t.Errorf("receipt variables = %v, want only the command", vars)
	}
}

func TestSecurityEmailMovedReport(t *testing.T) {
	rep := securityReport(step(v1.SecurityReportPhaseReceived, 0, ""))
	rep.Annotations = map[string]string{v1.MovedFromSubmissionAnnotation: "sub-1"}
	got := securityEmails(t, reportedAt, securityOn, rep)
	if vars := emailVars(t, got["0-received"]); vars["Moved"] != "true" {
		t.Errorf("receipt variables = %v, want Moved", vars)
	}
	// While the move still holds the report, nobody is told.
	rep.ResourceVersion, rep.Finalizers = "", []string{MoveFinalizer}
	wantEmails(t, securityEmails(t, reportedAt, securityOn, rep))
}

func TestSecurityEmailNotSent(t *testing.T) {
	wantEmails(t, securityEmails(t, reportedAt, SecurityEmail{PortalURL: "https://cloud.example.com", Namespace: "milo-system"},
		securityReport(step(v1.SecurityReportPhaseReceived, 0, ""))))
	wantEmails(t, securityEmails(t, reportedAt, securityOn, securityReport()))
}

// The templates declare and render every variable the operator sends, and
// Milo refuses an Email with one that isn't declared.
func TestSecurityEmailTemplates(t *testing.T) {
	raw, err := os.ReadFile("../../config/milo/notification/feedback-security-reports.yaml")
	if err != nil {
		t.Fatal(err)
	}
	type emailTemplate struct {
		Metadata struct{ Name string }
		Spec     struct {
			HTMLBody, TextBody string
			Variables          []struct {
				Name     string
				Required bool
			}
		}
	}
	templates := map[string]emailTemplate{}
	for doc := range strings.SplitSeq(string(raw), "\n---\n") {
		var et emailTemplate
		if err := yaml.Unmarshal([]byte(doc), &et); err != nil {
			t.Fatal(err)
		}
		templates[et.Metadata.Name] = et
	}

	external := securityReport(step(v1.SecurityReportPhaseReceived, 0, "received note"), step(v1.SecurityReportPhaseDuplicate, time.Hour, "dup note"))
	external.Spec.UserRef, external.Spec.Reporter = nil, &v1.ExternalReporter{Email: "ext@example.com"}
	moved := securityReport(step(v1.SecurityReportPhaseReceived, 0, ""))
	moved.Annotations = map[string]string{v1.MovedFromSubmissionAnnotation: "sub-1"}
	noPortal := securityOn
	noPortal.PortalURL = ""
	both := []v1.SecurityTimelineEntry{step(v1.SecurityReportPhaseReceived, 0, ""), step(v1.SecurityReportPhaseFixed, time.Hour, "")}
	var emails []*unstructured.Unstructured
	for _, m := range []map[string]*unstructured.Unstructured{
		securityEmails(t, reportedAt, securityOn, external), securityEmails(t, reportedAt, securityOn, moved),
		securityEmails(t, reportedAt, securityOn, securityReport(both...)), securityEmails(t, reportedAt, noPortal, securityReport(both...)),
	} {
		emails = slices.AppendSeq(emails, maps.Values(m))
	}
	used := map[string]bool{}
	for _, e := range emails {
		name, _, _ := unstructured.NestedString(e.Object, "spec", "templateRef", "name")
		et, ok := templates[name]
		if !ok {
			t.Fatalf("no template %q", name)
		}
		used[name] = true
		vars := emailVars(t, e)
		declared := map[string]bool{}
		for _, v := range et.Spec.Variables {
			declared[v.Name] = true
			if v.Required && vars[v.Name] == "" {
				t.Errorf("%s needs %s, got %v", name, v.Name, vars)
			}
		}
		var text, html bytes.Buffer
		if err := template.Must(template.New("text").Parse(et.Spec.TextBody)).Execute(&text, vars); err != nil {
			t.Fatal(err)
		}
		if err := htmltemplate.Must(htmltemplate.New("html").Parse(et.Spec.HTMLBody)).Execute(&html, vars); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text.String()+html.String(), "no value") {
			t.Errorf("%s renders a missing variable:\n%s", name, text.String())
		}
		for k, v := range vars {
			if !declared[k] {
				t.Errorf("%s doesn't declare %s", name, k)
			}
			if k == "Moved" {
				continue
			}
			if !strings.Contains(text.String(), v) || !strings.Contains(html.String(), htmltemplate.HTMLEscapeString(v)) {
				t.Errorf("%s doesn't show %s", name, k)
			}
		}
		t.Logf("%s\n%s", name, text.String())
	}
	if len(used) != len(templates) {
		t.Errorf("used %v of %d templates", used, len(templates))
	}
}

// Filing a report, then moving it on, sends each email through the watches
// and the phase SecurityReportReconciler sets.
func TestSecurityEmailAgainstAPIServer(t *testing.T) {
	now := &clock{now: time.Now().UTC()}
	c := startWith(t, now, func(o *Options) { o.Security = securityOn })
	ctx := context.Background()
	ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "milo-system"}}}
	if err := c.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	rep := &v1.SecurityReport{ObjectMeta: metav1.ObjectMeta{Name: "sec-1"}, Spec: v1.SecurityReportSpec{
		UserRef: &v1.UserReference{Name: "u1"}, Title: "t", Description: "d"}}
	if err := c.Create(ctx, rep); err != nil {
		t.Fatal(err)
	}
	sent := func(suffix string) {
		t.Helper()
		eventually(t, suffix+" sent", func() error {
			e := &unstructured.Unstructured{}
			e.SetGroupVersionKind(emailGVK)
			return c.Get(ctx, client.ObjectKey{Namespace: "milo-system", Name: "feedback-security-" + string(rep.UID) + "-" + suffix}, e)
		})
	}
	sent("team")
	sent("0-received")
	if err := c.Get(ctx, client.ObjectKeyFromObject(rep), rep); err != nil {
		t.Fatal(err)
	}
	rep.Status.Phase = v1.SecurityReportPhaseTriaged
	rep.Status.Timeline = append(rep.Status.Timeline, v1.SecurityTimelineEntry{Phase: v1.SecurityReportPhaseTriaged, At: at(now.Now())})
	if err := c.Status().Update(ctx, rep); err != nil {
		t.Fatal(err)
	}
	sent("1-triaged")
}
