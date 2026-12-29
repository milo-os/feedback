// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// postSummary is a post as the commands print it.
type postSummary struct {
	Name       string   `json:"name"`
	Title      string   `json:"title"`
	Status     string   `json:"status,omitempty"`
	Stage      string   `json:"stage,omitempty"`
	Votes      int32    `json:"votes"`
	Categories []string `json:"categories,omitempty"`
	URL        string   `json:"url,omitempty"`
	CreatedAt  string   `json:"createdAt,omitempty"`
	// Voted and Following say whether the caller votes for or follows it.
	Voted     bool `json:"voted"`
	Following bool `json:"following"`
	// LastChange is the latest delivery stage change.
	LastChange *stageChange `json:"lastChange,omitempty"`
}

type stageChange struct {
	Stage string `json:"stage"`
	At    string `json:"at"`
	Cause string `json:"cause,omitempty"`
}

// mine is what the caller votes for and follows, by post name.
type mine struct {
	voted, following map[string]bool
}

func loadMine(ctx context.Context, client api) (mine, error) {
	m := mine{voted: map[string]bool{}, following: map[string]bool{}}
	votes, err := client.listVotes(ctx)
	if err != nil {
		return m, fmt.Errorf("reading your votes: %w", err)
	}
	for _, v := range votes {
		m.voted[v.Spec.PostRef.Name] = true
	}
	subs, err := client.listSubscriptions(ctx)
	if err != nil {
		return m, fmt.Errorf("reading the posts you follow: %w", err)
	}
	for _, s := range subs {
		m.following[s.Spec.PostRef.Name] = true
	}
	return m, nil
}

func summarize(p *v1.Post, m mine) postSummary {
	s := postSummary{
		Name: p.Name, Title: p.Status.Title, Status: string(p.Status.State),
		Votes: p.Status.Votes.Total, Categories: p.Status.Categories,
		Voted: m.voted[p.Name], Following: m.following[p.Name],
	}
	if gh := p.Status.GitHub; gh != nil {
		s.URL, s.CreatedAt = gh.URL, stamp(gh.CreatedAt)
	}
	if d := p.Status.Delivery; d != nil {
		s.Stage = string(d.Stage)
		if n := len(d.History); n > 0 {
			last := d.History[n-1]
			s.LastChange = &stageChange{Stage: string(last.Stage), At: stamp(last.At), Cause: last.Cause}
		}
	}
	return s
}

// titleWidth is how much of a title a table row shows.
const titleWidth = 72

// printPosts writes posts as a table.
func printPosts(out io.Writer, posts []postSummary) error {
	rows := make([][]string, 0, len(posts))
	for _, p := range posts {
		voted := ""
		if p.Voted {
			voted = "yes"
		}
		rows = append(rows, []string{p.Name, strconv.Itoa(int(p.Votes)), dash(voted), dash(p.Status), dash(p.Stage), truncate(p.Title, titleWidth)})
	}
	return printTable(out, []string{"NAME", "VOTES", "VOTED", "STATUS", "STAGE", "TITLE"}, rows)
}

var (
	githubIssueURL = regexp.MustCompile(`^https?://github\.com/([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9._-]+)/issues/([0-9]+)(?:[/?#].*)?$`)
	githubIssueRef = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9._-]+)#([0-9]+)$`)
)

// postName is the post an argument names: a post name
// ("datum-cloud.enhancements.913"), or its GitHub issue as
// "datum-cloud/enhancements#913" or a URL.
func postName(arg string) string {
	arg = strings.TrimSpace(arg)
	for _, re := range []*regexp.Regexp{githubIssueURL, githubIssueRef} {
		if m := re.FindStringSubmatch(arg); m != nil {
			n, _ := strconv.ParseInt(m[3], 10, 32)
			return v1.PostName(m[1], m[2], int32(n))
		}
	}
	return strings.ToLower(arg)
}

// noPost words a post that isn't there.
func noPost(name string) error {
	return fmt.Errorf("there is no post named %s; `datumctl feedback search` finds posts", name)
}

// getPosts reads posts by name, a few at a time, keeping their order and
// leaving out any that no longer exist.
func getPosts(ctx context.Context, client api, names []string) ([]v1.Post, error) {
	got, err := readEach(names, func(name string) (*v1.Post, error) { return client.getPost(ctx, name) })
	if err != nil {
		return nil, err
	}
	var out []v1.Post
	for _, p := range got {
		if p != nil {
			out = append(out, *p)
		}
	}
	return out, nil
}

// readEach reads posts by name, a few at a time. The result has one entry for
// each name, nil for a post that isn't there.
func readEach(names []string, read func(name string) (*v1.Post, error)) ([]*v1.Post, error) {
	got := make([]*v1.Post, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, name := range names {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			got[i], errs[i] = read(name)
		})
	}
	wg.Wait()
	for i, err := range errs {
		switch {
		case errors.Is(err, errNotFound):
			got[i] = nil
		case err != nil:
			return nil, err
		}
	}
	return got, nil
}

// labelValue is what a label selector value or a category name may be.
var labelValue = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

type listOptions struct {
	status, category, stage, org, sort string
	all                                bool
	limit                              int
}

const defaultListLimit = 25

func newListCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	opts := listOptions{}
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List roadmap posts, with their votes, status and delivery stage",
		Long: `List the posts on Datum Cloud's public roadmap: what people have asked for,
how many votes each has, its status, and how far along it is.

Posts that have shipped or been closed are left out unless you ask for them
with --status or --all.

Statuses:  none, backlog, planning, on-deck, in-progress, shipped, closed
Stages:    requested, planned, picked-up, released, closed
Sorts:     top (most votes), trending (most recent votes), newest, changed
           (latest stage change)`,
		Example: `  # The most wanted open posts
  datumctl feedback list

  # What's being built now, for one category
  datumctl feedback list --status in-progress --category deliver

  # What's gaining votes fastest
  datumctl feedback list --sort trending

  # Everything, including shipped and closed posts, as JSON
  datumctl feedback list --all --limit 0 -o json`,
		Args: cobra.NoArgs,
	}
	cmd.Flags().StringVar(&opts.status, "status", "", "Only posts with this status")
	cmd.Flags().StringVar(&opts.category, "category", "", "Only posts in this category, such as build, deliver or connect")
	cmd.Flags().StringVar(&opts.stage, "stage", "", "Only posts at this delivery stage")
	cmd.Flags().StringVar(&opts.org, "github-org", "", "Only posts from this GitHub organization, such as datum-cloud")
	cmd.Flags().StringVar(&opts.sort, "sort", "top", "Order: top, trending, newest or changed")
	cmd.Flags().BoolVar(&opts.all, "all", false, "Include posts that have shipped or been closed")
	cmd.Flags().IntVar(&opts.limit, "limit", defaultListLimit, "Most posts to show; 0 for all")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		format, err := outputFormat(cmd)
		if err != nil {
			return err
		}
		selector, err := opts.selector()
		if err != nil {
			return err
		}
		less, err := sortBy(opts.sort)
		if err != nil {
			return err
		}
		if opts.limit < 0 {
			return usageErrorf("--limit can't be negative; use 0 for every post")
		}
		client, err := newAPI()
		if err != nil {
			return err
		}
		posts, err := client.listPosts(cmd.Context(), selector)
		if err != nil {
			return err
		}
		m, err := loadMine(cmd.Context(), client)
		if err != nil {
			return err
		}
		slices.SortStableFunc(posts, less)
		total := len(posts)
		if opts.limit > 0 && total > opts.limit {
			posts = posts[:opts.limit]
		}
		list := postList{Total: total, Posts: make([]postSummary, 0, len(posts))}
		for i := range posts {
			list.Posts = append(list.Posts, summarize(&posts[i], m))
		}
		return emit(out, format, list, func() error {
			if total == 0 {
				_, _ = fmt.Fprintln(out, "No posts match.")
				return nil
			}
			if err := printPosts(out, list.Posts); err != nil {
				return err
			}
			if len(list.Posts) < total {
				_, _ = fmt.Fprintf(out, "\nShowing %d of %d posts. Use --limit 0 for all of them.\n", len(list.Posts), total)
			}
			return nil
		})
	}
	return cmd
}

// postList is what list and search print.
type postList struct {
	// Total is how many posts matched, before --limit.
	Total int           `json:"total"`
	Posts []postSummary `json:"posts"`
}

// selector is the label selector for the filters.
func (o listOptions) selector() (string, error) {
	var parts []string
	if o.status != "" {
		if !slices.Contains(v1.ValidPostStates, v1.PostState(o.status)) {
			return "", usageErrorf("unknown --status %q; use none, backlog, planning, on-deck, in-progress, shipped or closed", o.status)
		}
		parts = append(parts, v1.LabelState+"="+o.status)
	} else if !o.all {
		parts = append(parts, fmt.Sprintf("%s notin (%s,%s)", v1.LabelState, v1.PostStateShipped, v1.PostStateClosed))
	}
	if o.stage != "" {
		if !slices.Contains(v1.ValidDeliveryStages, v1.DeliveryStage(o.stage)) {
			return "", usageErrorf("unknown --stage %q; use requested, planned, picked-up, released or closed", o.stage)
		}
		parts = append(parts, v1.LabelStage+"="+o.stage)
	}
	if o.category != "" {
		category := strings.ToLower(o.category)
		if !labelValue.MatchString(category) {
			return "", usageErrorf("--category %q isn't a category name; they look like build or deliver", o.category)
		}
		parts = append(parts, v1.CategoryLabelPrefix+category)
	}
	if o.org != "" {
		org := strings.ToLower(o.org)
		if !labelValue.MatchString(org) {
			return "", usageErrorf("--github-org %q isn't a GitHub organization name", o.org)
		}
		parts = append(parts, v1.LabelOrg+"="+org)
	}
	return strings.Join(parts, ","), nil
}

// sortBy is the order --sort asks for. Ties go to the post with more votes,
// then by name, so the order is the same every time.
func sortBy(name string) (func(a, b v1.Post) int, error) {
	var key func(p *v1.Post) int64
	switch name {
	case "top":
		key = func(p *v1.Post) int64 { return int64(p.Status.Votes.Total) }
	case "trending":
		key = func(p *v1.Post) int64 { return p.Status.Votes.TrendingScore }
	case "newest":
		key = func(p *v1.Post) int64 {
			if gh := p.Status.GitHub; gh != nil {
				return gh.CreatedAt.Unix()
			}
			return 0
		}
	case "changed":
		key = lastChanged
	default:
		return nil, usageErrorf("unknown --sort %q; use top, trending, newest or changed", name)
	}
	return func(a, b v1.Post) int {
		if ka, kb := key(&a), key(&b); ka != kb {
			if ka > kb {
				return -1
			}
			return 1
		}
		if a.Status.Votes.Total != b.Status.Votes.Total {
			return int(b.Status.Votes.Total - a.Status.Votes.Total)
		}
		return strings.Compare(a.Name, b.Name)
	}, nil
}

// lastChanged is when a post's delivery stage last changed.
func lastChanged(p *v1.Post) int64 {
	d := p.Status.Delivery
	if d == nil || len(d.History) == 0 {
		return 0
	}
	return d.History[len(d.History)-1].At.Unix()
}

const (
	defaultSearchLimit = 10
	maxSearchLimit     = 50
)

func newSearchCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "search <words>",
		Short: "Search roadmap posts by keyword",
		Long: `Search the posts on Datum Cloud's public roadmap by keyword, best match
first. It matches words in a post's title and text, so use the words someone
would have written, not a question.`,
		Example: `  # Has anyone asked for this?
  datumctl feedback search wildcard hostnames

  # More results, as JSON
  datumctl feedback search "private dns" --limit 25 -o json`,
		Args: cobra.MinimumNArgs(1),
	}
	cmd.Flags().IntVar(&limit, "limit", defaultSearchLimit, "Most posts to show, up to 50")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		format, err := outputFormat(cmd)
		if err != nil {
			return err
		}
		query := strings.TrimSpace(strings.Join(args, " "))
		if query == "" {
			return usageErrorf("give some words to search for")
		}
		if limit < 1 || limit > maxSearchLimit {
			return usageErrorf("--limit must be between 1 and %d", maxSearchLimit)
		}
		client, err := newAPI()
		if err != nil {
			return err
		}
		posts, err := search(cmd.Context(), client, query, limit)
		if err != nil {
			return err
		}
		list := postList{Total: len(posts), Posts: posts}
		if list.Posts == nil {
			list.Posts = []postSummary{}
		}
		return emit(out, format, list, func() error {
			if len(posts) == 0 {
				_, _ = fmt.Fprintf(out, "No posts match %q. `datumctl feedback submit` sends it as new feedback.\n", query)
				return nil
			}
			return printPosts(out, posts)
		})
	}
	return cmd
}

// search returns the posts matching a keyword query, best first, as they are
// now: the search index doesn't hold votes or the delivery stage.
func search(ctx context.Context, client api, query string, limit int) ([]postSummary, error) {
	names, err := client.searchPosts(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	posts, err := getPosts(ctx, client, names)
	if err != nil {
		return nil, err
	}
	m, err := loadMine(ctx, client)
	if err != nil {
		return nil, err
	}
	out := make([]postSummary, 0, len(posts))
	for i := range posts {
		out = append(out, summarize(&posts[i], m))
	}
	return out, nil
}

// postDetail is what show prints.
type postDetail struct {
	postSummary
	Summary     string        `json:"summary,omitempty"`
	IssueType   string        `json:"issueType,omitempty"`
	Release     string        `json:"release,omitempty"`
	MergedInto  string        `json:"mergedInto,omitempty"`
	DatumVotes  int32         `json:"datumVotes"`
	GitHubVotes int32         `json:"githubVotes"`
	History     []stageChange `json:"history,omitempty"`
	Work        *workSummary  `json:"work,omitempty"`
}

type workSummary struct {
	Done  int32      `json:"done"`
	Total int32      `json:"total"`
	Items []workItem `json:"items,omitempty"`
}

type workItem struct {
	Ref    string `json:"ref"`
	Kind   string `json:"kind"`
	Title  string `json:"title,omitempty"`
	State  string `json:"state"`
	Status string `json:"status,omitempty"`
	URL    string `json:"url,omitempty"`
}

func newShowCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show <post>",
		Short: "Show one post: its votes, status, and the work behind it",
		Long: `Show one roadmap post: what it asks for, its votes and status, each step of
its delivery, the work items behind it, and whether you vote for or follow
it.

Name the post as list and search print it, or by its GitHub issue.`,
		Example: `  datumctl feedback show datum-cloud.enhancements.913
  datumctl feedback show datum-cloud/enhancements#913
  datumctl feedback show https://github.com/datum-cloud/enhancements/issues/913`,
		Args: cobra.ExactArgs(1),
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
		name := postName(args[0])
		post, err := client.getPost(cmd.Context(), name)
		if errors.Is(err, errNotFound) {
			return noPost(name)
		}
		if err != nil {
			return err
		}
		m, err := loadMine(cmd.Context(), client)
		if err != nil {
			return err
		}
		d := detail(post, m)
		return emit(out, format, d, func() error { return printDetail(out, d) })
	}
	return cmd
}

func detail(p *v1.Post, m mine) postDetail {
	d := postDetail{
		postSummary: summarize(p, m), Summary: p.Status.Summary, IssueType: p.Status.IssueType,
		Release: p.Status.Release, MergedInto: p.Status.MergedInto,
		DatumVotes: p.Status.Votes.Datum, GitHubVotes: p.Status.Votes.GitHub,
	}
	del := p.Status.Delivery
	if del == nil {
		return d
	}
	for _, h := range del.History {
		d.History = append(d.History, stageChange{Stage: string(h.Stage), At: stamp(h.At), Cause: h.Cause})
	}
	if w := del.Work; w != nil && len(w.Items) > 0 {
		d.Work = &workSummary{Done: w.Done, Total: w.Total}
		for _, it := range w.Items {
			d.Work.Items = append(d.Work.Items, workItem{Ref: it.Ref, Kind: it.Kind, Title: it.Title, State: it.State, Status: string(it.Status), URL: it.URL})
		}
	}
	return d
}

func printDetail(out io.Writer, d postDetail) error {
	_, _ = fmt.Fprintf(out, "%s\n%s\n\n", d.Title, d.Name)
	votes := strconv.Itoa(int(d.Votes))
	if d.GitHubVotes > 0 {
		votes += fmt.Sprintf(" (%d on Datum, %d 👍 on GitHub)", d.DatumVotes, d.GitHubVotes)
	}
	var you []string
	if d.Voted {
		you = append(you, "voted")
	}
	if d.Following {
		you = append(you, "following")
	}
	if err := printFields(out, "", [][2]string{
		{"Status", d.Status}, {"Stage", d.Stage}, {"Votes", votes},
		{"Categories", strings.Join(d.Categories, ", ")}, {"Type", d.IssueType}, {"Release", d.Release},
		{"Merged into", d.MergedInto}, {"Issue", d.URL}, {"You", strings.Join(you, ", ")},
	}); err != nil {
		return err
	}
	if d.Summary != "" {
		_, _ = fmt.Fprintf(out, "\n%s\n", d.Summary)
	}
	if len(d.History) > 0 {
		_, _ = fmt.Fprintln(out, "\nDelivery")
		rows := make([][]string, 0, len(d.History))
		for _, h := range d.History {
			rows = append(rows, []string{"  " + strings.SplitN(h.At, "T", 2)[0], h.Stage, h.Cause})
		}
		if err := printRows(out, rows); err != nil {
			return err
		}
	}
	if w := d.Work; w != nil {
		_, _ = fmt.Fprintf(out, "\nWork (%d of %d done)\n", w.Done, w.Total)
		rows := make([][]string, 0, len(w.Items))
		for _, it := range w.Items {
			state := it.State
			if it.Status != "" && it.Status != string(v1.PostStateNone) {
				state = it.Status
			}
			rows = append(rows, []string{"  " + it.Ref, state, truncate(it.Title, titleWidth)})
		}
		if err := printRows(out, rows); err != nil {
			return err
		}
	}
	return nil
}
