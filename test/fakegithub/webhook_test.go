package fakegithub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.miloapis.com/feedback/internal/ghwebhook"
	"go.miloapis.com/feedback/test/fakegithub"
)

const secret = "It's a Secret to Everybody"

type installations map[int64]bool

func (i installations) Known(_ context.Context, id int64) (bool, error) { return i[id], nil }

// publisher keeps what feedback-webhook queues.
type publisher struct {
	mu     sync.Mutex
	events []ghwebhook.Event
}

func (p *publisher) Publish(_ context.Context, subject, _ string, data []byte) (bool, error) {
	var ev ghwebhook.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		return false, err
	}
	if ev.Subject(ghwebhook.DefaultSubjectPrefix) != subject {
		return false, fmt.Errorf("subject %s doesn't match the event", subject)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, ev)
	return false, nil
}

func (p *publisher) take() []ghwebhook.Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.events
	p.events = nil
	return out
}

// webhookEnv is the fake sending webhooks to feedback-webhook's handler,
// which knows datum-cloud's installation.
func webhookEnv(t *testing.T) (*env, *publisher) {
	t.Helper()
	pub := &publisher{}
	recv := &ghwebhook.Server{Secret: []byte(secret), Installations: installations{7: true}, Publisher: pub}
	hs := httptest.NewServer(recv.Handler())
	t.Cleanup(hs.Close)
	return newEnv(t, fakegithub.Options{WebhookURL: hs.URL + "/webhook", WebhookSecret: secret}), pub
}

func (e *env) flush(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.fake.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

func describe(evs []ghwebhook.Event) []string {
	var out []string
	for _, ev := range evs {
		out = append(out, fmt.Sprintf("%s.%s %s", ev.Name, ev.Action, ev.Subject("gh")))
	}
	return out
}

// TestWebhooksAreAccepted: what the fake sends passes feedback-webhook's
// checks and is queued as the event about the right item.
func TestWebhooksAreAccepted(t *testing.T) {
	e, pub := webhookEnv(t)
	ctx := context.Background()

	// A write-back through GraphQL sends issues.opened and the project item
	// events.
	target, err := e.dc.IssueTarget(ctx, "datum-cloud", "enhancements", "Feature")
	if err != nil {
		t.Fatal(err)
	}
	is, err := e.dc.CreateIssue(ctx, target, "From feedback", "Body")
	if err != nil {
		t.Fatal(err)
	}
	p, _ := e.dc.Project(ctx, "datum-cloud", 22, "Votes")
	item, _ := e.dc.AddToProject(ctx, p.ID, is.ID)
	if err := e.dc.SetVotes(ctx, p.ID, item, p.VotesFieldID, 5); err != nil {
		t.Fatal(err)
	}
	e.flush(t)
	want := []string{
		"issues.opened gh.issue.datum-cloud.enhancements.4",
		"issues.typed gh.issue.datum-cloud.enhancements.4",
		"projects_v2_item.created gh.project-item.datum-cloud." + is.ID,
		"projects_v2_item.edited gh.project-item.datum-cloud." + is.ID,
	}
	if got := describe(pub.take()); !slices.Equal(got, want) {
		t.Errorf("events =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Changes through the control API.
	for _, c := range [][3]string{
		{"PATCH", "/_fake/repos/datum-cloud/enhancements/issues/1", `{"title": "Faster", "removeLabels": ["Build"], "milestone": 0, "state": "CLOSED"}`},
		{"POST", "/_fake/repos/datum-cloud/enhancements/issues/1/comments", `{"body": "hi"}`},
		{"POST", "/_fake/repos/datum-cloud/enhancements/issues/3/sub-issues", `{"repo": "compute", "number": 1}`},
		{"PUT", "/_fake/repos/datum-cloud/enhancements/labels/Build", `{"newName": "Builds"}`},
		{"PUT", "/_fake/repos/datum-cloud/enhancements/milestones/1", `{"title": "v1"}`},
		{"PUT", "/_fake/repos/datum-cloud/changelog/discussions/10", `{"body": "Shipped!"}`},
		{"PUT", "/_fake/repos/datum-cloud/compute", `{"visibility": "PRIVATE"}`},
		{"POST", "/_fake/repos/datum-cloud/enhancements/issues/2/transfer", `{"repo": "changelog"}`},
		{"DELETE", "/_fake/repos/datum-cloud/enhancements/issues/3", ``},
	} {
		call(t, e, c[0], c[1], c[2], nil)
	}
	e.flush(t)
	want = []string{
		"issues.edited gh.issue.datum-cloud.enhancements.1",
		"issues.unlabeled gh.issue.datum-cloud.enhancements.1",
		"issues.demilestoned gh.issue.datum-cloud.enhancements.1",
		"issues.closed gh.issue.datum-cloud.enhancements.1",
		"issue_comment.created gh.issue.datum-cloud.enhancements.1",
		// sub_issue_added names the parent; parent_issue_added goes to the
		// child's repository but names the parent too.
		"sub_issues.sub_issue_removed gh.issue.datum-cloud.enhancements.1",
		"sub_issues.parent_issue_removed gh.issue.datum-cloud.enhancements.1",
		"sub_issues.sub_issue_added gh.issue.datum-cloud.enhancements.3",
		"sub_issues.parent_issue_added gh.issue.datum-cloud.enhancements.3",
		"label.edited gh.repository.datum-cloud.enhancements",
		"milestone.edited gh.milestone.datum-cloud.enhancements.1",
		"discussion.edited gh.discussion.datum-cloud.changelog.10",
		"repository.privatized gh.repository.datum-cloud.compute",
		"issues.transferred gh.issue.datum-cloud.enhancements.2",
		"issues.opened gh.issue.datum-cloud.changelog.12",
		"issues.deleted gh.issue.datum-cloud.enhancements.3",
	}
	if got := describe(pub.take()); !slices.Equal(got, want) {
		t.Errorf("events =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The issue was milestoned, so its event names the milestone.
	var hooks []fakegithub.Delivery
	call(t, e, "GET", "/_fake/webhooks?action=demilestoned", "", &hooks)
	if len(hooks) != 1 || hooks[0].Status != fakegithub.DeliveryDelivered || hooks[0].StatusCode != 202 {
		t.Errorf("demilestoned delivery = %+v", hooks)
	}

	// Events in a private repository are delivered and dropped by
	// feedback-webhook; milo-os's installation isn't one it knows.
	call(t, e, "PATCH", "/_fake/repos/datum-cloud/secret/issues/1", `{"title": "Still private"}`, nil)
	call(t, e, "PATCH", "/_fake/repos/milo-os/milo/issues/1", `{"title": "Elsewhere"}`, nil)
	e.flush(t)
	if got := pub.take(); len(got) != 0 {
		t.Errorf("queued %v", describe(got))
	}
	call(t, e, "GET", "/_fake/webhooks?event=issues&action=edited&repo=secret", "", &hooks)
	if len(hooks) != 1 || !strings.Contains(hooks[0].Response, string(ghwebhook.ResultPrivate)) {
		t.Errorf("private delivery = %+v", hooks)
	}
	call(t, e, "GET", "/_fake/webhooks?event=issues&action=edited&org=milo-os", "", &hooks)
	if len(hooks) != 1 || !strings.Contains(hooks[0].Response, string(ghwebhook.ResultUnknownInstallation)) {
		t.Errorf("unknown installation delivery = %+v", hooks)
	}

	// Redelivery keeps the delivery ID; feedback-webhook's publisher would
	// drop it as a duplicate.
	call(t, e, "GET", "/_fake/webhooks?action=privatized", "", &hooks)
	var again fakegithub.Delivery
	call(t, e, "POST", "/_fake/webhooks/"+hooks[0].ID+"/redeliver", "", &again)
	e.flush(t)
	if got := pub.take(); len(got) != 1 || got[0].Delivery != hooks[0].ID {
		t.Errorf("redelivered %v", describe(got))
	}

	// Sending on demand.
	call(t, e, "POST", "/_fake/webhooks/send", `{"event": "issues", "action": "edited", "org": "datum-cloud", "repo": "enhancements", "number": 1}`, nil)
	call(t, e, "POST", "/_fake/webhooks/send", `{"event": "label", "action": "deleted", "org": "datum-cloud", "payload": {"repository": {"name": "enhancements", "owner": {"login": "datum-cloud"}}, "label": {"name": "x"}}}`, nil)
	e.flush(t)
	if got := describe(pub.take()); !slices.Equal(got, []string{"issues.edited gh.issue.datum-cloud.enhancements.1", "label.deleted gh.repository.datum-cloud.enhancements"}) {
		t.Errorf("sent %v", got)
	}

	// Turned off, webhooks are only recorded.
	call(t, e, "PUT", "/_fake/webhooks/config", `{"enabled": false}`, nil)
	call(t, e, "PATCH", "/_fake/repos/datum-cloud/enhancements/issues/1", `{"title": "Off"}`, nil)
	e.flush(t)
	if got := pub.take(); len(got) != 0 {
		t.Errorf("disabled webhooks queued %v", describe(got))
	}
}

// TestWebhookSignature: the signature is the receiver's.
func TestWebhookSignature(t *testing.T) {
	body := []byte(`{"a":1}`)
	if !ghwebhook.ValidSignature([]byte(secret), body, fakegithub.Sign([]byte(secret), body)) {
		t.Error("fakegithub.Sign doesn't match ghwebhook.ValidSignature")
	}
}
