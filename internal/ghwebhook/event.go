// Package ghwebhook receives the GitHub App's webhook deliveries: it checks
// each one's signature and installation, and queues a small event naming the
// item it is about on JetStream for feedback-sync. It never trusts payloads
// beyond that: feedback-sync re-reads the item from GitHub.
package ghwebhook

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DefaultSubjectPrefix is the start of every subject events are published
// on. The stream captures DefaultSubjectPrefix + ".>".
const DefaultSubjectPrefix = "feedback.github"

// DefaultStream is the JetStream stream events are published to.
const DefaultStream = "FEEDBACK_GITHUB"

// Kind is what an event is about, which decides its subject.
type Kind string

const (
	// KindIssue is about one issue: Org, Repo and Number name it.
	KindIssue Kind = "issue"
	// KindDiscussion is about one discussion: Org, Repo and Number name it.
	KindDiscussion Kind = "discussion"
	// KindMilestone is about one milestone: Org, Repo and Number name it.
	KindMilestone Kind = "milestone"
	// KindRepository is about a whole repository, or something shared by
	// its issues such as a label: Org and Repo name it.
	KindRepository Kind = "repository"
	// KindProjectItem is about an issue on an org's project, which the
	// payload names only by NodeID. Org is the project owner.
	KindProjectItem Kind = "project-item"
)

// Event is what feedback-webhook queues for a delivery. It names the item a
// delivery is about and nothing else: no titles, bodies or logins.
type Event struct {
	// Delivery is X-GitHub-Delivery, the delivery's GUID. Redeliveries
	// keep it.
	Delivery string `json:"delivery"`
	// Name is X-GitHub-Event, such as "issues".
	Name string `json:"event"`
	// Action is the payload's action, such as "labeled".
	Action         string `json:"action,omitempty"`
	InstallationID int64  `json:"installationID"`
	Kind           Kind   `json:"kind"`
	Org            string `json:"org"`
	Repo           string `json:"repo,omitempty"`
	Number         int32  `json:"number,omitempty"`
	// NodeID is a project item's content: the issue's GraphQL node ID.
	NodeID string `json:"nodeID,omitempty"`
	// Milestone is the number of the milestone an issues event's issue is
	// on, or, for "milestoned" and "demilestoned", the one it was added to
	// or removed from.
	Milestone int32 `json:"milestone,omitempty"`
	// ReceivedAt is when feedback-webhook received the delivery.
	ReceivedAt time.Time `json:"receivedAt"`
}

// Subject is the subject an event is published on under prefix. Events for
// one item share a subject, so JetStream keeps them in order:
//
//	<prefix>.issue.<org>.<repo>.<number>
//	<prefix>.discussion.<org>.<repo>.<number>
//	<prefix>.milestone.<org>.<repo>.<number>
//	<prefix>.repository.<org>.<repo>
//	<prefix>.project-item.<org>.<node ID>
//
// Names are lowercased, as GitHub compares them without case, and escaped
// so a "." in a repository name doesn't split a token.
func (e *Event) Subject(prefix string) string {
	parts := []string{prefix, string(e.Kind), token(e.Org)}
	switch e.Kind {
	case KindIssue, KindDiscussion, KindMilestone:
		parts = append(parts, token(e.Repo), strconv.Itoa(int(e.Number)))
	case KindRepository:
		parts = append(parts, token(e.Repo))
	case KindProjectItem:
		// Node IDs are case-sensitive.
		parts = append(parts, escape(e.NodeID))
	}
	return strings.Join(parts, ".")
}

// token is a name as one subject token.
func token(s string) string { return escape(strings.ToLower(s)) }

// escape percent-encodes what NATS doesn't allow in a subject token.
func escape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '%' || r == '.' || r == '*' || r == '>' || r <= ' ' || r == 0x7f:
			fmt.Fprintf(&b, "%%%02X", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Drop is why a delivery isn't queued.
type Drop string

const (
	// DropUnsupported is an event feedback-sync has no use for: one it
	// isn't subscribed to, a comment on a pull request, or a project item
	// that isn't an issue.
	DropUnsupported Drop = "unsupported"
	// DropPrivate is an event in a repository that isn't public.
	DropPrivate Drop = "private_repository"
	// DropInvalid is a payload without what its event must carry.
	DropInvalid Drop = "invalid"
)

type repository struct {
	Name       string `json:"name"`
	Private    bool   `json:"private"`
	Visibility string `json:"visibility"`
	Owner      struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// public reports whether a repository is public. Internal repositories
// are private to the enterprise, so they count as private.
func (r *repository) public() bool {
	return !r.Private && (r.Visibility == "" || r.Visibility == "public")
}

type numbered struct {
	Number int32 `json:"number"`
	// PullRequest is set on the issue of a pull request comment.
	PullRequest json.RawMessage `json:"pull_request"`
	// Milestone is an issue's milestone.
	Milestone *numbered `json:"milestone"`
}

type payload struct {
	Action       string `json:"action"`
	Installation *struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	Repository   *repository `json:"repository"`
	Organization *struct {
		Login string `json:"login"`
	} `json:"organization"`
	Issue           *numbered   `json:"issue"`
	Discussion      *numbered   `json:"discussion"`
	Milestone       *numbered   `json:"milestone"`
	ParentIssue     *numbered   `json:"parent_issue"`
	ParentIssueRepo *repository `json:"parent_issue_repo"`
	ProjectsV2Item  *struct {
		ContentNodeID string `json:"content_node_id"`
		ContentType   string `json:"content_type"`
	} `json:"projects_v2_item"`
}

// Events are the events Parse queues, which the app subscribes to.
var Events = []string{"issues", "issue_comment", "label", "milestone", "sub_issues", "projects_v2_item", "discussion", "repository"}

// Parse reads the event a delivery is about. It returns a Drop, and no
// event, for a delivery that shouldn't be queued. installation is the
// payload's installation ID, 0 when it has none, so the caller can drop
// deliveries from installations it doesn't know before anything else.
func Parse(name, delivery string, body []byte) (ev *Event, installation int64, drop Drop) {
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, 0, DropInvalid
	}
	if p.Installation != nil {
		installation = p.Installation.ID
	}
	ev = &Event{Delivery: delivery, Name: name, Action: p.Action, InstallationID: installation}
	repo := p.Repository
	switch name {
	case "issues", "issue_comment":
		if p.Issue == nil {
			return nil, installation, DropInvalid
		}
		if len(p.Issue.PullRequest) > 0 && string(p.Issue.PullRequest) != "null" {
			return nil, installation, DropUnsupported
		}
		ev.Kind, ev.Number = KindIssue, p.Issue.Number
		if name == "issues" {
			// The issue may be one of its milestone's release's posts.
			switch {
			case p.Milestone != nil:
				ev.Milestone = p.Milestone.Number
			case p.Issue.Milestone != nil:
				ev.Milestone = p.Issue.Milestone.Number
			}
		}
	case "sub_issues":
		// The parent is the post; its sub-issues are its work items.
		if p.ParentIssue == nil || p.ParentIssueRepo == nil {
			return nil, installation, DropInvalid
		}
		repo = p.ParentIssueRepo
		ev.Kind, ev.Number = KindIssue, p.ParentIssue.Number
	case "discussion":
		if p.Discussion == nil {
			return nil, installation, DropInvalid
		}
		ev.Kind, ev.Number = KindDiscussion, p.Discussion.Number
	case "milestone":
		if p.Milestone == nil {
			return nil, installation, DropInvalid
		}
		ev.Kind, ev.Number = KindMilestone, p.Milestone.Number
	case "label", "repository":
		ev.Kind = KindRepository
	case "projects_v2_item":
		it := p.ProjectsV2Item
		if it == nil || p.Organization == nil || p.Organization.Login == "" {
			return nil, installation, DropInvalid
		}
		if it.ContentType != "Issue" {
			return nil, installation, DropUnsupported
		}
		if it.ContentNodeID == "" {
			return nil, installation, DropInvalid
		}
		ev.Kind, ev.Org, ev.NodeID = KindProjectItem, p.Organization.Login, it.ContentNodeID
		return ev, installation, ""
	default:
		return nil, installation, DropUnsupported
	}
	if repo == nil || repo.Name == "" || repo.Owner.Login == "" {
		return nil, installation, DropInvalid
	}
	if (ev.Kind == KindIssue || ev.Kind == KindDiscussion || ev.Kind == KindMilestone) && ev.Number <= 0 {
		return nil, installation, DropInvalid
	}
	// A repository made private is queued, so its posts are removed now
	// rather than at the next sweep. The event names only the repository.
	privatized := name == "repository" && p.Action == "privatized"
	if !repo.public() && !privatized {
		return nil, installation, DropPrivate
	}
	ev.Org, ev.Repo = repo.Owner.Login, repo.Name
	return ev, installation, ""
}
