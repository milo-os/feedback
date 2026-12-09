package fakegithub

import (
	"testing"
	"time"
)

func TestParseSearch(t *testing.T) {
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	o := &org{login: "datum-cloud"}
	r := &repo{org: o, name: "enhancements", visibility: "PUBLIC"}
	is := &issue{
		repo: r, title: "Faster builds", body: "please", state: "OPEN", labels: []string{"Build", "good first issue"},
		typ: &issueType{name: "Feature request"}, createdAt: at.Add(-time.Hour), updatedAt: at,
	}
	for q, want := range map[string]bool{
		`org:datum-cloud is:issue is:public`:                 true,
		`org:Datum-Cloud`:                                    true,
		`org:milo-os`:                                        false,
		`org:datum-cloud is:private`:                         false,
		`repo:datum-cloud/enhancements`:                      true,
		`-repo:datum-cloud/enhancements`:                     false,
		`-repo:datum-cloud/compute -repo:datum-cloud/x`:      true,
		`label:"Build"`:                                      true,
		`label:"nope","good first issue"`:                    true,
		`-label:"good first issue"`:                          false,
		`-label:"feedback:hide"`:                             true,
		`type:"Feature request"`:                             true,
		`type:"Bug","Feature request"`:                       true,
		`type:"Bug"`:                                         false,
		`type:issue`:                                         true,
		`is:open`:                                            true,
		`is:closed`:                                          false,
		`updated:>=2026-10-01T12:00:00+00:00`:                true,
		`updated:>2026-10-01T12:00:00Z`:                      false,
		`updated:>=2026-10-02`:                               false,
		`updated:<2026-10-02`:                                true,
		`updated:2026-10-01`:                                 true,
		`created:2008-01-01T00:00:00Z..2026-10-01T11:00:00Z`: true,
		`created:2026-10-01T11:00:01Z..*`:                    false,
		`faster`:                                             true,
		`"faster builds" in:title`:                           true,
		`please in:title`:                                    false,
		`org:datum-cloud is:issue is:public sort:created-asc no:milestone`:       true,
		`org:datum-cloud is:issue is:public -label:"Build" updated:>=2026-01-01`: false,
	} {
		sq, err := parseSearch(q)
		if err != nil {
			t.Errorf("parseSearch(%q): %v", q, err)
			continue
		}
		if got := sq.match(is); got != want {
			t.Errorf("%q matched = %v, want %v", q, got, want)
		}
	}
	for _, q := range []string{`reactions:>1`, `is:draft`, `updated:>=yesterday`, `sort:best-match`} {
		if _, err := parseSearch(q); err == nil {
			t.Errorf("parseSearch(%q): want an error", q)
		}
	}
}

func TestRenderHTML(t *testing.T) {
	if got := renderHTML("a <b>\nc\n\n\nd"); got != "<p>a &lt;b&gt;<br>\nc</p>\n<p>d</p>" {
		t.Errorf("renderHTML() = %q", got)
	}
}
