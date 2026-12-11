package fakegithub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"go.miloapis.com/feedback/test/fakegithub"
)

// gql runs a raw GraphQL query as datum-cloud's installation.
func gql(t *testing.T, e *env, query string, vars map[string]any) (int, map[string]any) {
	t.Helper()
	tok, err := e.app.Token(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, _ := http.NewRequest("POST", e.url+"/graphql", bytes.NewReader(body))
	req.Header.Set("Authorization", "bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestGraphQLExecutor(t *testing.T) {
	e := newEnv(t, fakegithub.Options{})
	_, out := gql(t, e, `query($o: String = "datum-cloud", $skip: Boolean!) {
  a: repository(owner: $o, name: "enhancements") {
    __typename
    one: issue(number: 1) { ...f title @include(if: $skip) ...g @include(if: $skip) state }
    two: issue(number: 2) { ... on Issue { number } ... on PullRequest { merged } }
  }
  b: repository(owner: "milo-os", name: "milo") { owner { ... on Organization { login } ... on User { login } } }
  node(id: "nope") { id }
}
fragment f on Node { id ... on Issue { number author { __typename login } } }
fragment g on Issue { closed }`, map[string]any{"skip": false})
	got := jsonString(out["data"])
	for _, want := range []string{`"__typename":"Repository"`, `"two":{"number":2}`, `"b":{"owner":{"login":"milo-os"}}`, `"node":null`, `"author":{"__typename":"User","login":"octocat"}`} {
		if !strings.Contains(got, want) {
			t.Errorf("data %s doesn't have %s", got, want)
		}
	}
	if strings.Contains(got, "title") || strings.Contains(got, "closed") {
		t.Errorf("@include(if: false) field returned: %s", got)
	}
	if !strings.Contains(got, `"state":"OPEN"`) {
		t.Errorf("a field after an @include(if: false) one was dropped: %s", got)
	}
	errs := jsonString(out["errors"])
	if !strings.Contains(errs, `"path":["node"],"type":"NOT_FOUND"`) {
		t.Errorf("errors = %s", errs)
	}

	// Pages and cursors.
	_, out = gql(t, e, `{ repository(owner: "datum-cloud", name: "enhancements") { issues(first: 2, orderBy: {field: CREATED_AT, direction: DESC}) {
  totalCount pageInfo { hasNextPage endCursor } edges { cursor node { number } } } } }`, nil)
	page := out["data"].(map[string]any)["repository"].(map[string]any)["issues"].(map[string]any)
	if page["totalCount"] != 3.0 || jsonString(page["edges"].([]any)[0].(map[string]any)["node"]) != `{"number":3}` || page["pageInfo"].(map[string]any)["hasNextPage"] != true {
		t.Errorf("page = %s", jsonString(page))
	}
	cursor := page["pageInfo"].(map[string]any)["endCursor"]
	_, out = gql(t, e, `query($c: String) { repository(owner: "datum-cloud", name: "enhancements") { issues(first: 2, after: $c, orderBy: {field: CREATED_AT, direction: DESC}) {
  pageInfo { hasNextPage } nodes { number } } } }`, map[string]any{"c": cursor})
	if got := jsonString(out["data"]); got != `{"repository":{"issues":{"nodes":[{"number":1}],"pageInfo":{"hasNextPage":false}}}}` {
		t.Errorf("second page = %s", got)
	}

	// Mistakes fail the whole query, naming what's wrong.
	for q, want := range map[string]string{
		`{ repository(owner: "datum-cloud", name: "enhancements") { stargazerCount } }`:                           "stargazerCount",
		`{ repository(owner: "datum-cloud", name: "enhancements") { issue(number: 1, foo: 2) { id } } }`:          "foo",
		`{ repository(owner: "datum-cloud", name: "enhancements") { issues { nodes { id } } } }`:                  "first",
		`{ repository(owner: "datum-cloud", name: "enhancements") { issues(first: 101) { totalCount } } }`:        "101",
		`{ repository(owner: "datum-cloud", name: "enhancements") { owner } }`:                                    "selections",
		`{ repository(owner: "datum-cloud", name: "enhancements") { ... on Gist { id } } }`:                       "Gist",
		`{ repository(owner: "datum-cloud", name: "enhancements") { ...missing } }`:                               "missing",
		`query($n: Int!) { repository(owner: "datum-cloud", name: "enhancements") { issue(number: $n) { id } } }`: "$n",
		`{ repository(`: "Parse error",
	} {
		_, out := gql(t, e, q, nil)
		if out["data"] != nil || !strings.Contains(jsonString(out["errors"]), want) {
			t.Errorf("%s: response %s, want an error naming %s", q, jsonString(out), want)
		}
	}

	// Without a token the installation issued, GraphQL is refused.
	req, _ := http.NewRequest("POST", e.url+"/graphql", strings.NewReader(`{"query": "{ rateLimit { remaining } }"}`))
	req.Header.Set("Authorization", "bearer ghs_madeup")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("made-up token: status %d", resp.StatusCode)
	}
	_, out = gql(t, e, `{ rateLimit { limit remaining resetAt } }`, nil)
	if rl := out["data"].(map[string]any)["rateLimit"].(map[string]any); rl["limit"] != 5000.0 {
		t.Errorf("rateLimit = %v", rl)
	}
}
