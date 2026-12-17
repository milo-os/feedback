package mcpserver

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

var wildcardIdea = map[string]any{
	"title": "  Wildcard hostnames on load balancers ",
	"body":  "I'd like *.example.com to reach one load balancer.",
}

func with(args map[string]any, extra map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range args {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func TestSubmitDraftsFirstAndSendsNothing(t *testing.T) {
	e := setup(t)
	e.milo.searchResults = []string{"datum-cloud.enhancements.650", "datum-cloud.enhancements.700", "datum-cloud.enhancements.913", "datum-cloud.enhancements.701"}
	out := ok[submitDraftOut](t, e.session(t, MCPPath, asAlice), ToolSubmit, wildcardIdea)

	if out.Sent || out.ConfirmToken == "" {
		t.Fatalf("got %+v", out)
	}
	if out.Draft != (submitDraft{Kind: "idea", Title: "Wildcard hostnames on load balancers", Body: "I'd like *.example.com to reach one load balancer."}) {
		t.Errorf("draft = %+v", out.Draft)
	}
	// Closed posts aren't offered, nor is "Custom hostnames", which shares one
	// word with the draft; shipped ones are listed apart.
	if len(out.SimilarPosts) != 1 || out.SimilarPosts[0].Name != "datum-cloud.enhancements.913" {
		t.Errorf("similar = %+v", out.SimilarPosts)
	}
	if len(out.AlreadyShipped) != 1 || out.AlreadyShipped[0].Name != "datum-cloud.enhancements.701" {
		t.Errorf("shipped = %+v", out.AlreadyShipped)
	}
	for _, r := range e.milo.seen() {
		if strings.HasSuffix(r.Path, "/resourcesearchqueries") {
			if got := r.Body["spec"].(map[string]any)["query"]; got != "wildcard hostnames load balancers example.com reach one" {
				t.Errorf("searched for %q, want the draft's keywords", got)
			}
		}
	}
	if out.ExpiresAt != "2026-12-17T12:15:00Z" {
		t.Errorf("expires at %s", out.ExpiresAt)
	}
	for _, want := range []string{"Nothing has been sent", "says yes in a message of their own", "vote for that post instead"} {
		if !strings.Contains(out.Next, want) {
			t.Errorf("next doesn't say %q: %s", want, out.Next)
		}
	}
	if wrote := e.milo.wrote(); len(wrote) != 0 {
		t.Errorf("a draft wrote to Milo: %+v", wrote)
	}
	if e.calls(ToolSubmit, resultDraft) != 1 || e.calls(ToolSubmit, resultOK) != 0 {
		t.Errorf("draft=%v ok=%v", e.calls(ToolSubmit, resultDraft), e.calls(ToolSubmit, resultOK))
	}
}

func TestSubmitSendsTheConfirmedDraft(t *testing.T) {
	e := setup(t)
	s := e.session(t, MCPPath, asAlice)
	draft := ok[submitDraftOut](t, s, ToolSubmit, with(wildcardIdea, map[string]any{"kind": "Bug"}))
	*e.clock = e.clock.Add(14 * time.Minute)
	sent := ok[submittedOut](t, s, ToolSubmit, with(wildcardIdea, map[string]any{"kind": "bug", "confirmToken": draft.ConfirmToken}))

	if !sent.Sent || sent.Submission != "sub-x1" || sent.Review != "in review" {
		t.Errorf("got %+v", sent)
	}
	wrote := e.milo.wrote()
	if len(wrote) != 1 || wrote[0].Method != http.MethodPost || !strings.HasSuffix(wrote[0].Path, "/control-plane"+feedbackAPI+"/submissions") {
		t.Fatalf("wrote %+v", wrote)
	}
	body := wrote[0].Body
	spec := body["spec"].(map[string]any)
	if body["kind"] != "Submission" || spec["kind"] != "bug" || spec["title"] != "Wildcard hostnames on load balancers" ||
		spec["body"] != "I'd like *.example.com to reach one load balancer." {
		t.Errorf("submission = %v", body)
	}
	ctx := spec["context"].(map[string]any)
	if ctx["client"] != "patch" || ctx["clientVersion"] != "feedback-mcp@v1.2.3" || ctx["project"] != "web" {
		t.Errorf("context = %v", ctx)
	}
	// Who sent it comes from Milo, never from this server.
	if _, set := spec["userRef"]; set {
		t.Errorf("the submission names its own user: %v", spec)
	}
	if e.calls(ToolSubmit, resultOK) != 1 {
		t.Errorf("ok calls = %v", e.calls(ToolSubmit, resultOK))
	}
}

func TestSubmitLeavesOutAProjectThatIsNotAName(t *testing.T) {
	for header, want := range map[string]any{"": nil, "../../x": nil, "Web Project": nil, "web": "web"} {
		e := setup(t)
		s := e.session(t, MCPPath, map[string]string{"Authorization": "Bearer " + aliceToken, ProjectHeader: header})
		draft := ok[submitDraftOut](t, s, ToolSubmit, wildcardIdea)
		ok[submittedOut](t, s, ToolSubmit, with(wildcardIdea, map[string]any{"confirmToken": draft.ConfirmToken}))
		ctx := e.milo.wrote()[0].Body["spec"].(map[string]any)["context"].(map[string]any)
		if ctx["project"] != want {
			t.Errorf("header %q: project = %v, want %v", header, ctx["project"], want)
		}
	}
}

// Whatever is wrong with a confirmation, the answer is a fresh draft and
// nothing sent.
func TestSubmitDoesNotSendWithoutAMatchingConfirmation(t *testing.T) {
	cases := map[string]struct {
		change func(e *env, args map[string]any, token string) (map[string]any, map[string]string)
		note   string
	}{
		"a made-up token": {
			change: func(_ *env, args map[string]any, _ string) (map[string]any, map[string]string) {
				return with(args, map[string]any{"confirmToken": "yes"}), asAlice
			},
			note: "isn't for this exact draft",
		},
		"a token with the right shape": {
			change: func(_ *env, args map[string]any, token string) (map[string]any, map[string]string) {
				exp, _, _ := strings.Cut(token, ".")
				return with(args, map[string]any{"confirmToken": exp + ".AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}), asAlice
			},
			note: "isn't for this exact draft",
		},
		"a changed body": {
			change: func(_ *env, args map[string]any, token string) (map[string]any, map[string]string) {
				return with(args, map[string]any{"body": "Something else entirely.", "confirmToken": token}), asAlice
			},
			note: "isn't for this exact draft",
		},
		"a changed title": {
			change: func(_ *env, args map[string]any, token string) (map[string]any, map[string]string) {
				return with(args, map[string]any{"title": "Wildcard hostnames", "confirmToken": token}), asAlice
			},
			note: "isn't for this exact draft",
		},
		"a changed kind": {
			change: func(_ *env, args map[string]any, token string) (map[string]any, map[string]string) {
				return with(args, map[string]any{"kind": "bug", "confirmToken": token}), asAlice
			},
			note: "isn't for this exact draft",
		},
		"someone else's token": {
			change: func(_ *env, args map[string]any, token string) (map[string]any, map[string]string) {
				return with(args, map[string]any{"confirmToken": token}), map[string]string{"Authorization": "Bearer bob-token"}
			},
			note: "isn't for this exact draft",
		},
		"a token signed without the person's session": {
			// Everything in a token but its key can be known to the model.
			change: func(e *env, args map[string]any, _ string) (map[string]any, map[string]string) {
				draft := submitDraft{Kind: "idea", Title: "Wildcard hostnames on load balancers", Body: "I'd like *.example.com to reach one load balancer."}
				forged, _ := confirmToken("", alice, ToolSubmit, draft, e.clock.Add(confirmTTL))
				return with(args, map[string]any{"confirmToken": forged}), asAlice
			},
			note: "isn't for this exact draft",
		},
		"a later expiry than was signed": {
			change: func(_ *env, args map[string]any, token string) (map[string]any, map[string]string) {
				_, sig, _ := strings.Cut(token, ".")
				return with(args, map[string]any{"confirmToken": "zzzzzz." + sig}), asAlice
			},
			note: "isn't for this exact draft",
		},
		"too late": {
			change: func(e *env, args map[string]any, token string) (map[string]any, map[string]string) {
				*e.clock = e.clock.Add(15 * time.Minute)
				return with(args, map[string]any{"confirmToken": token}), asAlice
			},
			note: "more than 15 minutes old",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			first := ok[submitDraftOut](t, e.session(t, MCPPath, asAlice), ToolSubmit, wildcardIdea)
			args, headers := tc.change(e, wildcardIdea, first.ConfirmToken)
			again := ok[submitDraftOut](t, e.session(t, MCPPath, headers), ToolSubmit, args)
			if again.Sent || again.ConfirmToken == "" {
				t.Errorf("got %+v", again)
			}
			if len(again.Notes) == 0 || !strings.Contains(again.Notes[0], tc.note) || !strings.Contains(again.Notes[0], "nothing was sent") {
				t.Errorf("notes = %v", again.Notes)
			}
			if wrote := e.milo.wrote(); len(wrote) != 0 {
				t.Errorf("something was sent: %+v", wrote)
			}
		})
	}
}

func TestSubmitsTokenIsNoGoodForASecurityReport(t *testing.T) {
	e := setup(t)
	first := ok[submitDraftOut](t, e.session(t, MCPPath, asAlice), ToolSubmit, map[string]any{"title": "T", "body": "B"})
	out := ok[reportDraftOut](t, e.session(t, SecurityMCPPath, asAlice), ToolSecurityReport,
		map[string]any{"title": "T", "description": "B", "confirmToken": first.ConfirmToken})
	if out.Filed || len(e.milo.wrote()) != 0 {
		t.Errorf("a feedback confirmation filed a report: %+v", out)
	}
}

func TestSubmitStillDraftsWhenSearchIsDown(t *testing.T) {
	e := setup(t)
	e.milo.searchStatus = http.StatusServiceUnavailable
	s := e.session(t, MCPPath, asAlice)
	draft := ok[submitDraftOut](t, s, ToolSubmit, wildcardIdea)
	if draft.ConfirmToken == "" || len(draft.SimilarPosts) != 0 || len(draft.Notes) != 1 || !strings.Contains(draft.Notes[0], "Couldn't look for similar posts") {
		t.Fatalf("got %+v", draft)
	}
	sent := ok[submittedOut](t, s, ToolSubmit, with(wildcardIdea, map[string]any{"confirmToken": draft.ConfirmToken}))
	if !sent.Sent {
		t.Errorf("got %+v", sent)
	}
}

func TestSubmitRefusesWhatTheAPIWould(t *testing.T) {
	e := setup(t)
	s := e.session(t, MCPPath, asAlice)
	for name, tc := range map[string]struct {
		args map[string]any
		want string
	}{
		"no title":     {map[string]any{"title": " ", "body": "b"}, "title is required"},
		"no body":      {map[string]any{"title": "t", "body": ""}, "body is required"},
		"a long title": {map[string]any{"title": strings.Repeat("é", 201), "body": "b"}, "title is 201 characters; the most it can be is 200"},
		"a long body":  {map[string]any{"title": "t", "body": strings.Repeat("x", 20001)}, "body is 20001 characters"},
		"an odd kind":  {map[string]any{"title": "t", "body": "b", "kind": "vulnerability"}, "isn't one of idea, bug or other"},
	} {
		text, isErr := call(t, s, ToolSubmit, tc.args)
		if !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s: got %v %q", name, isErr, text)
		}
	}
	// A title of exactly 200 characters, counted as the API counts them.
	ok[submitDraftOut](t, s, ToolSubmit, map[string]any{"title": strings.Repeat("é", 200), "body": "b"})
	if len(e.milo.wrote()) != 0 {
		t.Errorf("something was sent: %+v", e.milo.wrote())
	}
}

func TestSubmitPassesOnWhyMiloRefused(t *testing.T) {
	e := setup(t)
	s := e.session(t, MCPPath, asAlice)
	draft := ok[submitDraftOut](t, s, ToolSubmit, wildcardIdea)
	e.milo.failWrites = http.StatusTooManyRequests
	e.milo.failMessage = "you've sent a lot of feedback today"
	text, isErr := call(t, s, ToolSubmit, with(wildcardIdea, map[string]any{"confirmToken": draft.ConfirmToken}))
	if !isErr || text != "you've sent a lot of feedback today" {
		t.Errorf("got %v %q", isErr, text)
	}
}

var leakReport = map[string]any{
	"title":            "Connector tokens readable across projects",
	"description":      "A member of one project can read another project's connector tokens.",
	"affected":         "connectors",
	"stepsToReproduce": "1. Create two projects. 2. List connectors with the other project's name.",
	"impact":           "Someone could use another customer's connector.",
}

func TestSecurityReportDraftsFirstAndNeverSearches(t *testing.T) {
	e := setup(t)
	e.milo.searchResults = []string{"datum-cloud.enhancements.913"}
	text, isErr := call(t, e.session(t, SecurityMCPPath, asAlice), ToolSecurityReport, leakReport)
	if isErr {
		t.Fatal(text)
	}
	if strings.Contains(text, "datum-cloud.enhancements.913") || strings.Contains(text, "similar") {
		t.Errorf("a report draft lists posts:\n%s", text)
	}
	for _, r := range e.milo.seen() {
		if !strings.HasSuffix(r.Path, "/selfsubjectreviews") {
			t.Errorf("drafting a report sent %s %s: nothing about it may leave before it is filed", r.Method, r.Path)
		}
	}
	out := ok[reportDraftOut](t, e.session(t, SecurityMCPPath, asAlice), ToolSecurityReport, leakReport)
	if out.Filed || out.ConfirmToken == "" || out.Draft.Affected != "connectors" {
		t.Errorf("got %+v", out)
	}
	for _, want := range []string{"Nothing has been filed", "no passwords, tokens, keys or other customers' data", "says yes in a message of their own"} {
		if !strings.Contains(out.Next, want) {
			t.Errorf("next doesn't say %q: %s", want, out.Next)
		}
	}
}

func TestSecurityReportFilesTheConfirmedDraftAsAnAgent(t *testing.T) {
	e := setup(t)
	s := e.session(t, SecurityMCPPath, asAlice)
	args := with(leakReport, map[string]any{"creditPublicly": true, "creditName": "Alice A.", "creditURL": "https://alice.example"})
	draft := ok[reportDraftOut](t, s, ToolSecurityReport, args)
	filed := ok[reportFiledOut](t, s, ToolSecurityReport, with(args, map[string]any{"confirmToken": draft.ConfirmToken}))

	if !filed.Filed || filed.Report != "sec-x1" || filed.Phase != "Received" {
		t.Errorf("got %+v", filed)
	}
	wrote := e.milo.wrote()
	if len(wrote) != 1 || !strings.HasSuffix(wrote[0].Path, "/control-plane"+feedbackAPI+"/securityreports") {
		t.Fatalf("wrote %+v", wrote)
	}
	spec := wrote[0].Body["spec"].(map[string]any)
	if wrote[0].Body["kind"] != "SecurityReport" || spec["title"] != leakReport["title"] || spec["description"] != leakReport["description"] ||
		spec["affected"] != "connectors" || spec["stepsToReproduce"] != leakReport["stepsToReproduce"] || spec["impact"] != leakReport["impact"] {
		t.Errorf("report = %v", spec)
	}
	ctx := spec["context"].(map[string]any)
	if ctx["filedByAgent"] != true || ctx["client"] != "patch" || ctx["clientVersion"] != "feedback-mcp@v1.2.3" {
		t.Errorf("context = %v", ctx)
	}
	credit := spec["credit"].(map[string]any)
	if credit["public"] != true || credit["name"] != "Alice A." || credit["url"] != "https://alice.example" {
		t.Errorf("credit = %v", credit)
	}
	if _, set := spec["userRef"]; set {
		t.Errorf("the report names its own user: %v", spec)
	}
	if _, set := spec["reporter"]; set {
		t.Errorf("the report names an outside reporter: %v", spec)
	}
	if e.calls("security_report", resultOK) != 1 || e.calls("security_report", resultDraft) != 1 {
		t.Errorf("ok=%v draft=%v", e.calls("security_report", resultOK), e.calls("security_report", resultDraft))
	}
}

func TestSecurityReportKeepsNoNameWithoutAWishToBeCredited(t *testing.T) {
	e := setup(t)
	s := e.session(t, SecurityMCPPath, asAlice)
	args := with(leakReport, map[string]any{"creditName": "Alice A."})
	draft := ok[reportDraftOut](t, s, ToolSecurityReport, args)
	if draft.Draft.CreditName != "" {
		t.Errorf("draft = %+v", draft.Draft)
	}
	ok[reportFiledOut](t, s, ToolSecurityReport, with(args, map[string]any{"confirmToken": draft.ConfirmToken}))
	if credit, set := e.milo.wrote()[0].Body["spec"].(map[string]any)["credit"]; set {
		t.Errorf("credit = %v", credit)
	}
}

func TestSecurityReportDoesNotFileWithoutAMatchingConfirmation(t *testing.T) {
	e := setup(t)
	s := e.session(t, SecurityMCPPath, asAlice)
	draft := ok[reportDraftOut](t, s, ToolSecurityReport, leakReport)
	for name, args := range map[string]map[string]any{
		"a made-up token":       with(leakReport, map[string]any{"confirmToken": "confirmed"}),
		"a changed description": with(leakReport, map[string]any{"description": "Something else.", "confirmToken": draft.ConfirmToken}),
		"added steps":           with(leakReport, map[string]any{"stepsToReproduce": "curl with a token", "confirmToken": draft.ConfirmToken}),
		"credit switched on":    with(leakReport, map[string]any{"creditPublicly": true, "creditName": "A", "confirmToken": draft.ConfirmToken}),
	} {
		again := ok[reportDraftOut](t, s, ToolSecurityReport, args)
		if again.Filed || len(again.Notes) == 0 || !strings.Contains(again.Notes[0], "nothing was filed") {
			t.Errorf("%s: got %+v", name, again)
		}
	}
	*e.clock = e.clock.Add(16 * time.Minute)
	late := ok[reportDraftOut](t, s, ToolSecurityReport, with(leakReport, map[string]any{"confirmToken": draft.ConfirmToken}))
	if late.Filed || !strings.Contains(late.Notes[0], "more than 15 minutes old") {
		t.Errorf("late: got %+v", late)
	}
	if wrote := e.milo.wrote(); len(wrote) != 0 {
		t.Errorf("something was filed: %+v", wrote)
	}
}

func TestSecurityReportRefusesWhatTheAPIWould(t *testing.T) {
	e := setup(t)
	s := e.session(t, SecurityMCPPath, asAlice)
	for name, tc := range map[string]struct {
		args map[string]any
		want string
	}{
		"no title":        {map[string]any{"title": "", "description": "d"}, "title is required"},
		"no description":  {map[string]any{"title": "t", "description": " "}, "description is required"},
		"a long affected": {map[string]any{"title": "t", "description": "d", "affected": strings.Repeat("x", 201)}, "affected is 201 characters"},
		"a long impact":   {map[string]any{"title": "t", "description": "d", "impact": strings.Repeat("x", 10001)}, "impact is 10001 characters"},
	} {
		text, isErr := call(t, s, ToolSecurityReport, tc.args)
		if !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s: got %v %q", name, isErr, text)
		}
	}
}

func TestSecurityMineListsThePersonsReports(t *testing.T) {
	e := setup(t)
	s := e.session(t, SecurityMCPPath, asAlice)
	if out := ok[securityMineOut](t, s, ToolSecurityMine, nil); out.Reports == nil || len(out.Reports) != 0 || !strings.Contains(out.Note, "haven't filed") {
		t.Errorf("empty: got %+v", out)
	}
	e.milo.reports = []map[string]any{
		{"metadata": map[string]any{"name": "sec-old", "creationTimestamp": "2026-10-01T08:00:00Z"},
			"spec": map[string]any{"title": "Old one", "description": "secret details"},
			"status": map[string]any{"phase": "Fixed", "severity": "high",
				"timeline": []any{map[string]any{"phase": "Triaged", "at": "2026-10-02T08:00:00Z", "note": "Confirmed"}},
				"advisory": map[string]any{"url": "https://datum.net/advisories/1", "cve": "CVE-2026-0001"}}},
		{"metadata": map[string]any{"name": "sec-new", "creationTimestamp": "2026-12-16T08:00:00Z"},
			"spec": map[string]any{"title": "New one", "description": "more secret details"}},
	}
	text, isErr := call(t, s, ToolSecurityMine, nil)
	if isErr {
		t.Fatal(text)
	}
	if strings.Contains(text, "secret details") {
		t.Errorf("security mine repeats what the reports say:\n%s", text)
	}
	out := ok[securityMineOut](t, s, ToolSecurityMine, nil)
	if len(out.Reports) != 2 {
		t.Fatalf("got %+v", out)
	}
	newest, old := out.Reports[0], out.Reports[1]
	if newest.Name != "sec-new" || newest.Phase != "Received" || newest.Filed != "2026-12-16" {
		t.Errorf("newest = %+v", newest)
	}
	if old.Phase != "Fixed" || old.Severity != "high" || old.CVE != "CVE-2026-0001" || old.AdvisoryURL != "https://datum.net/advisories/1" ||
		len(old.Timeline) != 1 || old.Timeline[0].Note != "Confirmed" {
		t.Errorf("old = %+v", old)
	}
}
