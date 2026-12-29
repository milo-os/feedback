// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/types"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// staffAPI is what the staff commands read. Unlike the rest of api it is the
// platform's own context, where only Datum staff have access and everyone's
// feedback is visible. An empty user means every user.
type staffAPI interface {
	allVotes(ctx context.Context, user string) ([]v1.Vote, error)
	allSubscriptions(ctx context.Context, user string) ([]v1.Subscription, error)
	allSubmissions(ctx context.Context, user string) ([]v1.Submission, error)
	allSubmissionReviews(ctx context.Context) ([]v1.SubmissionReview, error)
	// platformPost also returns hidden posts.
	platformPost(ctx context.Context, name string) (*v1.Post, error)
	// organizationMembers returns the IDs of the users in an organization, or
	// errNotFound when there is no such organization.
	organizationMembers(ctx context.Context, organization string) ([]string, error)
}

// errForbidden is matched by a refusal, whose text is the server's reason.
var errForbidden = errors.New("forbidden")

// The outcomes of the security check on a submission.
const (
	checkPassed     = "passed"
	checkFlagged    = "flagged"
	checkNotChecked = "not-checked"
)

// accountReport is what the staff commands print.
type accountReport struct {
	// User or Organization is who was asked about.
	User         string `json:"user,omitempty"`
	Organization string `json:"organization,omitempty"`
	// Submissions are what they sent, newest first.
	Submissions []accountSubmission `json:"submissions"`
	// SubmissionsError is why the submissions couldn't be read.
	SubmissionsError string `json:"submissionsError,omitempty"`
	// Posts are what they voted for or follow, latest activity first.
	Posts []accountPost `json:"posts"`
}

// accountSubmission is a submission as staff see it in a terminal. Everything
// its sender wrote or their client filled in is left out until the security
// check passes: a terminal's output ends up in scripts, logs and AI agents,
// and an unchecked submission may describe a vulnerability. So is the reason
// it was rejected for, which can repeat what it says.
type accountSubmission struct {
	// Name is left out, and NameWithheld set, when the sender chose it and
	// the security check hasn't passed.
	Name         string `json:"name,omitempty"`
	NameWithheld bool   `json:"nameWithheld,omitempty"`
	User         string `json:"user"`
	// NotAMemberNow says the sender isn't in the organization that was asked
	// about. Their client named it, and nothing checks that.
	NotAMemberNow bool   `json:"notAMemberNow,omitempty"`
	Kind          string `json:"kind"`
	SentAt        string `json:"sentAt"`
	Phase         string `json:"phase"`
	Reason        string `json:"reason,omitempty"`
	Post          string `json:"post,omitempty"`
	// SecurityCheck is passed, flagged or not-checked.
	SecurityCheck string `json:"securityCheck"`
	Title         string `json:"title,omitempty"`
	// Organization and Project are where it was sent from.
	Organization string `json:"organization,omitempty"`
	Project      string `json:"project,omitempty"`
}

type accountPost struct {
	Name   string `json:"name"`
	Title  string `json:"title,omitempty"`
	Status string `json:"status,omitempty"`
	Stage  string `json:"stage,omitempty"`
	URL    string `json:"url,omitempty"`
	// Hidden says staff hid the post, and Missing that it no longer exists.
	Hidden       bool            `json:"hidden,omitempty"`
	Missing      bool            `json:"missing,omitempty"`
	LastActiveAt string          `json:"lastActiveAt,omitempty"`
	People       []accountPerson `json:"people"`

	active time.Time
}

// accountPerson is one user's interest in a post.
type accountPerson struct {
	User      string `json:"user"`
	Voted     bool   `json:"voted"`
	Following bool   `json:"following"`
	// NotAMemberNow says the vote was recorded against the organization, but
	// the user isn't in it now.
	NotAMemberNow bool `json:"notAMemberNow,omitempty"`
}

// account is whose feedback to show: one user, or an organization and its
// current members.
type account struct {
	user         string
	organization string
	members      map[string]bool
}

// ownsVote reports whether a vote counts for the account. An organization's
// votes are those of its members now, plus those recorded against it when
// they were cast.
func (a account) ownsVote(v *v1.Vote) bool {
	if a.organization == "" {
		return v.Spec.UserRef.Name == a.user
	}
	return a.members[v.Spec.UserRef.Name] || slices.Contains(v.Status.Organizations, a.organization)
}

// outsider reports whether the user isn't in the organization now.
func (a account) outsider(user string) bool {
	return a.organization != "" && !a.members[user]
}

func (a account) ownsSubscription(s *v1.Subscription) bool {
	if a.organization == "" {
		return s.Spec.UserRef.Name == a.user
	}
	return a.members[s.Spec.UserRef.Name]
}

func (a account) ownsSubmission(s *v1.Submission) bool {
	if a.organization == "" {
		return s.Spec.UserRef.Name == a.user
	}
	return a.members[s.Spec.UserRef.Name] || s.Spec.Context.Organization == a.organization
}

func newStaffCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "staff",
		Short: "For Datum staff: see what a user or an organization asked for",
		Long: `See what one user or one organization asked for: the feedback they sent, and
the posts they voted for or follow, each with its current status.

These commands read everyone's feedback, so they only work for Datum staff
with access to it.`,
		Example: `  datumctl feedback staff user 312983457298312345
  datumctl feedback staff organization acme-x7k2`,
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(newStaffUserCommand(out, newAPI), newStaffOrganizationCommand(out, newAPI))
	return cmd
}

// resourceName is what a user ID or an organization's name may be.
var resourceName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

func newStaffUserCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "user <user-id>",
		Short: "Show what one user sent, voted for and follows",
		Long: `Show what one user asked for: the feedback they sent, and the posts they voted
for or follow, each with its current status.

A user is named by their ID, which is on their page in the staff portal. A
submission's title is only shown once the security check has passed it.
Security reports are never included.`,
		Example: `  datumctl feedback staff user 312983457298312345
  datumctl feedback staff user 312983457298312345 -o json`,
		Args: cobra.ExactArgs(1),
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		user := strings.TrimPrefix(args[0], "users/")
		if !resourceName.MatchString(user) {
			return usageErrorf("%q isn't a user ID; it is on the user's page in the staff portal", args[0])
		}
		return runStaff(cmd, out, newAPI, account{user: user})
	}
	return cmd
}

func newStaffOrganizationCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "organization <name>",
		Aliases: []string{"org"},
		Short:   "Show what the people in one organization sent, voted for and follow",
		Long: `Show what an organization asked for: everything its current members sent, voted
for or follow, plus older votes and feedback recorded against it from people
who aren't members now. Someone in two organizations counts for both.

People who aren't members now are marked. Feedback names whatever organization
its sender's client filled in, so treat what they sent as unconfirmed.

Feedback a member sent from a different organization says which. That, and a
submission's title and rejection reason, are only shown once the security check
has passed it. Security reports are never included.`,
		Example: `  datumctl feedback staff organization acme-x7k2
  datumctl feedback staff organization acme-x7k2 -o json`,
		Args: cobra.ExactArgs(1),
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		name := strings.TrimPrefix(args[0], "organizations/")
		if !resourceName.MatchString(name) {
			return usageErrorf("%q isn't an organization's name", args[0])
		}
		return runStaff(cmd, out, newAPI, account{organization: name})
	}
	return cmd
}

func runStaff(cmd *cobra.Command, out io.Writer, newAPI func() (api, error), who account) error {
	format, err := outputFormat(cmd)
	if err != nil {
		return err
	}
	client, err := newAPI()
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if who.organization != "" {
		ids, err := client.organizationMembers(ctx, who.organization)
		if errors.Is(err, errNotFound) {
			return fmt.Errorf("there is no organization named %s", who.organization)
		}
		if err != nil {
			return staffError("reading the organization's members", err)
		}
		who.members = make(map[string]bool, len(ids))
		for _, id := range ids {
			who.members[id] = true
		}
	}
	report, err := loadAccount(ctx, client, who)
	if err != nil {
		return err
	}
	return emit(out, format, report, func() error { return printAccount(out, report) })
}

// staffError says who a staff command is for when it was refused.
func staffError(doing string, err error) error {
	if errors.Is(err, errForbidden) {
		return fmt.Errorf("%s: this is only for Datum staff with access to feedback: %w", doing, err)
	}
	return fmt.Errorf("%s: %w", doing, err)
}

func loadAccount(ctx context.Context, client staffAPI, who account) (*accountReport, error) {
	report := &accountReport{User: who.user, Organization: who.organization, Submissions: []accountSubmission{}, Posts: []accountPost{}}
	votes, err := client.allVotes(ctx, who.user)
	if err != nil {
		return nil, staffError("reading votes", err)
	}
	follows, err := client.allSubscriptions(ctx, who.user)
	if err != nil {
		return nil, staffError("reading follows", err)
	}
	report.Posts = groupPosts(who, votes, follows)
	if err := readPosts(ctx, client, report.Posts); err != nil {
		return nil, staffError("reading posts", err)
	}

	subs, err := client.allSubmissions(ctx, who.user)
	if errors.Is(err, errForbidden) {
		// Staff who only view feedback can read votes and not submissions.
		report.SubmissionsError = err.Error()
		return report, nil
	}
	if err != nil {
		return nil, staffError("reading submissions", err)
	}
	subs = slices.DeleteFunc(subs, func(s v1.Submission) bool { return !who.ownsSubmission(&s) })
	if len(subs) == 0 {
		return report, nil
	}
	reviews, err := client.allSubmissionReviews(ctx)
	if err != nil {
		return nil, staffError("reading the security checks", err)
	}
	checks := make(map[submissionID]string, len(reviews))
	for i := range reviews {
		for _, owner := range reviews[i].OwnerReferences {
			if owner.Kind == "Submission" {
				checks[submissionID{owner.Name, owner.UID}] = securityCheck(&reviews[i])
			}
		}
	}
	slices.SortStableFunc(subs, func(a, b v1.Submission) int {
		return b.CreationTimestamp.Compare(a.CreationTimestamp.Time)
	})
	for i := range subs {
		report.Submissions = append(report.Submissions, summarizeForStaff(who, &subs[i], cmp.Or(checks[submissionID{subs[i].Name, subs[i].UID}], checkNotChecked)))
	}
	return report, nil
}

// submissionID tells a submission from an earlier one with the same name. A
// deleted submission's review can outlive it for a moment, and what it says
// isn't about the new one.
type submissionID struct {
	name string
	uid  types.UID
}

func securityCheck(r *v1.SubmissionReview) string {
	switch {
	case r.Status.Triage == nil:
		return checkNotChecked
	case r.Status.Triage.LikelySecurityIssue:
		return checkFlagged
	}
	return checkPassed
}

// generatedName is the name the API gives a submission whose client didn't
// name it. Any other was chosen by its sender.
var generatedName = regexp.MustCompile(`^sub-[a-z0-9]{5}$`)

func summarizeForStaff(who account, s *v1.Submission, check string) accountSubmission {
	user := s.Spec.UserRef.Name
	sum := accountSubmission{
		User: user, NotAMemberNow: who.outsider(user), Kind: string(s.Spec.Kind), SentAt: stamp(s.CreationTimestamp),
		Phase: string(cmp.Or(s.Status.Phase, v1.SubmissionPhasePendingReview)), SecurityCheck: check,
	}
	if check == checkPassed || generatedName.MatchString(s.Name) {
		sum.Name = s.Name
	} else {
		sum.NameWithheld = true
	}
	if s.Status.PostRef != nil {
		sum.Post = s.Status.PostRef.Name
	}
	if check == checkPassed {
		sum.Title, sum.Reason = s.Spec.Title, s.Status.Reason
		sum.Organization, sum.Project = s.Spec.Context.Organization, s.Spec.Context.Project
	}
	return sum
}

// groupPosts gathers the account's votes and follows by post, the latest
// activity first.
func groupPosts(who account, votes []v1.Vote, follows []v1.Subscription) []accountPost {
	type interest struct {
		active time.Time
		people map[string]*accountPerson
	}
	byPost := map[string]*interest{}
	person := func(post, user string, at time.Time) *accountPerson {
		in := byPost[post]
		if in == nil {
			in = &interest{people: map[string]*accountPerson{}}
			byPost[post] = in
		}
		if at.After(in.active) {
			in.active = at
		}
		if in.people[user] == nil {
			in.people[user] = &accountPerson{User: user, NotAMemberNow: who.outsider(user)}
		}
		return in.people[user]
	}
	for i := range votes {
		if v := &votes[i]; who.ownsVote(v) {
			person(v.Spec.PostRef.Name, v.Spec.UserRef.Name, v.CreationTimestamp.Time).Voted = true
		}
	}
	for i := range follows {
		if s := &follows[i]; who.ownsSubscription(s) {
			person(s.Spec.PostRef.Name, s.Spec.UserRef.Name, s.CreationTimestamp.Time).Following = true
		}
	}

	posts := make([]accountPost, 0, len(byPost))
	for name, in := range byPost {
		p := accountPost{Name: name, active: in.active}
		if !in.active.IsZero() {
			p.LastActiveAt = in.active.UTC().Format(time.RFC3339)
		}
		for _, person := range in.people {
			p.People = append(p.People, *person)
		}
		slices.SortFunc(p.People, func(a, b accountPerson) int { return cmp.Compare(a.User, b.User) })
		posts = append(posts, p)
	}
	slices.SortFunc(posts, func(a, b accountPost) int {
		return cmp.Or(b.active.Compare(a.active), cmp.Compare(a.Name, b.Name))
	})
	return posts
}

// readPosts fills in each post's title and status.
func readPosts(ctx context.Context, client staffAPI, posts []accountPost) error {
	names := make([]string, len(posts))
	for i := range posts {
		names[i] = posts[i].Name
	}
	got, err := readEach(names, func(name string) (*v1.Post, error) { return client.platformPost(ctx, name) })
	if err != nil {
		return err
	}
	for i, p := range got {
		if p == nil {
			posts[i].Missing = true
			continue
		}
		sum := summarize(p, mine{})
		posts[i].Title, posts[i].Status, posts[i].Stage, posts[i].URL = sum.Title, sum.Status, sum.Stage, sum.URL
		posts[i].Hidden = p.Spec.Hidden
	}
	return nil
}

// printable drops control characters, so text somebody else wrote can't move
// the cursor or recolour a staff member's terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
}

// withheld is what a table shows in place of a title.
var withheld = map[string]string{
	checkFlagged:    "(may be a security issue; read it in the staff portal)",
	checkNotChecked: "(not checked for security yet; read it in the staff portal)",
}

func printAccount(out io.Writer, r *accountReport) error {
	who := "This user"
	if r.Organization != "" {
		who = "This organization"
	}
	if len(r.Submissions) == 0 && len(r.Posts) == 0 && r.SubmissionsError == "" {
		_, _ = fmt.Fprintf(out, "%s hasn't sent any feedback, or voted for or followed any posts.\n", who)
		return nil
	}
	switch {
	case r.SubmissionsError != "":
		_, _ = fmt.Fprintf(out, "You can't read the feedback they sent: %s\n", printable(r.SubmissionsError))
	case len(r.Submissions) == 0:
		_, _ = fmt.Fprintf(out, "%s hasn't sent any feedback.\n", who)
	default:
		_, _ = fmt.Fprintln(out, "Feedback they sent")
		header := []string{"NAME", "SENT", "REVIEW", "TITLE", "POST OR REASON"}
		if r.Organization != "" {
			header = append(header, "USER", "SENT FROM")
		}
		rows := make([][]string, 0, len(r.Submissions))
		for _, s := range r.Submissions {
			outcome := s.Post
			if s.Reason != "" {
				outcome = truncate(printable(s.Reason), titleWidth)
			}
			title := truncate(printable(s.Title), 48)
			if s.SecurityCheck != checkPassed {
				title = withheld[s.SecurityCheck]
			}
			name := s.Name
			if s.NameWithheld {
				name = "(withheld)"
			}
			row := []string{name, day(s.SentAt), cmp.Or(phaseLabels[s.Phase], s.Phase), title, dash(outcome)}
			if r.Organization != "" {
				from := ""
				if s.Organization != r.Organization {
					from = truncate(printable(s.Organization), 48)
				}
				user := s.User
				if s.NotAMemberNow {
					user += " (not a member now)"
				}
				row = append(row, user, dash(from))
			}
			rows = append(rows, row)
		}
		if err := printTable(out, header, rows); err != nil {
			return err
		}
	}

	_, _ = fmt.Fprintln(out)
	if len(r.Posts) == 0 {
		_, _ = fmt.Fprintf(out, "%s hasn't voted for or followed any posts.\n", who)
		return nil
	}
	_, _ = fmt.Fprintln(out, "Posts they voted for or follow")
	header := []string{"NAME", "STATUS", "STAGE", "VOTED", "FOLLOWS", "LATEST", "TITLE"}
	rows := make([][]string, 0, len(r.Posts))
	for _, p := range r.Posts {
		voted, following := 0, 0
		for _, person := range p.People {
			if person.Voted {
				voted++
			}
			if person.Following {
				following++
			}
		}
		title := truncate(printable(p.Title), titleWidth)
		switch {
		case p.Missing:
			title = "(this post no longer exists)"
		case p.Hidden:
			title += " (hidden)"
		}
		count := func(n int) string {
			switch {
			case n == 0:
				return dash("")
			case r.Organization == "":
				return "yes"
			}
			return fmt.Sprint(n)
		}
		rows = append(rows, []string{p.Name, dash(p.Status), dash(p.Stage), count(voted), count(following), dash(day(p.LastActiveAt)), title})
	}
	return printTable(out, header, rows)
}

// day is the date of a stamp.
func day(at string) string {
	date, _, _ := strings.Cut(at, "T")
	return date
}
