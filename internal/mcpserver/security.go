package mcpserver

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// The security report's own limits, as the API has them.
const (
	maxDescriptionRunes = 50000
	maxAffectedRunes    = 200
	maxStepsRunes       = 50000
	maxImpactRunes      = 10000
)

// ReportArgs are report's arguments.
type ReportArgs struct {
	Title            string `json:"title" jsonschema:"A one-line summary of the problem, up to 200 characters."`
	Description      string `json:"description" jsonschema:"What the problem is. Describe where a secret or someone else's data is exposed; never paste the secret or the data itself."`
	Affected         string `json:"affected,omitempty" jsonschema:"The part of Datum Cloud it affects, e.g. connectors or the portal sign-in."`
	StepsToReproduce string `json:"stepsToReproduce,omitempty" jsonschema:"How to see it happen, step by step."`
	Impact           string `json:"impact,omitempty" jsonschema:"What someone could do with it."`
	CreditPublicly   bool   `json:"creditPublicly,omitempty" jsonschema:"True only if the person asked to be named on Datum's acknowledgements page once it is fixed."`
	CreditName       string `json:"creditName,omitempty" jsonschema:"The name to credit, when creditPublicly is true."`
	CreditURL        string `json:"creditURL,omitempty" jsonschema:"A link to go with the credit, when creditPublicly is true."`
	ConfirmToken     string `json:"confirmToken,omitempty" jsonschema:"Leave out on the first call. On the second, the confirmToken the first call returned, once the person has confirmed the draft in a message of their own."`
}

func registerSecurityTools(s *mcp.Server, t *tools) {
	addTool(s, t, "security_"+ToolSecurityReport, &mcp.Tool{
		Name: ToolSecurityReport,
		Description: "File a private vulnerability report with Datum's Security Team for the person. It is never " +
			"made public and never compared with public posts, and it is marked as filed by an assistant. " +
			"Never include credentials, tokens, keys or data that belongs to other customers: say where they are " +
			"exposed instead. " +
			"It takes two calls. The first returns the draft and a confirmToken and files nothing. Show the " +
			"person the draft, and file it only after they confirm in a message of their own, by calling again " +
			"with the same text and that confirmToken.",
		Annotations: writes(false),
	}, t.securityReport)

	addTool(s, t, "security_"+ToolSecurityMine, &mcp.Tool{
		Name: ToolSecurityMine,
		Description: "The security reports the person has filed and where each one is: its phase, its severity " +
			"once rated, the timeline the Security Team shares with them, and any published advisory.",
		Annotations: readOnly(),
	}, t.securityMine)
}

// reportDraft is what the person confirms. Its fields are everything a
// confirm token covers.
type reportDraft struct {
	Title            string `json:"title"`
	Description      string `json:"description"`
	Affected         string `json:"affected,omitempty"`
	StepsToReproduce string `json:"stepsToReproduce,omitempty"`
	Impact           string `json:"impact,omitempty"`
	CreditPublicly   bool   `json:"creditPublicly,omitempty"`
	CreditName       string `json:"creditName,omitempty"`
	CreditURL        string `json:"creditURL,omitempty"`
}

type reportDraftOut struct {
	Filed        bool        `json:"filed"`
	Draft        reportDraft `json:"draft"`
	ConfirmToken string      `json:"confirmToken"`
	ExpiresAt    string      `json:"expiresAt"`
	Next         string      `json:"next"`
	Notes        []string    `json:"notes,omitempty"`
}

type reportFiledOut struct {
	Filed  bool   `json:"filed"`
	Report string `json:"report"`
	Phase  string `json:"phase"`
	Note   string `json:"note"`
}

const reportNext = "Nothing has been filed. Show the person this draft. Check with them that it holds no " +
	"passwords, tokens, keys or other customers' data. File it only after the person says yes in a message of " +
	"their own: call report again with the same text and this confirmToken. If they want changes, call report " +
	"with the new text and no confirmToken to get a new draft."

func (t *tools) securityReport(ctx context.Context, c *caller, args ReportArgs) answer {
	draft := reportDraft{
		Title:            strings.TrimSpace(args.Title),
		Description:      strings.TrimSpace(args.Description),
		Affected:         strings.TrimSpace(args.Affected),
		StepsToReproduce: strings.TrimSpace(args.StepsToReproduce),
		Impact:           strings.TrimSpace(args.Impact),
		CreditPublicly:   args.CreditPublicly,
	}
	// A name with no wish to be credited isn't kept.
	if draft.CreditPublicly {
		draft.CreditName, draft.CreditURL = strings.TrimSpace(args.CreditName), strings.TrimSpace(args.CreditURL)
	}
	if msg := checkLength("title", draft.Title, maxTitleRunes); msg != "" {
		return refused("%s", msg)
	}
	if msg := checkLength("description", draft.Description, maxDescriptionRunes); msg != "" {
		return refused("%s", msg)
	}
	for _, f := range []struct {
		name, value string
		limit       int
	}{
		{"affected", draft.Affected, maxAffectedRunes},
		{"stepsToReproduce", draft.StepsToReproduce, maxStepsRunes},
		{"impact", draft.Impact, maxImpactRunes},
	} {
		if f.value == "" {
			continue
		}
		if msg := checkLength(f.name, f.value, f.limit); msg != "" {
			return refused("%s", msg)
		}
	}
	user, err := c.milo.userID(ctx)
	if err != nil {
		return failed(err)
	}

	const action = "security_" + ToolSecurityReport
	var notes []string
	if args.ConfirmToken != "" {
		switch err := checkConfirmToken(args.ConfirmToken, c.token, user, action, draft, t.now()); {
		case err == nil:
			return t.fileReport(ctx, c, draft)
		case errors.Is(err, errDraftExpired):
			notes = append(notes, "That confirmation is more than 15 minutes old, so nothing was filed. Here is the draft again to confirm.")
		case errors.Is(err, errDraftChanged):
			notes = append(notes, "That confirmToken isn't for this exact draft, so nothing was filed. Here is the draft as it would be filed, to confirm again.")
		default:
			return answer{text: "Couldn't check the confirmation. Nothing was filed.", result: resultError}
		}
	}

	// A report is never searched against posts: nothing about it leaves
	// this request until it is filed.
	out := reportDraftOut{Draft: draft, Next: reportNext, Notes: notes}
	expires := t.now().Add(confirmTTL)
	if out.ConfirmToken, err = confirmToken(c.token, user, action, draft, expires); err != nil {
		return answer{text: "Couldn't prepare the draft. Nothing was filed.", result: resultError}
	}
	out.ExpiresAt = expires.UTC().Format(time.RFC3339)
	return drafted(out)
}

func (t *tools) fileReport(ctx context.Context, c *caller, draft reportDraft) answer {
	spec := v1.SecurityReportSpec{
		Title:            draft.Title,
		Description:      draft.Description,
		Affected:         draft.Affected,
		StepsToReproduce: draft.StepsToReproduce,
		Impact:           draft.Impact,
		Context: v1.SecurityReportContext{
			Client:        v1.ClientPatch,
			FiledByAgent:  true,
			ClientVersion: truncate("feedback-mcp@"+t.version, 128),
		},
	}
	if draft.CreditPublicly {
		spec.Credit = &v1.SecurityCredit{Public: true, Name: draft.CreditName, URL: draft.CreditURL}
	}
	report, err := c.milo.createSecurityReport(ctx, spec)
	if err != nil {
		return failed(err)
	}
	return done(reportFiledOut{
		Filed:  true,
		Report: report.Name,
		Phase:  string(v1.SecurityReportPhaseReceived),
		Note: "Filed. It went straight to Datum's Security Team and is never made public. security mine shows " +
			"where it is.",
	})
}

type timelineOut struct {
	Phase string `json:"phase"`
	At    string `json:"at"`
	Note  string `json:"note,omitempty"`
}

type reportOut struct {
	Name     string `json:"name"`
	Filed    string `json:"filed"`
	Title    string `json:"title"`
	Phase    string `json:"phase"`
	Severity string `json:"severity,omitempty"`
	// Reason is why it was closed as not applicable or a duplicate.
	Reason      string        `json:"reason,omitempty"`
	Timeline    []timelineOut `json:"timeline,omitempty"`
	AdvisoryURL string        `json:"advisoryURL,omitempty"`
	CVE         string        `json:"cve,omitempty"`
}

type securityMineOut struct {
	Reports []reportOut `json:"reports"`
	Note    string      `json:"note,omitempty"`
}

func (t *tools) securityMine(ctx context.Context, c *caller, _ MineArgs) answer {
	reports, err := c.milo.listSecurityReports(ctx)
	if err != nil {
		return failed(err)
	}
	sort.SliceStable(reports, func(i, j int) bool {
		return reports[j].CreationTimestamp.Before(&reports[i].CreationTimestamp)
	})
	out := securityMineOut{Reports: []reportOut{}}
	for _, report := range reports {
		item := reportOut{
			Name:     report.Name,
			Filed:    report.CreationTimestamp.UTC().Format(time.DateOnly),
			Title:    report.Spec.Title,
			Phase:    string(report.Status.Phase),
			Severity: string(report.Status.Severity),
			Reason:   report.Status.Reason,
		}
		if item.Phase == "" {
			item.Phase = string(v1.SecurityReportPhaseReceived)
		}
		for _, entry := range report.Status.Timeline {
			item.Timeline = append(item.Timeline, timelineOut{Phase: string(entry.Phase), At: entry.At.UTC().Format(time.RFC3339), Note: entry.Note})
		}
		if advisory := report.Status.Advisory; advisory != nil {
			item.AdvisoryURL, item.CVE = advisory.URL, advisory.CVE
		}
		out.Reports = append(out.Reports, item)
	}
	if len(out.Reports) == 0 {
		out.Note = "They haven't filed any security reports."
	}
	return done(out)
}
