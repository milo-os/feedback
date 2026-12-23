package githubsync

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// testChangelog is a Mintlify changelog page, with ORG for the source's org.
const testChangelog = `---
title: "Changelog"
rss: true
---

Each entry links to our [roadmap](/platform/roadmap).

<Update label="December 11, 2026" description="Deliver" tags={["Fix"]}>
  ## Record sets follow a move

  Fixes [the move](https://github.com/ORG/roadmap/issues/1). See [DNS](/domain-dns/dns).

  {/* A note for docs writers. */}
  - **One:** two

  Details: [Follow moves](https://github.com/ORG/roadmap/pull/7) (#7)
</Update>

<Update
  label="December 3, 2026"
  description="Networking"
  tags={["New", "Early access"]}
>
  IPv4 for NLBs, under no heading.
</Update>

<Update label="October 13, 2026" description="CLI" tags={["New"]}>
  ## datumctl v0.22.0

  First announced in [our discussions](https://github.com/orgs/ORG/discussions/1).
</Update>

<Update label="Someday" description="Undated">
  ## No date
</Update>

<Update label="December 1, 2026">
  ## Never closed
`

func TestParseChangelog(t *testing.T) {
	got, skipped := ParseChangelog(testChangelog)
	if len(got) != 3 {
		t.Fatalf("ParseChangelog() = %d updates, want 3: %+v", len(got), got)
	}
	if len(skipped) != 2 || !strings.Contains(skipped[0].Error(), `"Someday"`) || !strings.Contains(skipped[1].Error(), "no </Update>") {
		t.Errorf("skipped = %v, want the undated and unclosed blocks", skipped)
	}
	lines := strings.Split(testChangelog, "\n")
	lineOf := func(prefix string) int {
		return slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix) }) + 1
	}

	first := got[0]
	if first.Line != lineOf(`<Update label="December 11`) || first.Title != "Record sets follow a move" ||
		!first.Published.Equal(time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)) ||
		first.Description != "Deliver" || !slices.Equal(first.Tags, []string{"Fix"}) {
		t.Errorf("first = %+v", first)
	}
	if strings.Contains(first.Body, "##") || strings.Contains(first.Body, "docs writers") || !strings.HasPrefix(first.Body, "Fixes [the move]") ||
		!strings.Contains(first.Body, "\n- **One:** two") {
		t.Errorf("first body = %q: want it dedented, without its heading or comment", first.Body)
	}
	// A tag over several lines, and no heading: the description titles it.
	second := got[1]
	if want := slices.Index(lines, "<Update") + 1; second.Line != want {
		t.Errorf("second starts on line %d, want %d", second.Line, want)
	}
	if second.Title != "Networking" || !slices.Equal(second.Tags, []string{"New", "Early access"}) || second.Body != "IPv4 for NLBs, under no heading." {
		t.Errorf("second = %+v", second)
	}
}

func TestChangelogLinks(t *testing.T) {
	body := RenderChangelogMarkdown("See [DNS](/domain-dns/dns), [a page](https://example.com/x), [top](#top) and ![logo](/logo.png).\n\n"+
		"[#7](https://github.com/acme/roadmap/pull/7), [again](https://github.com/acme/roadmap/pull/7#discussion_r1), [#8](https://github.com/acme/other/pull/8/files), "+
		"[an issue](https://github.com/acme/roadmap/issues/9)", "https://docs.example.com/docs")
	for _, want := range []string{`href="https://docs.example.com/docs/domain-dns/dns"`, `href="https://example.com/x"`, `href="#top"`, `src="https://docs.example.com/docs/logo.png"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body %s doesn't have %s", body, want)
		}
	}
	if got := PullRefs(body); !slices.Equal(got, []github.PullRequestRef{{Org: "acme", Repo: "roadmap", Number: 7}, {Org: "acme", Repo: "other", Number: 8}}) {
		t.Errorf("PullRefs() = %v", got)
	}
	if got := RenderChangelogMarkdown("[DNS](/domain-dns/dns)", ""); !strings.Contains(got, `href="/domain-dns/dns"`) {
		t.Errorf("without a site URL: %s", got)
	}

	for _, c := range []struct {
		href string
		want int32
	}{
		{"https://github.com/orgs/acme/discussions/310", 310},
		{"https://github.com/orgs/Acme/discussions/310#discussioncomment-1", 310},
		{"https://github.com/acme/datum/discussions/12", 12},
		{"https://github.com/acme/other/discussions/12", 0},
		{"https://github.com/orgs/elsewhere/discussions/310", 0},
		{"https://github.com/acme/datum/issues/12", 0},
	} {
		if got := linkedDiscussion(`<p><a href="`+c.href+`">x</a></p>`, "acme", "datum"); got != c.want {
			t.Errorf("linkedDiscussion(%s) = %d, want %d", c.href, got, c.want)
		}
	}
}

func TestChangelogFileEntryName(t *testing.T) {
	day := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	if got := v1.ChangelogFileEntryName("Datum-Cloud", "docs", day, "Public IPv4 for NLBs (v0.45.0)!"); got != "datum-cloud.docs.2026-12-03-public-ipv4-for-nlbs-v0-45-0" {
		t.Errorf("name = %s", got)
	}
	long := v1.ChangelogFileEntryName("acme", "docs", day, strings.Repeat("word ", 100))
	if len(long) > 253 || strings.HasSuffix(long, "-") {
		t.Errorf("long name = %s (%d)", long, len(long))
	}
	if got := v1.ChangelogFileEntryName("acme", "docs", day, "!!"); got != "acme.docs.2026-12-03-entry" {
		t.Errorf("name of an empty slug = %s", got)
	}
	// Never taken for a discussion's entry.
	for _, title := range []string{"42", "Release 7"} {
		if _, _, _, ok := splitName(v1.ChangelogFileEntryName("acme", "docs", day, title)); ok {
			t.Errorf("%q makes a name splitName parses", title)
		}
	}
}

// TestChangelogLinksToRenamedRepository: an entry that links an issue by its
// repository's old name links the post and work item it has now, and once
// when it links both names. The link itself still works, so it stays.
func TestChangelogLinksToRenamedRepository(t *testing.T) {
	ctx := context.Background()
	c := milo(t)
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	org := src.Spec.GitHub.Org
	gh.repoMoves = map[string]github.RepositoryRef{repoKey(org, "dns-operator"): {Org: org, Repo: "dns"}}
	gh.repoVisibility[repoKey(org, "dns")] = "public"
	createPost(t, c, v1.PostName(org, "dns", 414))
	old, now := "https://github.com/"+org+"/dns-operator/issues/414", "https://github.com/"+org+"/dns/issues/414"

	d := testDiscussion(src, 1)
	d.BodyHTML = `<p><a href="` + old + `">old</a> <a href="` + now + `">new</a></p>`
	gh.putDiscussion(d)
	src.Spec.GitHub.Changelog.File = &v1.ChangelogFile{Repository: "docs", Path: "changelog.mdx"}
	gh.files[strings.ToLower(org+"/docs/changelog.mdx")] = &github.File{Org: org, Repo: "docs", Path: "changelog.mdx", Visibility: "public", Branch: "main", CommittedAt: mirrorTime,
		Text: "<Update label=\"November 10, 2026\">\n  ## Private DNS\n\n  Details: [old](" + old + ")\n</Update>\n"}
	r := &SourceReconciler{Client: c, Syncer: newSyncer(c, gh)}
	if _, err := r.SweepChangelog(ctx, src, false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{v1.ChangelogEntryName(org, "datum", 1), v1.ChangelogFileEntryName(org, "docs", time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), "Private DNS")} {
		st := getEntry(t, c, name).Status
		if !slices.Equal(st.Posts, []string{v1.PostName(org, "dns", 414)}) || !slices.Equal(st.IssueRefs, []string{strings.ToLower(org) + "/dns#414"}) {
			t.Errorf("%s: posts %v, refs %v", name, st.Posts, st.IssueRefs)
		}
		if !strings.Contains(st.BodyHTML, old) {
			t.Errorf("%s: the link by the old name was dropped: %s", name, st.BodyHTML)
		}
	}
}

func TestChangelogFileSweep(t *testing.T) {
	ctx := context.Background()
	c := milo(t)
	gh := newFakeGitHub()
	src := mirrorSource(t, c)
	org := src.Spec.GitHub.Org
	src.Spec.GitHub.Changelog.File = &v1.ChangelogFile{Repository: "docs", Path: "changelog.mdx", SiteURL: "https://docs.example.com"}
	r := &SourceReconciler{Client: c, Syncer: newSyncer(c, gh)}
	fileKey := strings.ToLower(org + "/docs/changelog.mdx")
	text := strings.ReplaceAll(testChangelog, "ORG", org)
	put := func(text string, at time.Time) {
		gh.mu.Lock()
		defer gh.mu.Unlock()
		gh.files[fileKey] = &github.File{Org: org, Repo: "docs", Path: "changelog.mdx", Visibility: "public", Branch: "main", Text: text, OID: at.String(), CommittedAt: at}
	}
	put(text, mirrorTime)
	gh.repoVisibility[repoKey(org, "roadmap")] = "public"
	gh.repoVisibility[repoKey(org, "secret")] = "private"
	gh.closing[key(org, "roadmap", 7)] = []github.IssueRef{{Org: org, Repo: "roadmap", Number: 2}, {Org: org, Repo: "secret", Number: 3}}
	createPost(t, c, v1.PostName(org, "roadmap", 1))
	createPost(t, c, v1.PostName(org, "roadmap", 2))
	gh.putDiscussion(testDiscussion(src, 1))
	moves := v1.ChangelogFileEntryName(org, "docs", time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), "Record sets follow a move")
	ipv4 := v1.ChangelogFileEntryName(org, "docs", time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), "Networking")
	cli := v1.ChangelogFileEntryName(org, "docs", time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC), "datumctl v0.22.0")
	closingReads := func() int {
		gh.mu.Lock()
		defer gh.mu.Unlock()
		return len(gh.closingReads)
	}

	// The discussion's entry, and two from the file: the third links the
	// discussion, so it is that discussion's entry.
	n, err := r.SweepChangelog(ctx, src, false)
	if err != nil || n != 3 {
		t.Fatalf("SweepChangelog() = %d, %v; want 3 entries", n, err)
	}
	wantNo(t, c, &v1.ChangelogEntry{}, cli)
	got := getEntry(t, c, moves)
	line := slices.IndexFunc(strings.Split(text, "\n"), func(l string) bool { return strings.HasPrefix(l, `<Update label="December 11`) }) + 1
	if got.Status.Title != "Record sets follow a move" || !got.Status.PublishedAt.Time.Equal(time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("title %q, published %v", got.Status.Title, got.Status.PublishedAt)
	}
	// roadmap#1 is linked; roadmap#2 is what pull request #7 closes; the
	// private secret#3 is no reference at all.
	if !slices.Equal(got.Status.Posts, []string{v1.PostName(org, "roadmap", 1), v1.PostName(org, "roadmap", 2)}) ||
		!slices.Equal(got.Status.IssueRefs, []string{strings.ToLower(org) + "/roadmap#1", strings.ToLower(org) + "/roadmap#2"}) {
		t.Errorf("posts %v, refs %v", got.Status.Posts, got.Status.IssueRefs)
	}
	if !slices.Equal(got.Status.Categories, []string{"deliver"}) || got.Labels[v1.CategoryLabelPrefix+"deliver"] != "" || got.Labels[v1.LabelOrg] != strings.ToLower(org) || got.Labels[v1.SearchTenantLabel] != "platform" {
		t.Errorf("categories %v, labels %v", got.Status.Categories, got.Labels)
	}
	if b := got.Status.BodyHTML; !strings.Contains(b, `href="https://docs.example.com/domain-dns/dns"`) || strings.Contains(b, "Record sets") || strings.Contains(b, "docs writers") {
		t.Errorf("body = %s", b)
	}
	wantLink := "https://github.com/" + org + "/docs/blob/main/changelog.mdx#L" + strconv.Itoa(line)
	if gl := got.Status.GitHub; gl == nil || gl.URL != wantLink || gl.Number != 0 || gl.UpdatedAt == nil || !gl.UpdatedAt.Time.Equal(mirrorTime) {
		t.Errorf("github = %+v, want %s at %v", gl, wantLink, mirrorTime)
	}
	if e := getEntry(t, c, ipv4); e.Status.Title != "Networking" || len(e.Status.Posts) != 0 {
		t.Errorf("second entry = %+v", e.Status)
	}
	if closingReads() != 1 {
		t.Errorf("ClosingIssues calls = %d, want 1", closingReads())
	}

	// The same commit: nothing is read but the file.
	if n, err := r.SweepChangelog(ctx, src, false); err != nil || n != 3 {
		t.Fatalf("SweepChangelog() again = %d, %v", n, err)
	}
	if closingReads() != 1 {
		t.Errorf("ClosingIssues calls = %d after an unchanged sweep, want 1", closingReads())
	}
	// A full sweep reads everything again, so new posts are linked.
	if _, err := r.SweepChangelog(ctx, src, true); err != nil {
		t.Fatal(err)
	}
	if closingReads() != 2 {
		t.Errorf("ClosingIssues calls = %d after a full sweep, want 2", closingReads())
	}

	// A block removed in a later commit: its entry goes.
	later := mirrorTime.Add(time.Hour)
	start := strings.Index(text, "<Update\n")
	end := start + strings.Index(text[start:], "</Update>") + len("</Update>")
	text = text[:start] + text[end:]
	put(text, later)
	if n, err := r.SweepChangelog(ctx, src, false); err != nil || n != 2 {
		t.Fatalf("SweepChangelog() after a removal = %d, %v", n, err)
	}
	wantNo(t, c, &v1.ChangelogEntry{}, ipv4)
	if gl := getEntry(t, c, moves).Status.GitHub; gl.UpdatedAt == nil || !gl.UpdatedAt.Time.Equal(later) {
		t.Errorf("updatedAt = %v, want the new commit's", gl.UpdatedAt)
	}

	// The discussion leaves the category: the block that linked it gets
	// an entry of its own.
	gh.deleteDiscussion(testDiscussion(src, 1))
	if n, err := r.SweepChangelog(ctx, src, false); err != nil || n != 2 {
		t.Fatalf("SweepChangelog() without the discussion = %d, %v", n, err)
	}
	getEntry(t, c, cli)

	// A file that can't be read fails the sweep's items and keeps the
	// entries; one that is gone, or no longer named, removes them.
	gh.fail[fileKey] = errors.New("GitHub is down")
	if _, err := r.SweepChangelog(ctx, src, false); !errors.As(err, new(*ItemsFailedError)) {
		t.Errorf("SweepChangelog() with the file failing = %v, want ItemsFailedError", err)
	}
	getEntry(t, c, moves)
	delete(gh.fail, fileKey)
	src.Spec.GitHub.Changelog.File = nil
	if n, err := r.SweepChangelog(ctx, src, false); err != nil || n != 0 {
		t.Fatalf("SweepChangelog() with no file = %d, %v", n, err)
	}
	wantNo(t, c, &v1.ChangelogEntry{}, moves)
	wantNo(t, c, &v1.ChangelogEntry{}, cli)

	src.Spec.GitHub.Changelog.File = &v1.ChangelogFile{Repository: "docs", Path: "changelog.mdx"}
	if _, err := r.SweepChangelog(ctx, src, false); err != nil {
		t.Fatal(err)
	}
	getEntry(t, c, moves)
	gh.mu.Lock()
	gh.files[fileKey].Visibility = "private"
	gh.mu.Unlock()
	if n, err := r.SweepChangelog(ctx, src, false); err != nil || n != 0 {
		t.Fatalf("SweepChangelog() with a private file = %d, %v", n, err)
	}
	wantNo(t, c, &v1.ChangelogEntry{}, moves)
}
