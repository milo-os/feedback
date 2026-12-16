// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// securityWarning is said before every report is sent.
const securityWarning = "Don't include passwords, tokens, keys or other customers' data. Describe how to reproduce the problem instead."

func newSecurityCommand(out io.Writer, newAPI func() (api, error), t *terminal) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "security",
		Short: "Report a security issue privately, and see your reports",
		Long: `Report a security vulnerability in Datum Cloud to the Security Team, and see
what happened to your reports.

A report is private. Only you and the Security Team can read it. It is never
made public, never posted to GitHub and never sent to an AI model. Use this,
not "datumctl feedback submit", for anything that could be exploited.`,
		Example: `  # Send a report
  datumctl feedback security report --title "Project viewer can read connector credentials" \
    --body-file report.md --affected connectors --attach poc.txt

  # See your reports, and one in full
  datumctl feedback security list
  datumctl feedback security show sec-4m8q1`,
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(
		newSecurityReportCommand(out, newAPI, t),
		newSecurityListCommand(out, newAPI),
		newSecurityShowCommand(out, newAPI),
	)
	return cmd
}

type reportOptions struct {
	title, body, bodyFile, affected, steps, stepsFile, impact string
	creditName, creditURL                                     string
	attach                                                    []string
	yes                                                       bool
}

// reported is what security report prints.
type reported struct {
	Report string `json:"report"`
	Phase  string `json:"phase"`
	// FiledByAgent is set when no one was at a terminal to send it.
	FiledByAgent bool `json:"filedByAgent"`
}

func newSecurityReportCommand(out io.Writer, newAPI func() (api, error), t *terminal) *cobra.Command {
	opts := reportOptions{}
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Send a private vulnerability report to the Security Team",
		Long: `Send a private vulnerability report to Datum's Security Team. It never goes
through the public feedback flow: nothing is searched, posted or shared.

` + securityWarning + `

When there is no terminal, as when a script or an agent runs it, the report
is marked as filed by an agent so the Security Team knows.`,
		Example: `  datumctl feedback security report --title "Project viewer can read connector credentials" \
    --body-file report.md --affected connectors --steps-file steps.md \
    --impact "Credential disclosure across users in one project" --attach poc.txt

  # Ask to be credited when it is fixed
  datumctl feedback security report --title "..." --body "..." --credit-name "Ada L." --credit-url https://example.com`,
		Args: cobra.NoArgs,
	}
	cmd.Flags().StringVar(&opts.title, "title", "", "A one-line summary (required)")
	cmd.Flags().StringVar(&opts.body, "body", "", "What the problem is")
	cmd.Flags().StringVar(&opts.bodyFile, "body-file", "", "Read the description from this file, or - for standard input")
	cmd.Flags().StringVar(&opts.affected, "affected", "", "What is affected, such as connectors or the API")
	cmd.Flags().StringVar(&opts.steps, "steps", "", "How to reproduce it")
	cmd.Flags().StringVar(&opts.stepsFile, "steps-file", "", "Read the steps to reproduce from this file")
	cmd.Flags().StringVar(&opts.impact, "impact", "", "What someone could do with it")
	cmd.Flags().StringVar(&opts.creditName, "credit-name", "", "Credit you publicly under this name once it is fixed")
	cmd.Flags().StringVar(&opts.creditURL, "credit-url", "", "A link to show with your credit")
	cmd.Flags().StringArrayVar(&opts.attach, "attach", nil, "Attach a file, up to 5: PNG, JPEG, GIF, WebP, PDF, text or JSON, 10 MiB each")
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false, "Send without asking for confirmation")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		format, err := outputFormat(cmd)
		if err != nil {
			return err
		}
		title := strings.TrimSpace(opts.title)
		if title == "" {
			return usageErrorf("--title is required")
		}
		body, err := readText(cmd, "body", opts.body, opts.bodyFile)
		if err != nil {
			return err
		}
		if body == "" {
			return usageErrorf("describe the problem with --body or --body-file")
		}
		if opts.stepsFile == "-" && opts.bodyFile == "-" {
			return usageErrorf("only one of --body-file and --steps-file can read standard input")
		}
		steps, err := readText(cmd, "steps", opts.steps, opts.stepsFile)
		if err != nil {
			return err
		}
		if opts.creditURL != "" && opts.creditName == "" {
			return usageErrorf("--credit-url needs --credit-name")
		}
		files, err := readAttachments(opts.attach)
		if err != nil {
			return err
		}
		client, err := newAPI()
		if err != nil {
			return err
		}
		ctx := cmd.Context()

		t.note("%s", securityWarning)
		if t.interactive && !opts.yes && !t.confirm(fmt.Sprintf("Send %q to Datum's Security Team?", title)) {
			return errors.New("nothing was sent")
		}

		refs, err := uploadAll(ctx, client, t, resourceSecurityReports, files)
		if err != nil {
			return err
		}
		org, _ := cmd.Flags().GetString("org")
		spec := v1.SecurityReportSpec{
			Title: title, Description: body, Affected: strings.TrimSpace(opts.affected),
			StepsToReproduce: steps, Impact: strings.TrimSpace(opts.impact), Attachments: refs,
			Context: v1.SecurityReportContext{
				Client: v1.ClientDatumctl, ClientVersion: client.clientVersion(ctx),
				Organization: org, FiledByAgent: !t.interactive,
			},
		}
		if opts.creditName != "" {
			spec.Credit = &v1.SecurityCredit{Public: true, Name: opts.creditName, URL: opts.creditURL}
		}
		report, err := client.createSecurityReport(ctx, spec)
		if err != nil {
			return fmt.Errorf("sending your report: %w", err)
		}
		res := reported{Report: report.Name, Phase: string(v1.SecurityReportPhaseReceived), FiledByAgent: !t.interactive}
		return emit(out, format, res, func() error {
			_, _ = fmt.Fprintf(out, "Sent to the Security Team as %s.\n`datumctl feedback security show %s` shows how it's going.\n", report.Name, report.Name)
			return nil
		})
	}
	return cmd
}

// reportSummary is a report as list prints it.
type reportSummary struct {
	Name     string `json:"name"`
	Title    string `json:"title"`
	SentAt   string `json:"sentAt"`
	Phase    string `json:"phase"`
	Severity string `json:"severity,omitempty"`
}

func summarizeReport(r *v1.SecurityReport) reportSummary {
	phase := string(r.Status.Phase)
	if phase == "" {
		phase = string(v1.SecurityReportPhaseReceived)
	}
	return reportSummary{Name: r.Name, Title: r.Spec.Title, SentAt: stamp(r.CreationTimestamp), Phase: phase, Severity: string(r.Status.Severity)}
}

func newSecurityListCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "list",
		Short:   "List the security reports you sent",
		Long:    `List the security reports you sent, newest first, with where each one is: Received, Triaged, Fixing, Fixed, Disclosed, NotApplicable or Duplicate.`,
		Example: `  datumctl feedback security list`,
		Args:    cobra.NoArgs,
	}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		format, err := outputFormat(cmd)
		if err != nil {
			return err
		}
		client, err := newAPI()
		if err != nil {
			return err
		}
		reports, err := client.listSecurityReports(cmd.Context())
		if err != nil {
			return err
		}
		slices.SortStableFunc(reports, func(a, b v1.SecurityReport) int {
			return b.CreationTimestamp.Compare(a.CreationTimestamp.Time)
		})
		list := struct {
			Reports []reportSummary `json:"reports"`
		}{Reports: make([]reportSummary, 0, len(reports))}
		for i := range reports {
			list.Reports = append(list.Reports, summarizeReport(&reports[i]))
		}
		return emit(out, format, list, func() error {
			if len(list.Reports) == 0 {
				_, _ = fmt.Fprintln(out, "You haven't sent any security reports.")
				return nil
			}
			rows := make([][]string, 0, len(list.Reports))
			for _, r := range list.Reports {
				rows = append(rows, []string{r.Name, strings.SplitN(r.SentAt, "T", 2)[0], r.Phase, dash(r.Severity), truncate(r.Title, titleWidth)})
			}
			return printTable(out, []string{"NAME", "SENT", "PHASE", "SEVERITY", "TITLE"}, rows)
		})
	}
	return cmd
}

// reportDetail is what security show prints: what the reporter is told.
type reportDetail struct {
	reportSummary
	Affected string `json:"affected,omitempty"`
	// Reason is why a report is NotApplicable or a Duplicate.
	Reason   string         `json:"reason,omitempty"`
	Advisory string         `json:"advisory,omitempty"`
	CVE      string         `json:"cve,omitempty"`
	Reward   string         `json:"reward,omitempty"`
	Timeline []timelineStep `json:"timeline,omitempty"`
}

type timelineStep struct {
	Phase string `json:"phase"`
	At    string `json:"at"`
	Note  string `json:"note,omitempty"`
}

func newSecurityShowCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "show <report>",
		Short:   "Show one of your security reports and what the Security Team said",
		Long:    `Show one of your security reports: its phase and severity, each step the Security Team recorded, and the advisory once there is one.`,
		Example: `  datumctl feedback security show sec-4m8q1`,
		Args:    cobra.ExactArgs(1),
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		format, err := outputFormat(cmd)
		if err != nil {
			return err
		}
		client, err := newAPI()
		if err != nil {
			return err
		}
		r, err := client.getSecurityReport(cmd.Context(), args[0])
		if errors.Is(err, errNotFound) {
			return fmt.Errorf("you have no security report named %s; `datumctl feedback security list` shows yours", args[0])
		}
		if err != nil {
			return err
		}
		d := reportDetail{reportSummary: summarizeReport(r), Affected: r.Spec.Affected, Reason: r.Status.Reason}
		if a := r.Status.Advisory; a != nil {
			d.Advisory, d.CVE = a.URL, a.CVE
		}
		if rw := r.Status.Reward; rw != nil && rw.Kind != v1.RewardKindNone {
			d.Reward = strings.TrimSpace(string(rw.Kind) + " " + rw.Amount)
		}
		for _, step := range r.Status.Timeline {
			d.Timeline = append(d.Timeline, timelineStep{Phase: string(step.Phase), At: stamp(step.At), Note: step.Note})
		}
		return emit(out, format, d, func() error {
			_, _ = fmt.Fprintf(out, "%s\n%s\n\n", d.Title, d.Name)
			if err := printFields(out, "", [][2]string{
				{"Sent", strings.SplitN(d.SentAt, "T", 2)[0]}, {"Phase", d.Phase}, {"Severity", d.Severity},
				{"Affected", d.Affected}, {"Reason", d.Reason}, {"Advisory", d.Advisory}, {"CVE", d.CVE}, {"Reward", d.Reward},
			}); err != nil {
				return err
			}
			if len(d.Timeline) == 0 {
				return nil
			}
			_, _ = fmt.Fprintln(out, "\nTimeline")
			rows := make([][]string, 0, len(d.Timeline))
			for _, step := range d.Timeline {
				rows = append(rows, []string{"  " + strings.SplitN(step.At, "T", 2)[0], step.Phase, step.Note})
			}
			return printRows(out, rows)
		})
	}
	return cmd
}
