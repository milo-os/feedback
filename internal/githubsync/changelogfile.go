package githubsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// ChangelogUpdate is one <Update> block of a Mintlify changelog file.
type ChangelogUpdate struct {
	// Line is the line the block's <Update tag starts on, from 1.
	Line int
	// Label, Description and Tags are the tag's attributes of those names.
	Label       string
	Description string
	Tags        []string
	// Title is the block's first heading, or its description when it has
	// none.
	Title string
	// Published is the date in Label.
	Published time.Time
	// Body is the block's Markdown without the heading, dedented.
	Body string
}

// updateDateLayouts are the ways a label can give the entry's date.
var updateDateLayouts = []string{"January 2, 2006", "Jan 2, 2006", "January 2 2006", "Jan 2 2006", "2006-01-02"}

// ParseChangelog returns the <Update> blocks of a Mintlify changelog file in
// the order they appear. A block that can't be read (no date in its label,
// no title, no closing tag) is left out, and why is in skipped.
func ParseChangelog(text string) (updates []ChangelogUpdate, skipped []error) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if !isUpdateTag(trimmed) {
			continue
		}
		start := i + 1
		// The opening tag can span lines: read to its closing ">".
		tag := trimmed
		end, ok := tagEnd(tag)
		for !ok && i+1 < len(lines) {
			i++
			tag += "\n" + lines[i]
			end, ok = tagEnd(tag)
		}
		if !ok {
			skipped = append(skipped, fmt.Errorf("line %d: the <Update> tag isn't closed", start))
			break
		}
		attrs := parseAttrs(tag[len("<Update"):end])
		rest := tag[end+1:]
		var content []string
		if strings.TrimSpace(rest) != "" {
			content = append(content, rest)
		}
		closed := false
		for i+1 < len(lines) {
			i++
			if strings.TrimSpace(lines[i]) == "</Update>" {
				closed = true
				break
			}
			if isUpdateTag(strings.TrimSpace(lines[i])) {
				// An Update can't hold another: this one never closed.
				i--
				break
			}
			content = append(content, lines[i])
		}
		if !closed {
			skipped = append(skipped, fmt.Errorf("line %d: no </Update> closes the block", start))
			continue
		}
		u, err := newChangelogUpdate(start, attrs, content)
		if err != nil {
			skipped = append(skipped, fmt.Errorf("line %d: %w", start, err))
			continue
		}
		updates = append(updates, u)
	}
	return updates, skipped
}

func isUpdateTag(line string) bool {
	rest, ok := strings.CutPrefix(line, "<Update")
	return ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '>' || rest[0] == '/')
}

// tagEnd is the index of the ">" that closes a JSX opening tag, outside
// quoted strings and braced expressions.
func tagEnd(tag string) (int, bool) {
	depth := 0
	var quote byte
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '{':
			depth++
		case c == '}':
			depth--
		case c == '>' && depth == 0:
			return i, true
		}
	}
	return 0, false
}

// parseAttrs reads a JSX tag's attributes: name="string", name='string' or
// name={expression}, where the expression is kept as written.
func parseAttrs(s string) map[string]string {
	out := map[string]string{}
	for i := 0; i < len(s); {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '/') {
			i++
		}
		j := i
		for j < len(s) && (s[j] == '-' || s[j] == '_' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= '0' && s[j] <= '9') {
			j++
		}
		if j == i {
			return out
		}
		name := s[i:j]
		i = j
		if i >= len(s) || s[i] != '=' {
			out[name] = "true"
			continue
		}
		i++
		if i >= len(s) {
			return out
		}
		switch q := s[i]; q {
		case '"', '\'':
			k := strings.IndexByte(s[i+1:], q)
			if k < 0 {
				return out
			}
			out[name] = s[i+1 : i+1+k]
			i += k + 2
		case '{':
			depth := 0
			k := i
			for ; k < len(s); k++ {
				if s[k] == '{' {
					depth++
				} else if s[k] == '}' {
					depth--
					if depth == 0 {
						break
					}
				}
			}
			if k >= len(s) {
				return out
			}
			out[name] = strings.TrimSpace(s[i+1 : k])
			i = k + 1
		default:
			return out
		}
	}
	return out
}

var (
	quotedString = regexp.MustCompile(`"([^"]*)"|'([^']*)'`)
	heading      = regexp.MustCompile(`^#{1,6}[ \t]+(.*?)[ \t]*#*[ \t]*$`)
	mdxComment   = regexp.MustCompile(`(?s)\{/\*.*?\*/\}`)
)

// parseTags reads a tags={["New", "Fix"]} expression.
func parseTags(expr string) []string {
	if expr == "" {
		return nil
	}
	var tags []string
	if json.Unmarshal([]byte(expr), &tags) == nil {
		return tags
	}
	for _, m := range quotedString.FindAllStringSubmatch(expr, -1) {
		tags = append(tags, m[1]+m[2])
	}
	return tags
}

func newChangelogUpdate(line int, attrs map[string]string, content []string) (ChangelogUpdate, error) {
	u := ChangelogUpdate{Line: line, Label: attrs["label"], Description: attrs["description"], Tags: parseTags(attrs["tags"])}
	var err error
	for _, layout := range updateDateLayouts {
		if u.Published, err = time.Parse(layout, strings.TrimSpace(u.Label)); err == nil {
			break
		}
	}
	if err != nil {
		return u, fmt.Errorf("the label %q isn't a date like %q", u.Label, updateDateLayouts[0])
	}
	body := dedent(content)
	for k, l := range body {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if m := heading.FindStringSubmatch(l); m != nil {
			u.Title = m[1]
			body = append(body[:k:k], body[k+1:]...)
		}
		break
	}
	if u.Title == "" {
		u.Title = u.Description
	}
	if strings.TrimSpace(u.Title) == "" {
		return u, errors.New("the block has no heading and no description to title it")
	}
	u.Body = strings.TrimSpace(mdxComment.ReplaceAllString(strings.Join(body, "\n"), ""))
	return u, nil
}

// dedent removes the indentation every non-blank line shares.
func dedent(lines []string) []string {
	common := -1
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		n := len(l) - len(strings.TrimLeft(l, " \t"))
		if common < 0 || n < common {
			common = n
		}
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		if len(l) >= common && common > 0 {
			out[i] = l[common:]
		} else {
			out[i] = strings.TrimLeft(l, " \t")
		}
	}
	return out
}

// RenderChangelogMarkdown renders an Update's Markdown to HTML as
// RenderMarkdown does, with links to the docs site's own pages
// ("/domain-dns/dns") made absolute against siteURL when it is set.
func RenderChangelogMarkdown(body, siteURL string) string {
	out := RenderMarkdown(body)
	if siteURL == "" {
		return out
	}
	return absoluteLinks(out, strings.TrimSuffix(siteURL, "/"))
}

// absoluteLinks makes root-relative href and src attributes absolute
// against base.
func absoluteLinks(bodyHTML, base string) string {
	var b strings.Builder
	z := html.NewTokenizer(strings.NewReader(bodyHTML))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			if z.Err() == io.EOF {
				return b.String()
			}
			return ""
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			b.Write(z.Raw())
			continue
		}
		t := z.Token()
		for i, a := range t.Attr {
			if (a.Key == "href" || a.Key == "src") && strings.HasPrefix(a.Val, "/") && !strings.HasPrefix(a.Val, "//") {
				t.Attr[i].Val = base + a.Val
			}
		}
		b.WriteString(t.String())
	}
}

var (
	// pullURL is the URL of a pull request on github.com, or of something
	// on its page.
	pullURL = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9][A-Za-z0-9-]{0,38})/([A-Za-z0-9._-]{1,100})/pull/([0-9]{1,10})(?:[/?#].*)?$`)
	// discussionURL is the URL of a discussion on github.com: an org's
	// ("/orgs/<org>/discussions/<n>") or a repository's.
	discussionURL = regexp.MustCompile(`^https://github\.com/(?:orgs/([A-Za-z0-9][A-Za-z0-9-]{0,38})|([A-Za-z0-9][A-Za-z0-9-]{0,38})/([A-Za-z0-9._-]{1,100}))/discussions/([0-9]{1,10})(?:[/?#].*)?$`)
)

// links returns the href of every link in a rendered body, in order.
func links(bodyHTML string) []string {
	var out []string
	z := html.NewTokenizer(strings.NewReader(bodyHTML))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			return out
		}
		if tt != html.StartTagToken {
			continue
		}
		tag, hasAttr := z.TagName()
		if string(tag) != "a" {
			continue
		}
		for hasAttr {
			var k, v []byte
			k, v, hasAttr = z.TagAttr()
			if string(k) == "href" {
				out = append(out, string(v))
			}
		}
	}
}

// PullRefs returns the pull requests a rendered body links to, once each,
// in the order first linked.
func PullRefs(bodyHTML string) []github.PullRequestRef {
	var out []github.PullRequestRef
	seen := map[string]bool{}
	for _, href := range links(bodyHTML) {
		m := pullURL.FindStringSubmatch(href)
		if m == nil {
			continue
		}
		n, err := strconv.ParseInt(m[3], 10, 32)
		if err != nil || n <= 0 {
			continue
		}
		ref := github.PullRequestRef{Org: m[1], Repo: m[2], Number: int32(n)}
		if k := strings.ToLower(fmt.Sprintf("%s/%s#%d", ref.Org, ref.Repo, ref.Number)); !seen[k] {
			seen[k] = true
			out = append(out, ref)
		}
	}
	return out
}

// linkedDiscussion is the number of the first discussion of org's
// repository repo a rendered body links to, or 0. An org's discussions
// ("/orgs/<org>/discussions/<n>") live in the repository the org chose for
// them, which for a changelog source is its discussion repository.
func linkedDiscussion(bodyHTML, org, repo string) int32 {
	for _, href := range links(bodyHTML) {
		m := discussionURL.FindStringSubmatch(href)
		if m == nil {
			continue
		}
		switch {
		case m[1] != "" && strings.EqualFold(m[1], org):
		case m[2] != "" && strings.EqualFold(m[2], org) && strings.EqualFold(m[3], repo):
		default:
			continue
		}
		if n, err := strconv.ParseInt(m[4], 10, 32); err == nil && n > 0 {
			return int32(n)
		}
	}
	return 0
}

// fileEntry is a changelog entry wanted from an Update block.
type fileEntry struct {
	name string
	u    ChangelogUpdate
	html string
	pull []github.PullRequestRef
}

// sweepChangelogFile syncs the entries of the source's changelog file:
// one for each <Update> block, except those that link one of the source's
// changelog discussions, which are that discussion's entry (discussions
// holds the names of those entries). Entries of the file that no longer
// has their block, or of a file the source no longer names, are deleted.
// Unless full, a file whose last commit every entry was synced from is
// left alone. tally counts each entry's result, and stops the sweep by
// returning an error.
func (r *SourceReconciler) sweepChangelogFile(ctx context.Context, src *v1.FeedbackSource, owned []*v1.ChangelogEntry, discussions map[string]bool, full bool, tally func(Result, error) error) error {
	gh := src.Spec.GitHub
	s := r.Syncer
	log := logf.FromContext(ctx)
	var file *v1.ChangelogFile
	if gh.Changelog != nil {
		file = gh.Changelog.File
	}
	var ours []*v1.ChangelogEntry
	for _, e := range owned {
		if _, _, _, discussion := splitName(e.Name); !discussion && e.DeletionTimestamp == nil {
			ours = append(ours, e)
		}
	}
	removeAll := func(why string) error {
		for _, e := range ours {
			if err := tally(s.removeChangelogEntry(ctx, e.Name, why)); err != nil {
				return err
			}
		}
		return nil
	}
	if file == nil {
		return removeAll("the source no longer syncs a changelog file")
	}
	prefix := strings.ToLower(gh.Org+"."+file.Repository) + "."
	var others []*v1.ChangelogEntry
	ours = slices.DeleteFunc(ours, func(e *v1.ChangelogEntry) bool {
		if !strings.HasPrefix(e.Name, prefix) {
			others = append(others, e)
			return true
		}
		return false
	})
	for _, e := range others {
		if err := tally(s.removeChangelogEntry(ctx, e.Name, "the source's changelog file is in another repository")); err != nil {
			return err
		}
	}

	f, err := s.GitHub.File(ctx, gh.InstallationID, gh.Org, file.Repository, file.Path)
	switch {
	case errors.Is(err, github.ErrNotFound):
		return removeAll(fmt.Sprintf("%s in %s/%s no longer exists or can't be seen", file.Path, gh.Org, file.Repository))
	case err != nil:
		return tally("", fmt.Errorf("reading the changelog file: %w", err))
	case f.Visibility != "public":
		return removeAll("the changelog file's repository is not public")
	}

	updates, skipped := ParseChangelog(f.Text)
	var want []fileEntry
	names := map[string]int{}
	for _, u := range updates {
		body := RenderChangelogMarkdown(u.Body, file.SiteURL)
		if n := linkedDiscussion(body, gh.Org, gh.Changelog.Repository); n > 0 && gh.Changelog.Repository != "" &&
			discussions[v1.ChangelogEntryName(gh.Org, gh.Changelog.Repository, n)] {
			continue
		}
		name := v1.ChangelogFileEntryName(gh.Org, file.Repository, u.Published, u.Title)
		// Two blocks with one date and title get one name; number the rest.
		if names[name]++; names[name] > 1 {
			n := strconv.Itoa(names[name])
			base := name
			if max := 253 - len(n) - 1; len(base) > max {
				base = strings.TrimRight(base[:max], "-")
			}
			name = base + "-" + n
		}
		want = append(want, fileEntry{name: name, u: u, html: body, pull: PullRefs(body)})
	}

	byName := map[string]*v1.ChangelogEntry{}
	for _, e := range ours {
		byName[e.Name] = e
	}
	if !full && !f.CommittedAt.IsZero() && len(byName) == len(want) && !slices.ContainsFunc(want, func(w fileEntry) bool {
		e := byName[w.name]
		return e == nil || e.Status.GitHub == nil || e.Status.GitHub.UpdatedAt == nil ||
			!e.Status.GitHub.UpdatedAt.Time.Equal(f.CommittedAt.UTC().Truncate(time.Second))
	}) {
		for range want {
			if err := tally(Unchanged, nil); err != nil {
				return err
			}
		}
		return nil
	}

	// Logged only when the file is read anew, not on every sweep.
	for _, err := range skipped {
		log.Info("Skipping a block of the changelog file", "file", gh.Org+"/"+file.Repository+"/"+file.Path, "reason", err.Error())
	}
	// One read for the issues every linked pull request closes.
	var pulls []github.PullRequestRef
	for _, w := range want {
		pulls = append(pulls, w.pull...)
	}
	closing, err := s.GitHub.ClosingIssues(ctx, gh.InstallationID, pulls)
	if err != nil {
		return tally("", fmt.Errorf("reading the issues the changelog's pull requests close: %w", err))
	}
	closes := map[string][]github.IssueRef{}
	for i, p := range pulls {
		if i < len(closing) {
			closes[strings.ToLower(fmt.Sprintf("%s/%s#%d", p.Org, p.Repo, p.Number))] = closing[i]
		}
	}

	seen := map[string]bool{}
	for _, w := range want {
		seen[w.name] = true
		if err := tally(s.syncChangelogFileEntry(ctx, src, f, w, closes)); err != nil {
			return err
		}
	}
	for _, e := range ours {
		if !seen[e.Name] {
			if err := tally(s.removeChangelogEntry(ctx, e.Name, "its block is no longer in the changelog file")); err != nil {
				return err
			}
		}
	}
	return nil
}

// syncChangelogFileEntry makes the entry for one Update block match it.
func (s *Syncer) syncChangelogFileEntry(ctx context.Context, src *v1.FeedbackSource, f *github.File, w fileEntry, closes map[string][]github.IssueRef) (Result, error) {
	defer s.lock(changelogKind.lock + w.name)()
	gh := src.Spec.GitHub
	refs := IssueRefs(w.html)
	for _, p := range w.pull {
		refs = append(refs, closes[strings.ToLower(fmt.Sprintf("%s/%s#%d", p.Org, p.Repo, p.Number))]...)
	}
	refs, err := s.publicIssues(ctx, src, refs)
	if err != nil {
		return "", err
	}
	body := UnlinkIssues(w.html, func(ref github.IssueRef) bool {
		return !slices.ContainsFunc(refs, func(r github.IssueRef) bool { return issueRefName(r) == issueRefName(ref) })
	})
	var posts, refNames []string
	for _, ref := range refs {
		post := v1.PostName(ref.Org, ref.Repo, ref.Number)
		ok, err := s.existingPost(ctx, post)
		if err != nil {
			return "", err
		}
		if ok {
			posts = append(posts, post)
		}
		refNames = append(refNames, issueRefName(ref))
	}
	slices.Sort(posts)
	posts = slices.Compact(posts)
	slices.Sort(refNames)
	refNames = slices.Compact(refNames)
	categories := Categories(src.Spec.CategoryMapping, append([]string{w.u.Description}, w.u.Tags...))
	link := &v1.GitHubLink{URL: fmt.Sprintf("https://github.com/%s/%s/blob/%s/%s#L%d", f.Org, f.Repo, f.Branch, f.Path, w.u.Line)}
	if !f.CommittedAt.IsZero() {
		link.UpdatedAt = syncedTime(f.CommittedAt)
	}
	st := v1.ChangelogEntryStatus{
		Title:       w.u.Title,
		PublishedAt: *syncedTime(w.u.Published),
		Categories:  categories,
		BodyHTML:    SanitizeHTML(body),
		Posts:       posts,
		IssueRefs:   refNames,
		GitHub:      link,
	}
	labels := map[string]string{v1.LabelOrg: strings.ToLower(gh.Org)}
	for _, c := range categories {
		labels[v1.CategoryLabelPrefix+c] = ""
	}
	// Without a commit time, the read is as new as now.
	updated := f.CommittedAt
	if updated.IsZero() {
		updated = s.now()
	}
	return writeMirror(ctx, s, changelogKind, mirrorWrite{name: w.name, keep: true, labels: labels, status: st, updatedAt: updated}, true, nil)
}
