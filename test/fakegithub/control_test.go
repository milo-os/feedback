package fakegithub_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"go.miloapis.com/feedback/test/fakegithub"
)

// call makes a control API request, as the e2e tests do with curl, and
// decodes the answer into out.
func call(t *testing.T, e *env, method, path, body string, out any) {
	t.Helper()
	if code, raw := do(t, e, method, path, body); code/100 != 2 {
		t.Fatalf("%s %s = %d: %s", method, path, code, raw)
	} else if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s %s: decoding %s: %v", method, path, raw, err)
		}
	}
}

func do(t *testing.T, e *env, method, path, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestControlAPI(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	call(t, e, "POST", "/_fake/reset", "", nil)
	call(t, e, "PUT", "/_fake/orgs/acme", `{"installationId": 9, "issueTypes": ["Bug"]}`, nil)
	call(t, e, "PUT", "/_fake/repos/acme/app", `{"labels": [{"name": "Build", "color": "ff0000"}]}`, nil)

	var is map[string]any
	call(t, e, "POST", "/_fake/repos/acme/app/issues", `{"title": "One", "labels": ["Build"], "type": "Bug"}`, &is)
	if is["number"] != 1.0 || is["type"] != "Bug" || is["state"] != "OPEN" {
		t.Errorf("created issue = %v", is)
	}
	call(t, e, "PATCH", "/_fake/repos/acme/app/issues/1", `{"addLabels": ["New"], "state": "closed", "thumbsUp": 3}`, &is)
	if is["state"] != "CLOSED" || is["stateReason"] != "COMPLETED" || is["thumbsUp"] != 3.0 || len(is["labels"].([]any)) != 2 {
		t.Errorf("updated issue = %v", is)
	}
	call(t, e, "PUT", "/_fake/repos/acme/app/issues/7", `{"title": "Seven"}`, &is)
	if is["number"] != 7.0 {
		t.Errorf("upserted issue = %v", is)
	}

	// Mistakes are refused loudly.
	for _, c := range []struct {
		method, path, body string
		code               int
	}{
		{"PATCH", "/_fake/repos/acme/app/issues/99", `{"title": "x"}`, 404},
		{"POST", "/_fake/repos/acme/app/issues", `{"titel": "typo"}`, 400},
		{"POST", "/_fake/repos/acme/app/issues", `{"title": "x", "type": "Epic"}`, 400},
		{"PUT", "/_fake/repos/nobody/app", `{}`, 404},
		{"POST", "/_fake/failures", `{"match": "search", "mode": "explode"}`, 400},
	} {
		if code, raw := do(t, e, c.method, c.path, c.body); code != c.code {
			t.Errorf("%s %s = %d (%s), want %d", c.method, c.path, code, raw, c.code)
		}
	}

	// Webhooks are recorded even with nowhere to send them.
	var hooks []fakegithub.Delivery
	call(t, e, "GET", "/_fake/webhooks?event=issues", "", &hooks)
	var actions []string
	for _, d := range hooks {
		actions = append(actions, d.Action)
		if d.Status != fakegithub.DeliveryDisabled || d.InstallationID != 9 {
			t.Errorf("delivery = %+v", d)
		}
	}
	if got := strings.Join(actions, ","); got != "opened,labeled,typed,labeled,closed,opened" {
		t.Errorf("issues webhooks = %s", got)
	}
	// ?webhooks=false changes quietly.
	call(t, e, "PATCH", "/_fake/repos/acme/app/issues/7?webhooks=false", `{"title": "Quiet"}`, nil)
	call(t, e, "GET", "/_fake/webhooks?event=issues&action=edited", "", &hooks)
	if len(hooks) != 0 {
		t.Errorf("quiet change sent %d webhooks", len(hooks))
	}

	var state struct {
		Orgs []struct {
			Login string `json:"login"`
			Repos []struct {
				Issues []any `json:"issues"`
			} `json:"repos"`
		} `json:"orgs"`
	}
	call(t, e, "GET", "/_fake/state", "", &state)
	if len(state.Orgs) != 1 || state.Orgs[0].Login != "acme" || len(state.Orgs[0].Repos[0].Issues) != 2 {
		t.Errorf("state = %+v", state)
	}

	// A seed through the API.
	call(t, e, "POST", "/_fake/seed", `{"orgs": [{"login": "beta", "installationId": 10}], "repos": [{"org": "beta", "name": "x", "visibility": "PRIVATE"}],
		"issues": [{"org": "beta", "repo": "x", "title": "Seeded"}]}`, nil)
	call(t, e, "GET", "/_fake/repos/beta/x/issues/1", "", &is)
	if is["title"] != "Seeded" {
		t.Errorf("seeded issue = %v", is)
	}
	call(t, e, "POST", "/_fake/webhooks/flush", "", nil)
}

func TestControlProjectsMilestonesDiscussions(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	var item map[string]any
	call(t, e, "POST", "/_fake/orgs/datum-cloud/projects/22/items", `{"issue": {"org": "datum-cloud", "repo": "enhancements", "number": 3}, "values": {"Status": "Todo", "Votes": 2}}`, &item)
	if vals := item["values"].(map[string]any); vals["Status"] != "Todo" || vals["Votes"] != 2.0 {
		t.Errorf("item = %v", item)
	}
	call(t, e, "POST", "/_fake/orgs/datum-cloud/projects/22/items", `{"issue": {"org": "datum-cloud", "repo": "enhancements", "number": 3}, "values": {"Votes": null}, "archived": true}`, &item)
	if vals := item["values"].(map[string]any); vals["Votes"] != nil || item["archived"] != true {
		t.Errorf("item = %v", item)
	}
	call(t, e, "DELETE", "/_fake/orgs/datum-cloud/projects/22/items/"+item["id"].(string), "", nil)
	call(t, e, "PUT", "/_fake/repos/datum-cloud/enhancements/milestones/1", `{"state": "CLOSED"}`, nil)
	call(t, e, "PUT", "/_fake/repos/datum-cloud/changelog/discussions/10", `{"title": "Release 1.0", "category": "General"}`, nil)

	var hooks []fakegithub.Delivery
	call(t, e, "GET", "/_fake/webhooks", "", &hooks)
	var got []string
	for _, d := range hooks {
		got = append(got, d.Event+"."+d.Action)
	}
	want := "projects_v2_item.created,projects_v2_item.edited,projects_v2_item.edited,projects_v2_item.edited,projects_v2_item.archived," +
		"projects_v2_item.deleted,milestone.closed,discussion.edited,discussion.category_changed"
	if strings.Join(got, ",") != want {
		t.Errorf("webhooks =\n%s\nwant\n%s", strings.Join(got, ","), want)
	}
	if err := e.fake.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSeedFile(t *testing.T) {
	raw, err := os.ReadFile("testdata/seed.yaml")
	if err != nil {
		t.Fatal(err)
	}
	seed, err := fakegithub.ParseSeed(raw)
	if err != nil {
		t.Fatal(err)
	}
	fake := fakegithub.New(fakegithub.Options{})
	defer fake.Close()
	if err := fake.Apply(seed); err != nil {
		t.Fatal(err)
	}
	if _, err := fakegithub.ParseSeed([]byte("orgs:\n  - login: x\n    instalationId: 1\n")); err == nil {
		t.Error("ParseSeed with a misspelt field: want an error")
	}
}

// TestFailureAfter: a failure with after set lets the mutation happen and
// loses its answer.
func TestFailureAfter(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	ctx := context.Background()
	target, err := e.dc.IssueTarget(ctx, "datum-cloud", "enhancements", "Feature")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.fake.AddFailure(fakegithub.Failure{Match: "createIssue", Mode: "http", Status: 502, After: true}); err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-time.Minute)
	if _, err := e.dc.CreateIssue(ctx, target, "T", "B"); err == nil {
		t.Fatal("CreateIssue succeeded through the failure")
	}
	recent, err := e.dc.RecentIssues(ctx, "datum-cloud", "enhancements", since)
	if err != nil || len(recent) != 1 || recent[0].Body != "B" {
		t.Fatalf("RecentIssues() = %+v, %v; want the issue created despite the lost answer", recent, err)
	}
}
