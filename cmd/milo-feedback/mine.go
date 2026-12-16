// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// mineReport is what mine prints.
type mineReport struct {
	// Submissions are what the caller sent, newest first.
	Submissions []submissionSummary `json:"submissions"`
	// Following are the posts the caller follows, latest stage change first.
	Following []postSummary `json:"following"`
}

type submissionSummary struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Title  string `json:"title"`
	SentAt string `json:"sentAt"`
	// Phase is PendingReview, Approved, Merged or Rejected.
	Phase string `json:"phase"`
	// Reason is why it was rejected.
	Reason string `json:"reason,omitempty"`
	// Post is the post it became or was merged into.
	Post string `json:"post,omitempty"`
}

func newMineCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mine",
		Short: "Show the feedback you sent and the posts you follow",
		Long: `Show what happened to your feedback: everything you sent, with where it is in
review and the post it became, and every post you follow, with its delivery
stage and when that last changed.

You follow a post when you vote for it, when feedback you sent becomes it or
is merged into it, or when you follow it yourself.`,
		Example: `  datumctl feedback mine
  datumctl feedback mine -o json`,
		Args: cobra.NoArgs,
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
		ctx := cmd.Context()
		subs, err := client.listSubmissions(ctx)
		if err != nil {
			return fmt.Errorf("reading what you sent: %w", err)
		}
		m, err := loadMine(ctx, client)
		if err != nil {
			return err
		}
		names := make([]string, 0, len(m.following))
		for name := range m.following {
			names = append(names, name)
		}
		slices.Sort(names)
		posts, err := getPosts(ctx, client, names)
		if err != nil {
			return err
		}
		changed, _ := sortBy("changed")
		slices.SortStableFunc(posts, changed)

		report := mineReport{Submissions: []submissionSummary{}, Following: []postSummary{}}
		slices.SortStableFunc(subs, func(a, b v1.Submission) int {
			return b.CreationTimestamp.Compare(a.CreationTimestamp.Time)
		})
		for _, s := range subs {
			sum := submissionSummary{
				Name: s.Name, Kind: string(s.Spec.Kind), Title: s.Spec.Title, SentAt: stamp(s.CreationTimestamp),
				Phase: string(s.Status.Phase), Reason: s.Status.Reason,
			}
			if sum.Phase == "" {
				sum.Phase = string(v1.SubmissionPhasePendingReview)
			}
			if s.Status.PostRef != nil {
				sum.Post = s.Status.PostRef.Name
			}
			report.Submissions = append(report.Submissions, sum)
		}
		for i := range posts {
			report.Following = append(report.Following, summarize(&posts[i], m))
		}
		return emit(out, format, report, func() error { return printMine(out, report) })
	}
	return cmd
}

// phaseLabels are submission phases as a person reads them.
var phaseLabels = map[string]string{
	string(v1.SubmissionPhasePendingReview): "in review",
	string(v1.SubmissionPhaseApproved):      "accepted",
	string(v1.SubmissionPhaseMerged):        "merged",
	string(v1.SubmissionPhaseRejected):      "not accepted",
}

func printMine(out io.Writer, r mineReport) error {
	if len(r.Submissions) == 0 && len(r.Following) == 0 {
		_, _ = fmt.Fprintln(out, "You haven't sent any feedback or followed any posts yet.\n`datumctl feedback list` shows what others have asked for, and `datumctl feedback submit` sends your own.")
		return nil
	}
	if len(r.Submissions) > 0 {
		_, _ = fmt.Fprintln(out, "Feedback you sent")
		rows := make([][]string, 0, len(r.Submissions))
		for _, s := range r.Submissions {
			outcome := s.Post
			if s.Reason != "" {
				outcome = truncate(s.Reason, titleWidth)
			}
			label := phaseLabels[s.Phase]
			if label == "" {
				label = s.Phase
			}
			rows = append(rows, []string{s.Name, strings.SplitN(s.SentAt, "T", 2)[0], label, truncate(s.Title, 48), dash(outcome)})
		}
		if err := printTable(out, []string{"NAME", "SENT", "REVIEW", "TITLE", "POST OR REASON"}, rows); err != nil {
			return err
		}
	}
	if len(r.Following) > 0 {
		if len(r.Submissions) > 0 {
			_, _ = fmt.Fprintln(out)
		}
		_, _ = fmt.Fprintln(out, "Posts you follow")
		rows := make([][]string, 0, len(r.Following))
		for _, p := range r.Following {
			changed := ""
			if p.LastChange != nil {
				changed = strings.SplitN(p.LastChange.At, "T", 2)[0]
			}
			voted := ""
			if p.Voted {
				voted = "yes"
			}
			rows = append(rows, []string{p.Name, dash(p.Stage), dash(changed), dash(voted), truncate(p.Title, titleWidth)})
		}
		if err := printTable(out, []string{"NAME", "STAGE", "CHANGED", "VOTED", "TITLE"}, rows); err != nil {
			return err
		}
	}
	return nil
}
