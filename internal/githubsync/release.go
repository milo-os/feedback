package githubsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

var syncedReleases = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "feedback_sync_releases_total",
	Help: "Releases synced from GitHub milestones, by source and result (created, updated, unchanged, deleted, skipped, failed).",
}, []string{"source", "result"})

func init() {
	metrics.Registry.MustRegister(syncedReleases)
}

// SyncRelease re-reads one milestone of the source's milestones repository
// and makes its release match it: creates the release, applies changes to
// it, or deletes it when the milestone is gone or its repository isn't
// public. A source with no milestones repository has no releases to sync.
func (s *Syncer) SyncRelease(ctx context.Context, src *v1.FeedbackSource, number int32) (Result, error) {
	ms := src.Spec.GitHub.Milestones
	if ms == nil {
		return Skipped, nil
	}
	defer s.lock(releaseKind.lock + v1.ReleaseName(src.Spec.GitHub.Org, ms.Repository, number))()
	return s.syncRelease(ctx, src, number)
}

// syncRelease is SyncRelease with the release's lock held.
func (s *Syncer) syncRelease(ctx context.Context, src *v1.FeedbackSource, number int32) (Result, error) {
	gh := src.Spec.GitHub
	repo := gh.Milestones.Repository
	name := v1.ReleaseName(gh.Org, repo, number)
	m, err := s.GitHub.Milestone(ctx, gh.InstallationID, gh.Org, repo, number)
	if errors.Is(err, github.ErrNotFound) {
		return removeMirror(ctx, s, releaseKind, name, "the milestone no longer exists or can't be seen")
	}
	if err != nil {
		return "", fmt.Errorf("reading milestone %d of %s/%s: %w", number, gh.Org, repo, err)
	}
	return s.writeRelease(ctx, src, m, true)
}

// syncListedRelease syncs a release from a listing of the repository's
// milestones. It never creates a release: SyncRelease reads a new one's
// milestone first.
func (s *Syncer) syncListedRelease(ctx context.Context, src *v1.FeedbackSource, m *github.Milestone) (Result, error) {
	defer s.lock(releaseKind.lock + v1.ReleaseName(m.Org, m.Repo, m.Number))()
	return s.writeRelease(ctx, src, m, false)
}

// writeRelease writes the release for a milestone read from GitHub. fresh
// says it was read directly. The caller holds the release's lock.
func (s *Syncer) writeRelease(ctx context.Context, src *v1.FeedbackSource, m *github.Milestone, fresh bool) (Result, error) {
	w, err := s.desiredRelease(ctx, src, m)
	if err != nil {
		return "", err
	}
	return writeMirror(ctx, s, releaseKind, w, fresh, func() (Result, error) {
		return s.syncRelease(ctx, src, m.Number)
	})
}

// desiredRelease maps a milestone to its release. Its posts are those of the
// milestone's issues that have posts now.
func (s *Syncer) desiredRelease(ctx context.Context, src *v1.FeedbackSource, m *github.Milestone) (mirrorWrite, error) {
	gh := src.Spec.GitHub
	w := mirrorWrite{name: v1.ReleaseName(gh.Org, gh.Milestones.Repository, m.Number), updatedAt: m.UpdatedAt}
	switch {
	case !strings.EqualFold(m.Org, gh.Org) || !strings.EqualFold(m.Repo, gh.Milestones.Repository):
		w.why = fmt.Sprintf("the milestone is in %s/%s, not the source's milestones repository", m.Org, m.Repo)
		return w, nil
	case m.Visibility != "public":
		w.why = "the milestones repository is not public"
		return w, nil
	}
	var posts []string
	for _, n := range m.Issues {
		name := v1.PostName(m.Org, m.Repo, n)
		ok, err := s.existingPost(ctx, name)
		if err != nil {
			return w, err
		}
		if ok {
			posts = append(posts, name)
		}
	}
	slices.Sort(posts)
	posts = slices.Compact(posts)
	codename, version := ParseReleaseTitle(m.Title)
	st := v1.ReleaseStatus{
		Title:           m.Title,
		Codename:        codename,
		Version:         version,
		Shipped:         m.State == "closed",
		DescriptionHTML: SanitizeHTML(RenderMarkdown(m.Description)),
		Posts:           posts,
		GitHub:          &v1.GitHubLink{URL: m.URL, Number: m.Number, UpdatedAt: syncedTime(m.UpdatedAt)},
	}
	if !m.DueOn.IsZero() {
		st.DueOn = m.DueOn.UTC().Format("2006-01-02")
	}
	w.keep, w.status = true, st
	w.labels = map[string]string{v1.LabelOrg: strings.ToLower(gh.Org), v1.SearchTenantLabel: v1.SearchTenantRoot}
	return w, nil
}

var (
	// quotedCodename is a codename in quotes at the end of a title, after a
	// dash, as in `October 2026 - "Hedy"`. A quoted word anywhere else, as
	// in `Fix "foo" bugs`, isn't one.
	quotedCodename = regexp.MustCompile(`(?:^|\s)[-–—]\s*["“”]([^"“”]+)["“”]$`)
	// versionNumber is a version number: "2", "2.0", "v2.0.1".
	versionNumber = regexp.MustCompile(`^v?[0-9]+(\.[0-9]+)*$`)
	// trailingVersion is a version at the end of a title, as in
	// "Datum Cloud 1.0", or before a quoted word there, as in
	// `Datum Cloud 1.0 "beta"`.
	trailingVersion = regexp.MustCompile(`(?:^|\s)v?([0-9]+(?:\.[0-9]+)+)(?:\s+["“”][^"“”]*["“”])?$`)
)

// ParseReleaseTitle reads a release's codename and version from its
// milestone's title:
//
//   - `October 2026 - "Hedy"`: the quoted name after a dash, at the end, is
//     the codename, and there is no version;
//   - "Hedy: 2.0": the codename, then a version number;
//   - "Datum Cloud 1.0": a version at the end, or before a quoted word
//     there, and no codename.
//
// Anything else has neither: clients show the title.
func ParseReleaseTitle(title string) (codename, version string) {
	title = strings.TrimSpace(title)
	if m := quotedCodename.FindStringSubmatch(title); m != nil {
		return strings.TrimSpace(m[1]), ""
	}
	if name, ver, ok := strings.Cut(title, ":"); ok && strings.TrimSpace(name) != "" && versionNumber.MatchString(strings.TrimSpace(ver)) {
		return strings.TrimSpace(name), strings.TrimSpace(ver)
	}
	if m := trailingVersion.FindStringSubmatch(title); m != nil {
		return "", m[1]
	}
	return "", ""
}

// markdown renders GitHub-flavoured markdown. Raw HTML in it is dropped, as
// goldmark does unless told otherwise.
var markdown = goldmark.New(goldmark.WithExtensions(extension.GFM))

// RenderMarkdown renders a milestone description, which GitHub doesn't
// render, to HTML for SanitizeHTML. Raw HTML in it is left out.
func RenderMarkdown(md string) string {
	if strings.TrimSpace(md) == "" {
		return ""
	}
	var b bytes.Buffer
	if err := markdown.Convert([]byte(md), &b); err != nil {
		return ""
	}
	return b.String()
}

// SweepReleases syncs a release for every milestone in the source's
// milestones repository, and re-reads the milestone of each of its releases
// the listing didn't return, deleting those that are gone. Releases from a
// repository the source no longer names are deleted. It returns how many
// releases the source has. Failures of single releases are returned as an
// *ItemsFailedError once it has finished; a rate limit stops it where it
// is.
func (r *SourceReconciler) SweepReleases(ctx context.Context, src *v1.FeedbackSource) (int, error) {
	gh := src.Spec.GitHub
	s := r.Syncer
	count := func(res Result) { syncedReleases.WithLabelValues(src.Name, string(res)).Inc() }

	var list v1.ReleaseList
	owned, err := listOwned(ctx, s, &list, func() []*v1.Release {
		out := make([]*v1.Release, len(list.Items))
		for i := range list.Items {
			out[i] = &list.Items[i]
		}
		return out
	}, gh.Org)
	if err != nil {
		return 0, fmt.Errorf("listing releases: %w", err)
	}

	var milestones []github.Milestone
	// listed is whether GitHub returned the milestones repository the
	// source names.
	listed := false
	if gh.Milestones != nil {
		milestones, err = s.GitHub.Milestones(ctx, gh.InstallationID, gh.Org, gh.Milestones.Repository)
		if errors.Is(err, github.ErrNotFound) {
			// Each release's milestone is read on its own below.
			milestones, err = nil, nil
		} else if err == nil {
			listed = true
		}
		if err != nil {
			return 0, err
		}
	}

	var itemErrs []error
	kept, seen := 0, map[string]bool{}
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
		if res == Created || res == Updated || res == Unchanged {
			kept++
		}
		return nil
	}
	for i := range milestones {
		m := &milestones[i]
		seen[v1.ReleaseName(m.Org, m.Repo, m.Number)] = true
		if err := tally(s.syncListedRelease(ctx, src, m)); err != nil {
			return kept, err
		}
	}
	orphaned := 0
	for _, rel := range owned {
		if seen[rel.Name] || rel.DeletionTimestamp != nil {
			continue
		}
		_, repo, number, ok := splitName(rel.Name)
		if !ok {
			continue
		}
		var res Result
		var err error
		if gh.Milestones == nil || !strings.EqualFold(repo, gh.Milestones.Repository) {
			if !listed {
				// A typo in the repository, or a spec applied without its
				// milestones, would otherwise delete every release, and
				// the cover images set on them with it. They go once the
				// source names a repository GitHub has.
				orphaned++
				continue
			}
			res, err = s.removeRelease(ctx, rel.Name, "the source no longer syncs milestones from its repository")
		} else {
			res, err = s.SyncRelease(ctx, src, number)
		}
		if err := tally(res, err); err != nil {
			return kept, err
		}
	}
	if orphaned > 0 {
		logf.FromContext(ctx).Info("Keeping releases from a repository the source doesn't name, until it names a milestones repository GitHub has", "releases", orphaned)
		kept += orphaned
	}
	if len(itemErrs) > 0 {
		return kept, &ItemsFailedError{Err: fmt.Errorf("releases: %w", errors.Join(itemErrs...))}
	}
	return kept, nil
}

// removeRelease deletes a release holding its lock.
func (s *Syncer) removeRelease(ctx context.Context, name, why string) (Result, error) {
	defer s.lock(releaseKind.lock + name)()
	return removeMirror(ctx, s, releaseKind, name, why)
}
