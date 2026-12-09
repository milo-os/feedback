package ghwebhook

import (
	"strings"
	"testing"
)

const installation = `"installation": {"id": 185055315}`

func repo(owner, name string, private bool) string {
	vis := "public"
	if private {
		vis = "private"
	}
	return `{"name": "` + name + `", "private": ` + map[bool]string{true: "true", false: "false"}[private] +
		`, "visibility": "` + vis + `", "owner": {"login": "` + owner + `"}}`
}

func TestParse(t *testing.T) {
	enh := repo("datum-cloud", "enhancements", false)
	tests := []struct {
		name, event, body string
		want              *Event
		wantSubject       string
		drop              Drop
	}{
		{
			name:  "issue labeled",
			event: "issues",
			body:  `{"action": "labeled", "issue": {"number": 912}, "repository": ` + enh + `, ` + installation + `}`,
			want:  &Event{Name: "issues", Action: "labeled", Kind: KindIssue, Org: "datum-cloud", Repo: "enhancements", Number: 912},

			wantSubject: "feedback.github.issue.datum-cloud.enhancements.912",
		},
		{
			name:        "issue comment",
			event:       "issue_comment",
			body:        `{"action": "created", "issue": {"number": 7, "pull_request": null}, "repository": ` + enh + `, ` + installation + `}`,
			want:        &Event{Name: "issue_comment", Action: "created", Kind: KindIssue, Org: "datum-cloud", Repo: "enhancements", Number: 7},
			wantSubject: "feedback.github.issue.datum-cloud.enhancements.7",
		},
		{
			name:  "pull request comment",
			event: "issue_comment",
			body:  `{"action": "created", "issue": {"number": 8, "pull_request": {"url": "x"}}, "repository": ` + enh + `, ` + installation + `}`,
			drop:  DropUnsupported,
		},
		{
			name:  "sub-issue added is about the parent",
			event: "sub_issues",
			body: `{"action": "sub_issue_added", "parent_issue": {"number": 3}, "parent_issue_repo": ` + enh +
				`, "sub_issue": {"number": 40}, "sub_issue_repo": ` + repo("datum-cloud", "compute", false) + `, ` + installation + `}`,
			want:        &Event{Name: "sub_issues", Action: "sub_issue_added", Kind: KindIssue, Org: "datum-cloud", Repo: "enhancements", Number: 3},
			wantSubject: "feedback.github.issue.datum-cloud.enhancements.3",
		},
		{
			name:  "private sub-issue parent",
			event: "sub_issues",
			body:  `{"action": "sub_issue_added", "parent_issue": {"number": 3}, "parent_issue_repo": ` + repo("datum-cloud", "secret", true) + `, ` + installation + `}`,
			drop:  DropPrivate,
		},
		{
			name:        "dotted repository names are escaped",
			event:       "issues",
			body:        `{"action": "opened", "issue": {"number": 1}, "repository": ` + repo("Milo-OS", "Milo-OS.github.io", false) + `, ` + installation + `}`,
			want:        &Event{Name: "issues", Action: "opened", Kind: KindIssue, Org: "Milo-OS", Repo: "Milo-OS.github.io", Number: 1},
			wantSubject: "feedback.github.issue.milo-os.milo-os%2Egithub%2Eio.1",
		},
		{
			name:        "label",
			event:       "label",
			body:        `{"action": "edited", "label": {"name": "Build"}, "repository": ` + enh + `, ` + installation + `}`,
			want:        &Event{Name: "label", Action: "edited", Kind: KindRepository, Org: "datum-cloud", Repo: "enhancements"},
			wantSubject: "feedback.github.repository.datum-cloud.enhancements",
		},
		{
			name:        "milestone",
			event:       "milestone",
			body:        `{"action": "closed", "milestone": {"number": 2}, "repository": ` + enh + `, ` + installation + `}`,
			want:        &Event{Name: "milestone", Action: "closed", Kind: KindMilestone, Org: "datum-cloud", Repo: "enhancements", Number: 2},
			wantSubject: "feedback.github.milestone.datum-cloud.enhancements.2",
		},
		{name: "milestone without a milestone", event: "milestone", body: `{"action": "closed", "repository": ` + enh + `, ` + installation + `}`, drop: DropInvalid},
		{name: "milestone without a number", event: "milestone", body: `{"action": "closed", "milestone": {}, "repository": ` + enh + `, ` + installation + `}`, drop: DropInvalid},
		{
			name:  "private milestone",
			event: "milestone",
			body:  `{"action": "created", "milestone": {"number": 2}, "repository": ` + repo("datum-cloud", "secret", true) + `, ` + installation + `}`,
			drop:  DropPrivate,
		},
		{
			name:        "issue milestoned names the milestone",
			event:       "issues",
			body:        `{"action": "milestoned", "issue": {"number": 912, "milestone": {"number": 14}}, "milestone": {"number": 14}, "repository": ` + enh + `, ` + installation + `}`,
			want:        &Event{Name: "issues", Action: "milestoned", Kind: KindIssue, Org: "datum-cloud", Repo: "enhancements", Number: 912, Milestone: 14},
			wantSubject: "feedback.github.issue.datum-cloud.enhancements.912",
		},
		{
			name:        "issue demilestoned names the milestone it left",
			event:       "issues",
			body:        `{"action": "demilestoned", "issue": {"number": 912, "milestone": null}, "milestone": {"number": 14}, "repository": ` + enh + `, ` + installation + `}`,
			want:        &Event{Name: "issues", Action: "demilestoned", Kind: KindIssue, Org: "datum-cloud", Repo: "enhancements", Number: 912, Milestone: 14},
			wantSubject: "feedback.github.issue.datum-cloud.enhancements.912",
		},
		{
			name:        "other issue events name the issue's milestone",
			event:       "issues",
			body:        `{"action": "closed", "issue": {"number": 912, "milestone": {"number": 15}}, "repository": ` + enh + `, ` + installation + `}`,
			want:        &Event{Name: "issues", Action: "closed", Kind: KindIssue, Org: "datum-cloud", Repo: "enhancements", Number: 912, Milestone: 15},
			wantSubject: "feedback.github.issue.datum-cloud.enhancements.912",
		},
		{
			name:        "issue comments don't",
			event:       "issue_comment",
			body:        `{"action": "created", "issue": {"number": 912, "milestone": {"number": 15}}, "repository": ` + enh + `, ` + installation + `}`,
			want:        &Event{Name: "issue_comment", Action: "created", Kind: KindIssue, Org: "datum-cloud", Repo: "enhancements", Number: 912},
			wantSubject: "feedback.github.issue.datum-cloud.enhancements.912",
		},
		{
			name:        "discussion",
			event:       "discussion",
			body:        `{"action": "created", "discussion": {"number": 5}, "repository": ` + enh + `, ` + installation + `}`,
			want:        &Event{Name: "discussion", Action: "created", Kind: KindDiscussion, Org: "datum-cloud", Repo: "enhancements", Number: 5},
			wantSubject: "feedback.github.discussion.datum-cloud.enhancements.5",
		},
		{
			name:        "repository made private is still queued",
			event:       "repository",
			body:        `{"action": "privatized", "repository": ` + repo("datum-cloud", "enhancements", true) + `, ` + installation + `}`,
			want:        &Event{Name: "repository", Action: "privatized", Kind: KindRepository, Org: "datum-cloud", Repo: "enhancements"},
			wantSubject: "feedback.github.repository.datum-cloud.enhancements",
		},
		{
			name:  "other changes to a private repository",
			event: "repository",
			body:  `{"action": "edited", "repository": ` + repo("datum-cloud", "enhancements", true) + `, ` + installation + `}`,
			drop:  DropPrivate,
		},
		{
			name:  "internal repository",
			event: "issues",
			body:  `{"action": "opened", "issue": {"number": 1}, "repository": {"name": "x", "private": false, "visibility": "internal", "owner": {"login": "datum-cloud"}}, ` + installation + `}`,
			drop:  DropPrivate,
		},
		{
			name:  "project item",
			event: "projects_v2_item",
			body: `{"action": "edited", "projects_v2_item": {"content_node_id": "I_kwDOAbc-_1", "content_type": "Issue"},
				"organization": {"login": "datum-cloud"}, ` + installation + `}`,
			want:        &Event{Name: "projects_v2_item", Action: "edited", Kind: KindProjectItem, Org: "datum-cloud", NodeID: "I_kwDOAbc-_1"},
			wantSubject: "feedback.github.project-item.datum-cloud.I_kwDOAbc-_1",
		},
		{
			name:  "draft issue project item",
			event: "projects_v2_item",
			body:  `{"action": "created", "projects_v2_item": {"content_node_id": "DI_1", "content_type": "DraftIssue"}, "organization": {"login": "datum-cloud"}, ` + installation + `}`,
			drop:  DropUnsupported,
		},
		{name: "unsubscribed event", event: "push", body: `{"ref": "main", ` + installation + `}`, drop: DropUnsupported},
		{name: "not JSON", event: "issues", body: `nope`, drop: DropInvalid},
		{name: "issue without an issue", event: "issues", body: `{"action": "opened", "repository": ` + enh + `, ` + installation + `}`, drop: DropInvalid},
		{name: "issue without a repository", event: "issues", body: `{"action": "opened", "issue": {"number": 1}, ` + installation + `}`, drop: DropInvalid},
		{name: "issue without a number", event: "issues", body: `{"action": "opened", "issue": {}, "repository": ` + enh + `, ` + installation + `}`, drop: DropInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ev, inst, drop := Parse(tt.event, "d-1", []byte(tt.body))
			if drop != tt.drop {
				t.Fatalf("drop = %q, want %q", drop, tt.drop)
			}
			if tt.drop == DropInvalid && strings.HasPrefix(tt.body, "nope") {
				return
			}
			if inst != 185055315 {
				t.Errorf("installation = %d", inst)
			}
			if tt.want == nil {
				if ev != nil {
					t.Errorf("event = %+v, want none", ev)
				}
				return
			}
			tt.want.Delivery, tt.want.InstallationID = "d-1", 185055315
			if *ev != *tt.want {
				t.Errorf("event = %+v\nwant    %+v", ev, tt.want)
			}
			if got := ev.Subject(DefaultSubjectPrefix); got != tt.wantSubject {
				t.Errorf("subject = %q, want %q", got, tt.wantSubject)
			}
		})
	}
}

// TestSubjectsKeyItems checks that events for one item share a subject
// whatever the case of its names, and different items don't.
func TestSubjectsKeyItems(t *testing.T) {
	a := Event{Kind: KindIssue, Org: "Datum-Cloud", Repo: "Enhancements", Number: 912}
	b := Event{Kind: KindIssue, Org: "datum-cloud", Repo: "enhancements", Number: 912}
	if a.Subject("p") != b.Subject("p") {
		t.Errorf("%q != %q", a.Subject("p"), b.Subject("p"))
	}
	others := []Event{
		{Kind: KindIssue, Org: "datum-cloud", Repo: "enhancements", Number: 91},
		{Kind: KindIssue, Org: "datum-cloud", Repo: "enhancements.912", Number: 912},
		{Kind: KindIssue, Org: "milo-os", Repo: "enhancements", Number: 912},
		{Kind: KindDiscussion, Org: "datum-cloud", Repo: "enhancements", Number: 912},
		{Kind: KindRepository, Org: "datum-cloud", Repo: "enhancements"},
	}
	seen := map[string]bool{b.Subject("p"): true}
	for _, o := range others {
		s := o.Subject("p")
		if seen[s] {
			t.Errorf("%+v shares subject %q", o, s)
		}
		seen[s] = true
		for _, tok := range strings.Split(s, ".") {
			if tok == "" || strings.ContainsAny(tok, "*> ") {
				t.Errorf("subject %q has a bad token %q", s, tok)
			}
		}
	}
}
