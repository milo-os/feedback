// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

const (
	wildcard = "datum-cloud.enhancements.913"
	bareMet  = "datum-cloud.enhancements.912"
	probes   = "datum-cloud.enhancements.803"
)

func roadmap() *fakeAPI {
	return newFake(
		post(wildcard, "Wildcard hostnames on ALBs", v1.PostStateInProgress, 12, 3),
		post(bareMet, "Bare Metal Infrastructure service", v1.PostStatePlanning, 40, 9),
		post(probes, "Instance health & readiness probes", v1.PostStateNone, 12, 1),
	)
}

func TestCommandTree(t *testing.T) {
	root := newRootCommand(os.Stdout, func() (api, error) { return roadmap(), nil }, &terminal{})
	if root.Name() != pluginName || pluginManifest().Name != pluginName {
		t.Errorf("root command %q and manifest %q must both be %q", root.Name(), pluginManifest().Name, pluginName)
	}
	for path, flags := range map[string][]string{
		"search":             {"limit"},
		"list":               {"status", "category", "stage", "github-org", "sort", "all", "limit"},
		"show":               nil,
		"vote":               nil,
		"unvote":             nil,
		"follow":             nil,
		"unfollow":           nil,
		"submit":             {"title", "body", "body-file", "kind", "attach", "yes"},
		"mine":               nil,
		"security report":    {"title", "body", "body-file", "affected", "steps", "steps-file", "impact", "credit-name", "credit-url", "attach", "yes"},
		"security list":      nil,
		"security show":      nil,
		"staff user":         nil,
		"staff organization": nil,
	} {
		cmd, _, err := root.Find(strings.Fields(path))
		if err != nil || cmd.CommandPath() != pluginName+" "+path {
			t.Errorf("no command %q: %v", path, err)
			continue
		}
		for _, f := range append(flags, "org", "project", "output") {
			if cmd.Flag(f) == nil {
				t.Errorf("%s has no --%s", path, f)
			}
		}
		if cmd.Long == "" || cmd.Example == "" {
			t.Errorf("%s needs help text and an example", path)
		}
	}
}

func TestList(t *testing.T) {
	f := roadmap()
	f.votes[probes] = true
	r := run(t, f, nil, "list")
	if r.err != nil {
		t.Fatal(r.err)
	}
	// Most votes first; equal votes by name. Shipped and closed posts are
	// left out by the selector.
	wantOut(t, r.out, "NAME", "VOTED", bareMet, "40", probes, "yes", wildcard, "12")
	if f.selectors[0] != "feedback.miloapis.com/status notin (shipped,closed)" {
		t.Errorf("selector = %q", f.selectors[0])
	}

	r = run(t, f, nil, "list", "--status", "in-progress", "--category", "Deliver", "--stage", "picked-up", "--github-org", "datum-cloud", "--sort", "changed", "--limit", "2")
	if r.err != nil {
		t.Fatal(r.err)
	}
	if want := "feedback.miloapis.com/status=in-progress,feedback.miloapis.com/stage=picked-up,category.feedback.miloapis.com/deliver,feedback.miloapis.com/org=datum-cloud"; f.selectors[1] != want {
		t.Errorf("selector = %q, want %q", f.selectors[1], want)
	}
	wantOut(t, r.out, probes, wildcard, "Showing 2 of 3 posts")
	if strings.Contains(r.out, bareMet) {
		t.Errorf("--limit 2 printed a third post:\n%s", r.out)
	}

	if r = run(t, f, nil, "list", "--all"); f.selectors[2] != "" {
		t.Errorf("--all selector = %q, want none", f.selectors[2])
	}

	var got postList
	r = run(t, f, nil, "list", "--sort", "trending", "-o", "json")
	if err := json.Unmarshal([]byte(r.out), &got); err != nil || got.Total != 3 || len(got.Posts) != 3 || !got.Posts[2].Voted && !got.Posts[1].Voted {
		t.Errorf("json = %+v, %v", got, err)
	}

	for _, bad := range [][]string{
		{"--status", "wat"}, {"--stage", "wat"}, {"--sort", "wat"}, {"--limit", "-1"}, {"-o", "xml"},
		// A selector can't be smuggled in through a filter.
		{"--category", "build,feedback.miloapis.com/org=x"}, {"--github-org", "a b"},
	} {
		if r := run(t, f, nil, append([]string{"list"}, bad...)...); !r.usage() {
			t.Errorf("list %v = %v, want a usage error", bad, r.err)
		}
	}
}

func TestSearch(t *testing.T) {
	f := roadmap()
	// A post deleted or hidden since it was indexed is left out.
	f.searchHits = []string{wildcard, "datum-cloud.gone.1", bareMet}
	r := run(t, f, nil, "search", "wildcard", "hostnames", "--limit", "3")
	if r.err != nil {
		t.Fatal(r.err)
	}
	wantOut(t, r.out, wildcard, "Wildcard hostnames on ALBs", bareMet)
	if strings.Contains(r.out, "gone") || f.queries[0] != "wildcard hostnames" {
		t.Errorf("queries %v, output:\n%s", f.queries, r.out)
	}

	f.searchHits = nil
	if r = run(t, f, nil, "search", "nothing"); r.err != nil || !strings.Contains(r.out, `No posts match "nothing"`) {
		t.Errorf("no hits: %q, %v", r.out, r.err)
	}
	if r = run(t, f, nil, "search", "x", "--limit", "51"); !r.usage() {
		t.Errorf("--limit 51 = %v, want a usage error", r.err)
	}
}

func TestShow(t *testing.T) {
	f := roadmap()
	p := &f.posts[0]
	p.Status.Summary, p.Status.Categories = "Serve *.example.com from one load balancer.", []string{"deliver"}
	p.Status.Votes.Datum, p.Status.Votes.GitHub = 9, 4
	p.Status.Delivery.Work = &v1.DeliveryWork{Done: 1, Total: 2, Items: []v1.WorkItem{
		{Kind: "issue", Ref: "datum-cloud/dns#414", Title: "Wildcard records", State: "closed", Status: v1.PostStateShipped},
		{Kind: "pullRequest", Ref: "datum-cloud/dns#500", Title: "Serve them", State: "open"},
	}}
	f.follows[wildcard] = true
	for _, arg := range []string{wildcard, "datum-cloud/enhancements#913", "https://github.com/Datum-Cloud/enhancements/issues/913#issuecomment-1"} {
		r := run(t, f, nil, "show", arg)
		if r.err != nil {
			t.Fatalf("show %s: %v", arg, r.err)
		}
		wantOut(t, r.out, "Wildcard hostnames on ALBs", wildcard, "in-progress", "12 (9 on Datum, 4 👍 on GitHub)", "deliver", "following",
			"Serve *.example.com", "Delivery", "requested", "Work (1 of 2 done)", "datum-cloud/dns#414", "shipped", "datum-cloud/dns#500", "open")
	}
	if r := run(t, f, nil, "show", "nope.nope.1"); r.err == nil || !strings.Contains(r.err.Error(), "there is no post named nope.nope.1") {
		t.Errorf("show a missing post = %v", r.err)
	}
}

func TestVoteAndFollow(t *testing.T) {
	f := roadmap()
	steps := []struct {
		args   []string
		want   string
		voted  bool
		follow bool
	}{
		{[]string{"vote", wildcard}, "Voted for " + wildcard + ": Wildcard hostnames on ALBs", true, true},
		{[]string{"vote", "datum-cloud/enhancements#913"}, "You've already voted for", true, true},
		{[]string{"unvote", wildcard}, "Removed your vote for", false, true},
		{[]string{"unvote", wildcard}, "You haven't voted for", false, true},
		{[]string{"unfollow", wildcard}, "Stopped following", false, false},
		{[]string{"unfollow", wildcard}, "You don't follow", false, false},
		{[]string{"follow", wildcard}, "Following " + wildcard, false, true},
		{[]string{"follow", wildcard}, "You already follow", false, true},
	}
	for _, s := range steps {
		r := run(t, f, nil, s.args...)
		if r.err != nil || !strings.Contains(r.out, s.want) {
			t.Fatalf("%v = %q, %v; want %q", s.args, r.out, r.err, s.want)
		}
		if f.votes[wildcard] != s.voted || f.follows[wildcard] != s.follow {
			t.Fatalf("after %v: voted %v, following %v", s.args, f.votes[wildcard], f.follows[wildcard])
		}
	}
	// A missing post is said to be missing, and nothing is created for it.
	if r := run(t, f, nil, "vote", "nope.nope.1"); r.err == nil || !strings.Contains(r.err.Error(), "there is no post named") || len(f.votes) != 0 {
		t.Errorf("vote for a missing post = %v, votes %v", r.err, f.votes)
	}
}

func TestSubmit(t *testing.T) {
	dir := t.TempDir()
	logFile, png := filepath.Join(dir, "err.log"), filepath.Join(dir, "shot.png")
	mustWrite(t, logFile, []byte("boom\n"))
	mustWrite(t, png, []byte("\x89PNG\r\n\x1a\n0000"))

	t.Run("nothing similar", func(t *testing.T) {
		f := roadmap()
		r := run(t, f, nil, "submit", "--title", " Region choice ", "--body", "Let me pick.", "--kind", "bug", "--attach", logFile, "--attach", png)
		if r.err != nil {
			t.Fatal(r.err)
		}
		wantOut(t, r.out, "Sent as sub-1", "datumctl feedback mine")
		got := f.submissions[0].Spec
		want := v1.SubmissionSpec{
			Kind: v1.SubmissionKindBug, Title: "Region choice", Body: "Let me pick.",
			Attachments: []v1.AttachmentReference{{UploadRef: "att-1"}, {UploadRef: "att-2"}},
			Context:     v1.SubmissionContext{Client: v1.ClientDatumctl, ClientVersion: "datumctl@v9.9.9, feedback@test", Organization: "acme", Project: "web"},
		}
		if !equalJSON(got, want) {
			t.Errorf("submission = %+v\nwant %+v", got, want)
		}
		if !slices.Equal(f.uploads, []string{"submissions err.log text/plain 5", "submissions shot.png image/png 12"}) {
			t.Errorf("uploads = %v", f.uploads)
		}
		// The keywords of the title and the body are what is searched for.
		if !slices.Equal(f.queries, []string{"region choice pick"}) {
			t.Errorf("queries = %v", f.queries)
		}
	})

	t.Run("at a terminal, a similar post can be voted for instead", func(t *testing.T) {
		f := roadmap()
		f.searchHits = []string{wildcard, bareMet}
		r := run(t, f, typed("7\n1\n"), "submit", "--title", "Wildcard hostnames", "--body", "On bare metal infrastructure.")
		if r.err != nil {
			t.Fatal(r.err)
		}
		wantOut(t, r.notes, "These posts look similar", "1.", wildcard, "12 votes", "2.", bareMet, "Enter a number from 1 to 2")
		wantOut(t, r.out, "Voted for "+wildcard)
		if len(f.submissions) != 0 || !f.votes[wildcard] {
			t.Errorf("submissions %d, votes %v; want none sent and one vote", len(f.submissions), f.votes)
		}
	})

	t.Run("at a terminal, Enter sends it", func(t *testing.T) {
		f := roadmap()
		f.searchHits = []string{wildcard}
		r := run(t, f, typed("\n"), "submit", "--title", "Wildcards", "--body", "Please.", "-o", "json")
		var got submitted
		if err := json.Unmarshal([]byte(r.out), &got); r.err != nil || err != nil || got.Submission != "sub-1" || got.Phase != "PendingReview" {
			t.Errorf("out %q, %v, %v", r.out, r.err, err)
		}
		if len(f.votes) != 0 {
			t.Errorf("votes = %v", f.votes)
		}
	})

	t.Run("with no answer, nothing is sent", func(t *testing.T) {
		f := roadmap()
		f.searchHits = []string{wildcard}
		if r := run(t, f, typed(""), "submit", "--title", "Wildcards", "--body", "Please."); r.err == nil || len(f.submissions) != 0 {
			t.Errorf("err %v, submissions %d", r.err, len(f.submissions))
		}
	})

	t.Run("with no terminal, similar posts stop it unless --yes", func(t *testing.T) {
		f := roadmap()
		f.searchHits = []string{wildcard, bareMet}
		r := run(t, f, nil, "submit", "--title", "Wildcard hostnames on bare metal infrastructure", "--body-file", "-")
		if !r.usage() || len(f.submissions) != 0 {
			t.Fatalf("err %v, submissions %d; want a usage error and nothing sent", r.err, len(f.submissions))
		}
		for _, want := range []string{"2 similar posts already exist", wildcard, bareMet, "datumctl feedback vote <post>", "--yes"} {
			if !strings.Contains(r.err.Error(), want) {
				t.Errorf("error %q doesn't have %q", r.err, want)
			}
		}
		r = run(t, f, nil, "submit", "--title", "Wildcards", "--body-file", "-", "--yes")
		if r.err != nil || len(f.submissions) != 1 || f.submissions[0].Spec.Body != "from stdin" {
			t.Errorf("--yes: %v, %+v", r.err, f.submissions)
		}
		// --yes doesn't search at all.
		if len(f.queries) != 1 {
			t.Errorf("queries = %v, want only the first run's", f.queries)
		}
	})

	// similar is a roadmap whose search finds a closed post, a shipped one
	// and four open ones, in that order of relevance. everything is a draft
	// they are all about.
	const everything = "A closed idea, a shipped idea, bare metal infrastructure, health probes and a fourth open idea."
	similar := func() *fakeAPI {
		f := roadmap()
		f.posts = append(f.posts,
			post("x.y.1", "Closed idea", v1.PostStateClosed, 5, 1),
			post("x.y.2", "Shipped idea", v1.PostStateShipped, 5, 1),
			post("x.y.3", "Fourth open idea", v1.PostStateNone, 0, 1),
		)
		f.searchHits = []string{"x.y.1", "x.y.2", wildcard, bareMet, probes, "x.y.3"}
		return f
	}

	t.Run("closed posts are left out, shipped ones can't be voted for, and three are shown", func(t *testing.T) {
		f := similar()
		r := run(t, f, typed("3\n2\n"), "submit", "--title", "Wildcard hostnames", "--body", everything)
		if r.err != nil {
			t.Fatal(r.err)
		}
		wantOut(t, r.notes, "These posts look similar", "1.", wildcard, "2.", bareMet, "Already shipped", "x.y.2", "Shipped idea", "Enter a number from 1 to 2")
		for _, not := range []string{"x.y.1", probes, "x.y.3", "3."} {
			if strings.Contains(r.notes, not) {
				t.Errorf("notes have %q:\n%s", not, r.notes)
			}
		}
		if len(f.submissions) != 0 || !f.votes[bareMet] || len(f.votes) != 1 {
			t.Errorf("submissions %d, votes %v; want none sent and a vote for the second post", len(f.submissions), f.votes)
		}

		r = run(t, similar(), nil, "submit", "--title", "Wildcard hostnames", "--body", everything)
		if !r.usage() {
			t.Fatalf("err = %v, want a usage error", r.err)
		}
		want := "2 similar posts already exist:\n  " + wildcard + "  Wildcard hostnames on ALBs\n  " + bareMet + "  Bare Metal Infrastructure service\n" +
			"already shipped:\n  x.y.2  Shipped idea\n" +
			"vote for one with `datumctl feedback vote <post>`, or pass --yes to send yours anyway"
		if r.err.Error() != want {
			t.Errorf("error:\n%s\nwant:\n%s", r.err, want)
		}
	})

	t.Run("when only shipped posts are similar, there is nothing to vote for", func(t *testing.T) {
		f := similar()
		f.searchHits = []string{"x.y.1", "x.y.2"}
		r := run(t, f, typed("1\n"), "submit", "--title", "Wildcards", "--body", everything)
		if r.err != nil || len(f.submissions) != 1 || len(f.votes) != 0 {
			t.Errorf("err %v, submissions %d, votes %v; want it sent", r.err, len(f.submissions), f.votes)
		}
		wantOut(t, r.notes, "These look similar and have already shipped", "x.y.2", "Press Enter to send your feedback")
		if strings.Contains(r.notes, "Enter a number") {
			t.Errorf("notes offer a vote:\n%s", r.notes)
		}

		f = similar()
		f.searchHits = []string{"x.y.1", "x.y.2"}
		if r := run(t, f, typed(""), "submit", "--title", "Wildcards", "--body", everything); r.err == nil || len(f.submissions) != 0 {
			t.Errorf("no answer: err %v, submissions %d; want nothing sent", r.err, len(f.submissions))
		}

		f = similar()
		f.searchHits = []string{"x.y.1", "x.y.2"}
		r = run(t, f, nil, "submit", "--title", "Wildcards", "--body", everything)
		if want := "1 similar post has already shipped:\n  x.y.2  Shipped idea\npass --yes to send yours anyway"; !r.usage() || r.err.Error() != want || len(f.submissions) != 0 {
			t.Errorf("error:\n%v\nwant:\n%s", r.err, want)
		}
	})

	t.Run("when only closed posts are similar, it is sent", func(t *testing.T) {
		f := similar()
		f.searchHits = []string{"x.y.1"}
		if r := run(t, f, nil, "submit", "--title", "Wildcards", "--body", everything); r.err != nil || len(f.submissions) != 1 {
			t.Errorf("err %v, submissions %d", r.err, len(f.submissions))
		}
	})

	t.Run("a post that only shares a stray word isn't similar, so it is sent", func(t *testing.T) {
		f := roadmap()
		// Search always returns its best guesses.
		f.searchHits = []string{probes, bareMet}
		r := run(t, f, nil, "submit", "--title", "Slack alerts for failed deploys", "--body", "Tell my team when an instance of a service fails.")
		if r.err != nil || len(f.submissions) != 1 || strings.Contains(r.notes, "similar") {
			t.Errorf("err %v, submissions %d, notes %q; want it sent without a question", r.err, len(f.submissions), r.notes)
		}
	})

	t.Run("a draft that says nothing to search for is sent", func(t *testing.T) {
		f := roadmap()
		f.searchHits = []string{wildcard}
		r := run(t, f, nil, "submit", "--title", "What is this?", "--body", "How do I use it?")
		if r.err != nil || len(f.submissions) != 1 || len(f.queries) != 0 {
			t.Errorf("err %v, submissions %d, queries %v", r.err, len(f.submissions), f.queries)
		}
	})

	t.Run("a search that fails doesn't stop feedback", func(t *testing.T) {
		f := roadmap()
		f.searchErr = errors.New("search is down")
		r := run(t, f, nil, "submit", "--title", "Wildcards", "--body", "B")
		if r.err != nil || len(f.submissions) != 1 || !strings.Contains(r.notes, "Couldn't look for similar posts (search is down)") {
			t.Errorf("err %v, notes %q", r.err, r.notes)
		}
	})

	t.Run("a failed upload sends nothing", func(t *testing.T) {
		f := roadmap()
		f.uploadErr = errors.New("uploading err.log: the service is busy")
		if r := run(t, f, nil, "submit", "--title", "T", "--body", "B", "--attach", logFile); r.err == nil || len(f.submissions) != 0 {
			t.Errorf("err %v, submissions %d", r.err, len(f.submissions))
		}
	})

	t.Run("mistakes", func(t *testing.T) {
		binary := filepath.Join(dir, "a.bin")
		mustWrite(t, binary, []byte{0xff, 0xfe, 0x00, 0x01})
		empty := filepath.Join(dir, "empty.txt")
		mustWrite(t, empty, nil)
		six := []string{"submit", "--title", "T", "--body", "B"}
		for range 6 {
			six = append(six, "--attach", logFile)
		}
		for _, args := range [][]string{
			{"submit", "--body", "B"},
			{"submit", "--title", "T"},
			{"submit", "--title", "T", "--body", "B", "--body-file", logFile},
			{"submit", "--title", "T", "--body", "B", "--kind", "question"},
			{"submit", "--title", "T", "--body", "B", "--attach", filepath.Join(dir, "missing")},
			{"submit", "--title", "T", "--body", "B", "--attach", dir},
			{"submit", "--title", "T", "--body", "B", "--attach", binary},
			{"submit", "--title", "T", "--body", "B", "--attach", empty},
			six,
		} {
			f := roadmap()
			if r := run(t, f, nil, args...); !r.usage() || len(f.submissions) != 0 || len(f.uploads) != 0 {
				t.Errorf("%v = %v; want a usage error with nothing sent", args[1:], r.err)
			}
		}
	})
}

func TestMine(t *testing.T) {
	f := roadmap()
	if r := run(t, f, nil, "mine"); r.err != nil || !strings.Contains(r.out, "You haven't sent any feedback") {
		t.Errorf("nothing yet: %q, %v", r.out, r.err)
	}
	f.votes[wildcard], f.follows[wildcard], f.follows[probes] = true, true, true
	// Followed, but hidden since: left out.
	f.follows["datum-cloud.hidden.1"] = true
	f.submissions = []v1.Submission{
		{ObjectMeta: metav1.ObjectMeta{Name: "sub-old", CreationTimestamp: metav1.NewTime(day0)}, Spec: v1.SubmissionSpec{Kind: v1.SubmissionKindIdea, Title: "Old idea"},
			Status: v1.SubmissionStatus{Phase: v1.SubmissionPhaseRejected, Reason: "Already possible with tags."}},
		{ObjectMeta: metav1.ObjectMeta{Name: "sub-new", CreationTimestamp: metav1.NewTime(day0.AddDate(0, 0, 2))}, Spec: v1.SubmissionSpec{Kind: v1.SubmissionKindBug, Title: "New bug"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "sub-mid", CreationTimestamp: metav1.NewTime(day0.AddDate(0, 0, 1))}, Spec: v1.SubmissionSpec{Kind: v1.SubmissionKindIdea, Title: "Accepted"},
			Status: v1.SubmissionStatus{Phase: v1.SubmissionPhaseApproved, PostRef: &v1.PostReference{Name: wildcard}}},
	}
	r := run(t, f, nil, "mine")
	if r.err != nil {
		t.Fatal(r.err)
	}
	wantOut(t, r.out,
		"Feedback you sent", "sub-new", "in review", "New bug", "sub-mid", "accepted", wildcard, "sub-old", "not accepted", "Already possible with tags.",
		// The post whose stage changed last comes first.
		"Posts you follow", probes, "requested", wildcard, "yes")
	if strings.Contains(r.out, "hidden") {
		t.Errorf("a post that is gone was listed:\n%s", r.out)
	}
	r = run(t, f, nil, "mine", "-o", "yaml")
	if !strings.Contains(r.out, "phase: PendingReview") || !strings.Contains(r.out, "post: "+wildcard) {
		t.Errorf("yaml:\n%s", r.out)
	}
}

func TestSecurityReport(t *testing.T) {
	dir := t.TempDir()
	poc := filepath.Join(dir, "poc.txt")
	mustWrite(t, poc, []byte("curl ..."))
	args := []string{"security", "report", "--title", "Viewer reads credentials", "--body", "A viewer can read them.", "--affected", "connectors",
		"--steps", "1. Be a viewer", "--impact", "Disclosure", "--credit-name", "Ada L.", "--credit-url", "https://example.com", "--attach", poc}

	t.Run("with no terminal it is marked as filed by an agent", func(t *testing.T) {
		f := roadmap()
		// Even with posts that would match, a report never searches.
		f.searchHits = []string{wildcard}
		r := run(t, f, nil, args...)
		if r.err != nil {
			t.Fatal(r.err)
		}
		wantOut(t, r.out, "Sent to the Security Team as sec-1", "datumctl feedback security show sec-1")
		if !strings.Contains(r.notes, "Don't include passwords, tokens, keys or other customers' data") {
			t.Errorf("no warning in %q", r.notes)
		}
		want := v1.SecurityReportSpec{
			Title: "Viewer reads credentials", Description: "A viewer can read them.", Affected: "connectors",
			StepsToReproduce: "1. Be a viewer", Impact: "Disclosure",
			Attachments: []v1.AttachmentReference{{UploadRef: "att-1"}},
			Credit:      &v1.SecurityCredit{Public: true, Name: "Ada L.", URL: "https://example.com"},
			Context:     v1.SecurityReportContext{Client: v1.ClientDatumctl, ClientVersion: "datumctl@v9.9.9, feedback@test", Organization: "acme", FiledByAgent: true},
		}
		if got := f.reports[0].Spec; !equalJSON(got, want) {
			t.Errorf("report = %+v\nwant %+v", got, want)
		}
		if len(f.queries) != 0 || !slices.Equal(f.uploads, []string{"securityreports poc.txt text/plain 8"}) {
			t.Errorf("queries %v, uploads %v", f.queries, f.uploads)
		}
	})

	t.Run("at a terminal it asks first", func(t *testing.T) {
		f := roadmap()
		if r := run(t, f, typed("n\n"), args...); r.err == nil || len(f.reports) != 0 || len(f.uploads) != 0 {
			t.Errorf("answered no: err %v, reports %d, uploads %v", r.err, len(f.reports), f.uploads)
		}
		r := run(t, f, typed("y\n"), args...)
		if r.err != nil || len(f.reports) != 1 || f.reports[0].Spec.Context.FiledByAgent {
			t.Errorf("answered yes: err %v, reports %+v", r.err, f.reports)
		}
		if !strings.Contains(r.notes, `Send "Viewer reads credentials" to Datum's Security Team? [y/N]`) {
			t.Errorf("no question in %q", r.notes)
		}
		// --yes doesn't ask.
		if r := run(t, f, typed(""), append(args, "--yes")...); r.err != nil || len(f.reports) != 2 || strings.Contains(r.notes, "[y/N]") {
			t.Errorf("--yes: err %v, reports %d, notes %q", r.err, len(f.reports), r.notes)
		}
	})

	t.Run("mistakes", func(t *testing.T) {
		for _, bad := range [][]string{
			{"security", "report", "--body", "B"},
			{"security", "report", "--title", "T"},
			{"security", "report", "--title", "T", "--body", "B", "--credit-url", "https://example.com"},
			{"security", "report", "--title", "T", "--body-file", "-", "--steps-file", "-"},
		} {
			f := roadmap()
			if r := run(t, f, nil, bad...); !r.usage() || len(f.reports) != 0 {
				t.Errorf("%v = %v; want a usage error with nothing sent", bad[2:], r.err)
			}
		}
	})
}

func TestSecurityListAndShow(t *testing.T) {
	f := roadmap()
	if r := run(t, f, nil, "security", "list"); r.err != nil || !strings.Contains(r.out, "You haven't sent any security reports") {
		t.Errorf("none: %q, %v", r.out, r.err)
	}
	f.reports = []v1.SecurityReport{
		{ObjectMeta: metav1.ObjectMeta{Name: "sec-1", CreationTimestamp: metav1.NewTime(day0)}, Spec: v1.SecurityReportSpec{Title: "Older", Affected: "api"},
			Status: v1.SecurityReportStatus{Phase: v1.SecurityReportPhaseFixed, Severity: v1.SeverityHigh,
				Timeline: []v1.SecurityTimelineEntry{{Phase: v1.SecurityReportPhaseTriaged, At: metav1.NewTime(day0.AddDate(0, 0, 1)), Note: "Confirmed."}},
				Advisory: &v1.SecurityAdvisory{URL: "https://example.com/adv", CVE: "CVE-2026-1"}, Reward: &v1.SecurityReward{Kind: v1.RewardKindCredits, Amount: "$500"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "sec-2", CreationTimestamp: metav1.NewTime(day0.AddDate(0, 0, 3))}, Spec: v1.SecurityReportSpec{Title: "Newer"}},
	}
	r := run(t, f, nil, "security", "list")
	wantOut(t, r.out, "NAME", "sec-2", "Received", "Newer", "sec-1", "Fixed", "high", "Older")
	r = run(t, f, nil, "security", "show", "sec-1")
	wantOut(t, r.out, "Older", "sec-1", "Fixed", "high", "api", "https://example.com/adv", "CVE-2026-1", "credits $500", "Timeline", "2026-12-02", "Triaged", "Confirmed.")
	if r = run(t, f, nil, "security", "show", "sec-9"); r.err == nil || !strings.Contains(r.err.Error(), "you have no security report named sec-9") {
		t.Errorf("show a missing report = %v", r.err)
	}
}

func mustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func equalJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
