package fakegithub

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Webhooks: what GitHub delivers to the app for changes in orgs it is
// installed on. Each delivery is queued and sent in order by one goroutine,
// as GitHub sends them asynchronously.

// Delivery statuses.
const (
	// DeliveryPending is queued to be sent.
	DeliveryPending = "pending"
	// DeliveryDelivered got a 2xx answer.
	DeliveryDelivered = "delivered"
	// DeliveryFailed got another answer or none.
	DeliveryFailed = "failed"
	// DeliveryDisabled wasn't sent: webhooks are off or have no URL.
	DeliveryDisabled = "disabled"
	// DeliverySkipped wasn't sent: the app isn't installed on the org.
	DeliverySkipped = "skipped"
)

// Delivery is one webhook delivery, as GET /_fake/webhooks lists them.
type Delivery struct {
	// ID is X-GitHub-Delivery, a UUID. A redelivery keeps it.
	ID     string `json:"id"`
	Seq    int    `json:"seq"`
	Event  string `json:"event"`
	Action string `json:"action,omitempty"`
	// InstallationID is the payload's installation.id.
	InstallationID int64           `json:"installationID"`
	Org            string          `json:"org,omitempty"`
	Repo           string          `json:"repo,omitempty"`
	Number         int32           `json:"number,omitempty"`
	Payload        json.RawMessage `json:"payload"`
	Status         string          `json:"status"`
	StatusCode     int             `json:"statusCode,omitempty"`
	// Response is the start of the receiver's answer.
	Response    string     `json:"response,omitempty"`
	Error       string     `json:"error,omitempty"`
	Attempts    int        `json:"attempts"`
	CreatedAt   time.Time  `json:"createdAt"`
	DeliveredAt *time.Time `json:"deliveredAt,omitempty"`
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// Sign returns the X-Hub-Signature-256 of body.
func Sign(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// emit records a delivery of event about o's installation, queueing it to
// be sent. fields go into the payload beside action, installation,
// organization, repository (when r is set) and sender.
func (s *Server) emit(event, action string, o *org, r *repo, number int32, fields map[string]any) *Delivery {
	if s.quiet {
		return nil
	}
	p := map[string]any{}
	if action != "" {
		p["action"] = action
	}
	maps.Copy(p, fields)
	p["organization"] = s.orgPayload(o)
	p["sender"] = map[string]any{"login": "octocat", "id": 1, "type": "User"}
	if r != nil {
		p["repository"] = s.repoPayload(r)
	}
	if o.installationID != 0 {
		p["installation"] = map[string]any{"id": o.installationID, "node_id": fmt.Sprintf("MDIzOkludGVncmF0aW9uSW5zdGFsbGF0aW9u%d", o.installationID)}
	}
	body, _ := json.Marshal(p)
	d := &Delivery{
		ID: newUUID(), Event: event, Action: action, InstallationID: o.installationID, Org: o.login, Number: number,
		Payload: body, CreatedAt: s.now(),
	}
	if r != nil {
		d.Repo = r.name
	}
	s.record(d)
	return d
}

// record logs a delivery and queues it, if it can be sent.
func (s *Server) record(d *Delivery) {
	s.lastSeq++
	d.Seq = s.lastSeq
	s.deliveries = appendCapped(s.deliveries, d, 5000)
	switch {
	case d.InstallationID == 0:
		d.Status = DeliverySkipped
	case !s.webhooksEnabled || s.webhookURL == "":
		d.Status = DeliveryDisabled
	default:
		d.Status = DeliveryPending
		s.queue = append(s.queue, d)
		s.cond.Broadcast()
	}
}

// redeliver queues a delivery again with its ID, as GitHub's redeliver
// does, whether or not webhooks are enabled.
func (s *Server) redeliver(d *Delivery) error {
	if s.webhookURL == "" {
		return fmt.Errorf("no webhook URL is set")
	}
	d.Status = DeliveryPending
	s.queue = append(s.queue, d)
	s.cond.Broadcast()
	return nil
}

// sendWebhooks sends queued deliveries in order until Close.
func (s *Server) sendWebhooks() {
	defer close(s.done)
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && !s.closed {
			s.cond.Wait()
		}
		if s.closed {
			s.mu.Unlock()
			return
		}
		d := s.queue[0]
		s.queue = s.queue[1:]
		s.inflight++
		url, secret := s.webhookURL, s.webhookSecret
		payload := d.Payload
		event, id := d.Event, d.ID
		s.mu.Unlock()

		code, resp, err := s.post(url, secret, event, id, payload)

		s.mu.Lock()
		d.Attempts++
		d.StatusCode, d.Response = code, resp
		now := s.now()
		d.DeliveredAt = &now
		switch {
		case err != nil:
			d.Status, d.Error = DeliveryFailed, err.Error()
		case code/100 != 2:
			d.Status, d.Error = DeliveryFailed, ""
		default:
			d.Status, d.Error = DeliveryDelivered, ""
		}
		s.inflight--
		s.cond.Broadcast()
		s.mu.Unlock()
		s.opts.Logger.Info("Sent a webhook", "event", event, "delivery", id, "status", code, "error", err)
	}
}

func (s *Server) post(url, secret, event, id string, payload []byte) (int, string, error) {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "GitHub-Hookshot/fake")
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", id)
	req.Header.Set("X-GitHub-Hook-ID", "1")
	req.Header.Set("X-GitHub-Hook-Installation-Target-Type", "integration")
	req.Header.Set("X-GitHub-Hook-Installation-Target-ID", strconv.FormatInt(s.opts.AppID, 10))
	req.Header.Set("X-Hub-Signature-256", Sign([]byte(secret), payload))
	resp, err := s.opts.HTTPClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return resp.StatusCode, strings.TrimSpace(string(raw)), nil
}

// --- payloads, in the REST API's shapes ---

func (s *Server) orgPayload(o *org) map[string]any {
	return map[string]any{
		"login": o.login, "id": o.databaseID, "node_id": o.id,
		"url": "https://api.github.com/orgs/" + o.login,
	}
}

func (s *Server) repoPayload(r *repo) map[string]any {
	return map[string]any{
		"id": r.databaseID, "node_id": r.id, "name": r.name, "full_name": r.fullName(),
		"private": !r.public(), "visibility": strings.ToLower(r.visibility), "archived": r.archived,
		"html_url": s.opts.HTMLBaseURL + "/" + r.fullName(),
		"owner":    map[string]any{"login": r.org.login, "id": r.org.databaseID, "node_id": r.org.id, "type": "Organization"},
	}
}

func (s *Server) userPayload(login string, bot bool) map[string]any {
	if login == "" {
		login = ghost
	}
	typ := "User"
	if bot {
		typ = "Bot"
	}
	return map[string]any{"login": login, "type": typ}
}

func (s *Server) labelPayload(r *repo, name string) map[string]any {
	l := r.label(name)
	if l == nil {
		l = &label{name: name}
	}
	return map[string]any{"id": 0, "node_id": l.id, "name": l.name, "color": l.color, "description": nilIfEmpty(l.description)}
}

func (s *Server) milestonePayload(m *milestone) map[string]any {
	if m == nil {
		return nil
	}
	p := map[string]any{
		"node_id": m.id, "number": m.number, "title": m.title, "description": nilIfEmpty(m.description),
		"state": strings.ToLower(m.state), "created_at": m.createdAt, "updated_at": m.updatedAt,
		"html_url": fmt.Sprintf("%s/%s/milestone/%d", s.opts.HTMLBaseURL, m.repo.fullName(), m.number),
	}
	p["due_on"] = m.dueOn
	p["closed_at"] = m.closedAt
	return p
}

func (s *Server) issuePayload(is *issue) map[string]any {
	labels := make([]any, 0, len(is.labels))
	for _, l := range is.labels {
		labels = append(labels, s.labelPayload(is.repo, l))
	}
	p := map[string]any{
		"id": is.databaseID, "node_id": is.id, "number": is.number, "title": is.title, "body": nilIfEmpty(is.body),
		"state": strings.ToLower(is.state), "state_reason": nilIfEmpty(strings.ToLower(is.stateReason)),
		"html_url": is.url(s.opts.HTMLBaseURL), "labels": labels, "user": s.userPayload(is.author, is.authorBot),
		"created_at": is.createdAt, "updated_at": is.updatedAt, "closed_at": is.closedAt,
		"milestone": s.milestonePayload(is.milestone), "comments": is.comments,
	}
	if is.typ != nil {
		p["type"] = map[string]any{"node_id": is.typ.id, "name": is.typ.name}
	} else {
		p["type"] = nil
	}
	return p
}

func (s *Server) discussionPayload(d *discussion) map[string]any {
	labels := make([]any, 0, len(d.labels))
	for _, l := range d.labels {
		labels = append(labels, s.labelPayload(d.repo, l))
	}
	p := map[string]any{
		"node_id": d.id, "number": d.number, "title": d.title, "body": d.body, "labels": labels,
		"html_url": fmt.Sprintf("%s/%s/discussions/%d", s.opts.HTMLBaseURL, d.repo.fullName(), d.number),
		"user":     s.userPayload(d.author, false), "created_at": d.createdAt, "updated_at": d.updatedAt,
	}
	if d.category != nil {
		p["category"] = map[string]any{"node_id": d.category.id, "name": d.category.name, "slug": d.category.slug}
	}
	return p
}

// --- events ---

func (s *Server) emitIssue(action string, is *issue, extra map[string]any) {
	fields := map[string]any{"issue": s.issuePayload(is)}
	maps.Copy(fields, extra)
	s.emit("issues", action, is.repo.org, is.repo, is.number, fields)
}

func (s *Server) emitIssueComment(is *issue, author, body string) {
	s.emit("issue_comment", "created", is.repo.org, is.repo, is.number, map[string]any{
		"issue":   s.issuePayload(is),
		"comment": map[string]any{"body": body, "user": s.userPayload(author, false), "created_at": s.now()},
	})
}

// emitSubIssue sends what GitHub sends when a sub-issue is added or
// removed: sub_issue_added/removed to the parent's org and
// parent_issue_added/removed to the child's.
func (s *Server) emitSubIssue(added bool, parent, child *issue) {
	verb := "removed"
	if added {
		verb = "added"
	}
	fields := map[string]any{
		"parent_issue_id": parent.databaseID, "parent_issue": s.issuePayload(parent), "parent_issue_repo": s.repoPayload(parent.repo),
		"sub_issue_id": child.databaseID, "sub_issue": s.issuePayload(child), "sub_issue_repo": s.repoPayload(child.repo),
	}
	s.emit("sub_issues", "sub_issue_"+verb, parent.repo.org, parent.repo, parent.number, fields)
	s.emit("sub_issues", "parent_issue_"+verb, child.repo.org, child.repo, child.number, fields)
}

func (s *Server) emitLabel(action string, r *repo, l *label, changes map[string]any) {
	fields := map[string]any{"label": map[string]any{"node_id": l.id, "name": l.name, "color": l.color, "description": nilIfEmpty(l.description)}}
	if changes != nil {
		fields["changes"] = changes
	}
	s.emit("label", action, r.org, r, 0, fields)
}

func (s *Server) emitMilestone(action string, m *milestone, changes map[string]any) {
	fields := map[string]any{"milestone": s.milestonePayload(m)}
	if changes != nil {
		fields["changes"] = changes
	}
	s.emit("milestone", action, m.repo.org, m.repo, m.number, fields)
}

func (s *Server) emitDiscussion(action string, d *discussion, extra map[string]any) {
	fields := map[string]any{"discussion": s.discussionPayload(d)}
	maps.Copy(fields, extra)
	s.emit("discussion", action, d.repo.org, d.repo, d.number, fields)
}

func (s *Server) emitRepository(action string, r *repo, changes map[string]any) {
	var fields map[string]any
	if changes != nil {
		fields = map[string]any{"changes": changes}
	}
	s.emit("repository", action, r.org, r, 0, fields)
}

// emitProjectItem sends projects_v2_item to the project owner's
// installation. changes is the "changes" object of an edit.
func (s *Server) emitProjectItem(action string, it *projectItem, changes map[string]any) {
	fields := map[string]any{"projects_v2_item": map[string]any{
		"id": 0, "node_id": it.id, "project_node_id": it.project.id, "content_node_id": it.content.id,
		"content_type": "Issue", "creator": s.userPayload("octocat", false), "created_at": it.createdAt, "updated_at": it.updatedAt,
		"archived_at": nil,
	}}
	if changes != nil {
		fields["changes"] = changes
	}
	s.emit("projects_v2_item", action, it.project.owner, nil, 0, fields)
}

// fieldChange is the "changes" of a projects_v2_item edited event.
func fieldChange(f *projectField) map[string]any {
	return map[string]any{"field_value": map[string]any{"field_node_id": f.id, "field_type": strings.ToLower(f.dataType)}}
}
