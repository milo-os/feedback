package githubsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/net/html"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

var syncedChangelogEntries = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "feedback_sync_changelog_entries_total",
	Help: "Changelog entries synced from GitHub discussions, by source and result (created, updated, unchanged, deleted, skipped, failed).",
}, []string{"source", "result"})

func init() {
	metrics.Registry.MustRegister(syncedChangelogEntries)
}

// SyncChangelogEntry re-reads one discussion of the source's changelog
// repository and makes its changelog entry match it: creates the entry,
// applies changes to it, or deletes it when the discussion is gone, was
// moved out of the changelog category or to another repository, or its
// repository isn't public. A source with no changelog has no entries to
// sync.
func (s *Syncer) SyncChangelogEntry(ctx context.Context, src *v1.FeedbackSource, number int32) (Result, error) {
	cl := src.Spec.GitHub.Changelog
	if cl == nil || cl.Repository == "" {
		return Skipped, nil
	}
	defer s.lock(changelogKind.lock + v1.ChangelogEntryName(src.Spec.GitHub.Org, cl.Repository, number))()
	return s.syncChangelogEntry(ctx, src, number)
}

// syncChangelogEntry is SyncChangelogEntry with the entry's lock held.
func (s *Syncer) syncChangelogEntry(ctx context.Context, src *v1.FeedbackSource, number int32) (Result, error) {
	gh := src.Spec.GitHub
	repo := gh.Changelog.Repository
	name := v1.ChangelogEntryName(gh.Org, repo, number)
	d, err := s.GitHub.Discussion(ctx, gh.InstallationID, gh.Org, repo, number)
	if errors.Is(err, github.ErrNotFound) {
		return removeMirror(ctx, s, changelogKind, name, "the discussion no longer exists or can't be seen")
	}
	if err != nil {
		return "", fmt.Errorf("reading discussion %d of %s/%s: %w", number, gh.Org, repo, err)
	}
	w, err := s.desiredChangelogEntry(ctx, src, name, d)
	if err != nil {
		return "", err
	}
	// Only a direct read gets here, so no re-read is ever needed.
	return writeMirror(ctx, s, changelogKind, w, true, nil)
}

// desiredChangelogEntry maps a discussion read from GitHub to the entry
// name.
func (s *Syncer) desiredChangelogEntry(ctx context.Context, src *v1.FeedbackSource, name string, d *github.Discussion) (mirrorWrite, error) {
	gh := src.Spec.GitHub
	cl := gh.Changelog
	w := mirrorWrite{name: name, updatedAt: d.UpdatedAt}
	switch {
	case !strings.EqualFold(d.Org, gh.Org) || !strings.EqualFold(d.Repo, cl.Repository):
		w.why = fmt.Sprintf("the discussion moved to %s/%s", d.Org, d.Repo)
		return w, nil
	case d.Visibility != "public":
		w.why = "the changelog repository is not public"
		return w, nil
	case !strings.EqualFold(d.Category, cl.DiscussionCategory) && !strings.EqualFold(d.CategoryName, cl.DiscussionCategory):
		w.why = fmt.Sprintf("the discussion is in the %q category, not %q", d.CategoryName, cl.DiscussionCategory)
		return w, nil
	}
	refs, public, err := s.publicIssues(ctx, src, IssueRefs(d.BodyHTML))
	if err != nil {
		return w, err
	}
	// Links to issues that aren't public are unwrapped, so the body says
	// no more about them than issueRefs does: only the text GitHub wrote.
	body := UnlinkIssues(d.BodyHTML, func(ref github.IssueRef) bool { return !public(ref) })
	var posts []string
	for _, ref := range refs {
		post := v1.PostName(ref.Org, ref.Repo, ref.Number)
		ok, err := s.existingPost(ctx, post)
		if err != nil {
			return w, err
		}
		if ok {
			posts = append(posts, post)
		}
	}
	slices.Sort(posts)
	posts = slices.Compact(posts)
	var refNames []string
	for _, ref := range refs {
		refNames = append(refNames, issueRefName(ref))
	}
	categories := Categories(src.Spec.CategoryMapping, d.Labels)
	st := v1.ChangelogEntryStatus{
		Title:       d.Title,
		PublishedAt: *syncedTime(d.PublishedAt),
		Categories:  categories,
		BodyHTML:    SanitizeHTML(body),
		Posts:       posts,
		IssueRefs:   refNames,
		Reactions:   v1.ChangelogReactions{ThumbsUp: int32(d.ThumbsUp)},
		GitHub:      &v1.GitHubLink{URL: d.URL, Number: d.Number, UpdatedAt: syncedTime(d.UpdatedAt)},
	}
	labels := map[string]string{v1.LabelOrg: strings.ToLower(gh.Org), v1.SearchTenantLabel: v1.SearchTenantRoot}
	for _, c := range categories {
		labels[v1.CategoryLabelPrefix+c] = ""
	}
	w.keep, w.status, w.labels = true, st, labels
	return w, nil
}

// issueRefName is an issue reference as a changelog entry stores it:
// "<org>/<repo>#<number>", lower-cased.
func issueRefName(ref github.IssueRef) string {
	return strings.ToLower(fmt.Sprintf("%s/%s#%d", ref.Org, ref.Repo, ref.Number))
}

// issueURL is the URL of an issue on github.com, or of something on its
// page, such as a comment.
var issueURL = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9][A-Za-z0-9-]{0,38})/([A-Za-z0-9._-]{1,100})/issues/([0-9]{1,10})(?:[/?#].*)?$`)

// IssueRefs returns the issues a discussion body, as GitHub renders it,
// links to, sorted and once each. GitHub turns every reference it can
// resolve to an issue into a link to the issue, whether it was written as
// "#913", "datum-cloud/enhancements#913" or a URL, and leaves references
// in code alone. Links to pull requests and discussions aren't issues.
func IssueRefs(bodyHTML string) []github.IssueRef {
	var out []github.IssueRef
	seen := map[string]bool{}
	z := html.NewTokenizer(strings.NewReader(bodyHTML))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		tag, hasAttr := z.TagName()
		if string(tag) != "a" {
			continue
		}
		for hasAttr {
			var k, v []byte
			k, v, hasAttr = z.TagAttr()
			if string(k) != "href" {
				continue
			}
			ref, ok := issueRef(string(v))
			if !ok {
				continue
			}
			if k := issueRefName(ref); !seen[k] {
				seen[k] = true
				out = append(out, ref)
			}
		}
	}
	slices.SortFunc(out, func(a, b github.IssueRef) int { return strings.Compare(issueRefName(a), issueRefName(b)) })
	return out
}

// UnlinkIssues removes the links to issues for which drop is true from a
// body as GitHub renders it, keeping their text.
func UnlinkIssues(bodyHTML string, drop func(github.IssueRef) bool) string {
	var b strings.Builder
	dropping := false
	z := html.NewTokenizer(strings.NewReader(bodyHTML))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			if z.Err() == io.EOF {
				return b.String()
			}
			// The tokenizer gave up; keep nothing rather than guess.
			return ""
		}
		raw := z.Raw()
		switch tt {
		case html.StartTagToken:
			if tag, hasAttr := z.TagName(); string(tag) == "a" {
				dropping = false
				for hasAttr {
					var k, v []byte
					k, v, hasAttr = z.TagAttr()
					if string(k) != "href" {
						continue
					}
					if ref, ok := issueRef(string(v)); ok && drop(ref) {
						dropping = true
					}
				}
				if dropping {
					continue
				}
			}
		case html.EndTagToken:
			if tag, _ := z.TagName(); string(tag) == "a" && dropping {
				dropping = false
				continue
			}
		}
		b.Write(raw)
	}
}

// issueRef is the issue an issueURL links to.
func issueRef(href string) (github.IssueRef, bool) {
	m := issueURL.FindStringSubmatch(href)
	if m == nil {
		return github.IssueRef{}, false
	}
	n, err := strconv.ParseInt(m[3], 10, 32)
	if err != nil || n <= 0 {
		return github.IssueRef{}, false
	}
	return github.IssueRef{Org: m[1], Repo: m[2], Number: int32(n)}, true
}

// publicIssues are the issues of refs in public repositories only, sorted
// and once each, named by the repository GitHub answers for: a link made
// before a repository was renamed still names the post or work item it
// means. public reports whether an issue, as linked, is one of them.
// The app can see private repositories its installations include, and
// GitHub links references to their issues too; nothing about private work
// is stored. A repository GitHub didn't return isn't public.
func (s *Syncer) publicIssues(ctx context.Context, src *v1.FeedbackSource, refs []github.IssueRef) (issues []github.IssueRef, public func(github.IssueRef) bool, err error) {
	// now is each public repository's current name, by the name linked.
	now := map[string]github.RepositoryRef{}
	public = func(r github.IssueRef) bool { _, ok := now[strings.ToLower(r.Org+"/"+r.Repo)]; return ok }
	if len(refs) == 0 {
		return nil, public, nil
	}
	var repos []github.RepositoryRef
	have := map[string]bool{}
	for _, r := range refs {
		k := strings.ToLower(r.Org + "/" + r.Repo)
		if !have[k] {
			have[k] = true
			repos = append(repos, github.RepositoryRef{Org: r.Org, Repo: r.Repo})
		}
	}
	got, err := s.GitHub.Repositories(ctx, src.Spec.GitHub.InstallationID, repos)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the visibility of referenced repositories: %w", err)
	}
	for i, r := range repos {
		if i < len(got) && got[i] != nil && got[i].Visibility == "public" {
			now[strings.ToLower(r.Org+"/"+r.Repo)] = got[i].Ref
		}
	}
	for _, r := range refs {
		if to, ok := now[strings.ToLower(r.Org+"/"+r.Repo)]; ok {
			issues = append(issues, github.IssueRef{Org: to.Org, Repo: to.Repo, Number: r.Number})
		}
	}
	slices.SortFunc(issues, func(a, b github.IssueRef) int { return strings.Compare(issueRefName(a), issueRefName(b)) })
	issues = slices.CompactFunc(issues, func(a, b github.IssueRef) bool { return issueRefName(a) == issueRefName(b) })
	return issues, public, nil
}

// SweepChangelog syncs the source's changelog entries. It lists the
// discussions in the changelog category and re-reads each one whose entry
// is missing, synced from an older read, or has another 👍 count (reactions
// don't change a discussion's updatedAt); a full sweep re-reads every one,
// so posts created since an entry was synced are linked. Each entry whose
// discussion the listing didn't return is re-read on its own, and deleted
// if it is gone or was moved out of the category. Entries from a
// repository the source no longer names are deleted. It returns how many
// entries the source has. Failures of single entries are returned as an
// *ItemsFailedError once it has finished; a rate limit stops it where it
// is.
func (r *SourceReconciler) SweepChangelog(ctx context.Context, src *v1.FeedbackSource, full bool) (int, error) {
	gh := src.Spec.GitHub
	s := r.Syncer
	count := func(res Result) { syncedChangelogEntries.WithLabelValues(src.Name, string(res)).Inc() }

	var list v1.ChangelogEntryList
	owned, err := listOwned(ctx, s, &list, func() []*v1.ChangelogEntry {
		out := make([]*v1.ChangelogEntry, len(list.Items))
		for i := range list.Items {
			out[i] = &list.Items[i]
		}
		return out
	}, gh.Org)
	if err != nil {
		return 0, fmt.Errorf("listing changelog entries: %w", err)
	}
	byName := make(map[string]*v1.ChangelogEntry, len(owned))
	for _, e := range owned {
		byName[e.Name] = e
	}

	var listed []github.DiscussionSummary
	if cl := gh.Changelog; cl != nil && cl.Repository != "" {
		cat, err := s.GitHub.DiscussionCategory(ctx, gh.InstallationID, gh.Org, cl.Repository, cl.DiscussionCategory)
		switch {
		case errors.Is(err, github.ErrNotFound):
			// Each entry's discussion is read on its own below.
		case err != nil:
			return 0, err
		case cat.Visibility == "public":
			listed = cat.Discussions
		}
	}

	var itemErrs []error
	kept, seen := 0, map[string]bool{}
	// discussions are the entries of discussions that exist after the
	// sweep, which Updates of the changelog file can link.
	discussions := map[string]bool{}
	isKept := func(res Result) bool { return res == Created || res == Updated || res == Unchanged }
	tally := func(res Result, err error) error {
		if _, ok := errors.AsType[*github.RateLimitError](err); ok {
			count("failed")
			return err
		}
		if err != nil {
			count("failed")
			itemErrs = append(itemErrs, err)
			return nil
		}
		count(res)
		if isKept(res) {
			kept++
		}
		return nil
	}
	for _, d := range listed {
		name := v1.ChangelogEntryName(gh.Org, gh.Changelog.Repository, d.Number)
		seen[name] = true
		if e := byName[name]; !full && e != nil && e.DeletionTimestamp == nil && upToDate(e, d) {
			count(Unchanged)
			kept++
			discussions[name] = true
			continue
		}
		res, err := s.SyncChangelogEntry(ctx, src, d.Number)
		if err == nil && isKept(res) {
			discussions[name] = true
		}
		if err := tally(res, err); err != nil {
			return kept, err
		}
	}
	for _, e := range owned {
		if seen[e.Name] || e.DeletionTimestamp != nil {
			continue
		}
		_, repo, number, ok := splitName(e.Name)
		if !ok {
			continue
		}
		var res Result
		var err error
		if gh.Changelog == nil || gh.Changelog.Repository == "" || !strings.EqualFold(repo, gh.Changelog.Repository) {
			res, err = s.removeChangelogEntry(ctx, e.Name, "the source no longer syncs a changelog from its repository")
		} else {
			res, err = s.SyncChangelogEntry(ctx, src, number)
		}
		if err == nil && isKept(res) {
			discussions[e.Name] = true
		}
		if err := tally(res, err); err != nil {
			return kept, err
		}
	}
	if err := r.sweepChangelogFile(ctx, src, owned, discussions, full, tally); err != nil {
		return kept, err
	}
	if len(itemErrs) > 0 {
		return kept, &ItemsFailedError{Err: fmt.Errorf("changelog entries: %w", errors.Join(itemErrs...))}
	}
	return kept, nil
}

// upToDate reports whether an entry was synced from a read at least as new
// as a listed discussion, with its 👍 count.
func upToDate(e *v1.ChangelogEntry, d github.DiscussionSummary) bool {
	gh := e.Status.GitHub
	return gh != nil && gh.UpdatedAt != nil &&
		!d.UpdatedAt.UTC().Truncate(time.Second).After(gh.UpdatedAt.Time) &&
		int(e.Status.Reactions.ThumbsUp) == d.ThumbsUp
}

// removeChangelogEntry deletes a changelog entry holding its lock.
func (s *Syncer) removeChangelogEntry(ctx context.Context, name, why string) (Result, error) {
	defer s.lock(changelogKind.lock + name)()
	return removeMirror(ctx, s, changelogKind, name, why)
}
