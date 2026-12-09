package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
)

var (
	keyOnce sync.Once
	testKey *rsa.PrivateKey
)

func key(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	keyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		testKey = k
	})
	return testKey
}

func pemKey(t *testing.T, pkcs8 bool) []byte {
	k := key(t)
	if pkcs8 {
		b, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b})
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
}

// fakeGitHub serves the token exchange and hands GraphQL requests to graphql.
type fakeGitHub struct {
	t         *testing.T
	mu        sync.Mutex
	exchanges int
	tokens    map[string]bool // valid tokens
	graphql   func(w http.ResponseWriter, query string, vars map[string]any)
	requests  int
}

func newFake(t *testing.T) (*fakeGitHub, *App) {
	f := &fakeGitHub{t: t, tokens: map[string]bool{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	app, err := NewApp(42, pemKey(t, false), WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	return f, app
}

// checkJWT verifies the app JWT against the test key.
func (f *fakeGitHub) checkJWT(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(tok, ".")
	if !ok || len(parts) != 3 {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&testKey.PublicKey, crypto.SHA256, sum[:], sig) != nil {
		return false
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return false
	}
	return claims.Iss == "42" && claims.Exp-claims.Iat <= 600
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/7/access_tokens":
		if !f.checkJWT(r) {
			http.Error(w, "bad JWT", http.StatusUnauthorized)
			return
		}
		f.exchanges++
		tok := fmt.Sprintf("tok-%d", f.exchanges)
		f.tokens[tok] = true
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "expires_at": time.Now().Add(time.Hour)})
	case r.Method == http.MethodGet && r.URL.Path == "/orgs/datum-cloud/installation":
		if !f.checkJWT(r) {
			http.Error(w, "bad JWT", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 7})
	case r.Method == http.MethodPost && r.URL.Path == "/graphql":
		if !f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
			http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
			return
		}
		f.requests++
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(5000-f.requests))
		w.Header().Set("X-RateLimit-Reset", "1800000000")
		f.graphql(w, body.Query, body.Variables)
	default:
		http.NotFound(w, r)
	}
}

func respond(w http.ResponseWriter, v any) {
	_ = json.NewEncoder(w).Encode(v)
}

func TestNewAppKeys(t *testing.T) {
	if _, err := NewApp(42, pemKey(t, true)); err != nil {
		t.Errorf("PKCS #8 key: %v", err)
	}
	if _, err := NewApp(42, []byte("not a key")); err == nil {
		t.Error("garbage key: want an error")
	}
	if _, err := NewApp(0, pemKey(t, false)); err == nil {
		t.Error("no app ID: want an error")
	}
}

func TestTokenIsCached(t *testing.T) {
	f, app := newFake(t)
	now := time.Now()
	app.now = func() time.Time { return now }
	ctx := context.Background()
	for range 3 {
		if tok, err := app.Token(ctx, 7); err != nil || tok != "tok-1" {
			t.Fatalf("Token() = %q, %v", tok, err)
		}
	}
	if f.exchanges != 1 {
		t.Errorf("exchanges = %d, want 1", f.exchanges)
	}
	// Within tokenSlack of expiry, a new token is fetched.
	now = now.Add(time.Hour - tokenSlack + time.Second)
	if tok, err := app.Token(ctx, 7); err != nil || tok != "tok-2" {
		t.Fatalf("Token() near expiry = %q, %v", tok, err)
	}
	if _, err := app.Token(ctx, 8); err == nil {
		t.Error("unknown installation: want an error")
	}
}

func TestInstallationID(t *testing.T) {
	_, app := newFake(t)
	id, err := app.InstallationID(context.Background(), "Datum-Cloud")
	if err == nil {
		t.Fatalf("the fake only knows datum-cloud by its exact login; got %d", id)
	}
	if id, err = app.InstallationID(context.Background(), "datum-cloud"); err != nil || id != 7 {
		t.Fatalf("InstallationID() = %d, %v", id, err)
	}
	// Cached, ignoring case.
	if id, err = app.InstallationID(context.Background(), "Datum-Cloud"); err != nil || id != 7 {
		t.Fatalf("InstallationID() cached = %d, %v", id, err)
	}
	// Looked up again after an hour, in case the app was reinstalled.
	now := time.Now().Add(installationTTL + time.Minute)
	app.now = func() time.Time { return now }
	if _, err = app.InstallationID(context.Background(), "Datum-Cloud"); err == nil {
		t.Fatal("expected a fresh lookup once the cached ID expired")
	}
}

// TestProjectItemsAnotherOrgCantRead: GitHub refuses a project the
// installation can't read but still returns the issue.
func TestProjectItemsAnotherOrgCantRead(t *testing.T) {
	f, app := newFake(t)
	created := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	forbidden := []any{map[string]any{
		"type": "FORBIDDEN", "message": "Resource not accessible by integration",
		"path": []any{"repository", "issue", "projectItems", "nodes", 0, "project"},
	}}
	issue := func() map[string]any {
		is := issueJSON(9, created)
		is["projectItems"] = map[string]any{"nodes": []any{map[string]any{"project": nil, "status": nil}}}
		return is
	}
	f.graphql = func(w http.ResponseWriter, q string, _ map[string]any) {
		if strings.Contains(q, "search(") {
			respond(w, map[string]any{"data": map[string]any{"search": map[string]any{
				"issueCount": 1, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{issue()},
			}}, "errors": forbidden})
			return
		}
		respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issue": issue()}}, "errors": forbidden})
	}
	is, err := app.Client(7).Issue(context.Background(), "milo-os", "x", 9, "")
	if err != nil || is.Number != 9 || len(is.ProjectItems) != 0 {
		t.Fatalf("Issue() = %+v, %v; want the issue without the unreadable item", is, err)
	}
	found, err := app.Client(7).SearchIssues(context.Background(), "org:milo-os", "", time.Now())
	if err != nil || len(found) != 1 {
		t.Fatalf("SearchIssues() = %d issues, %v", len(found), err)
	}

	// An error on projectItems itself nulls the issue: that's an error, not
	// a deleted issue.
	f.graphql = func(w http.ResponseWriter, _ string, _ map[string]any) {
		respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issue": nil}}, "errors": []any{map[string]any{
			"type": "FORBIDDEN", "message": "Resource not accessible by integration",
			"path": []any{"repository", "issue", "projectItems"},
		}}})
	}
	if _, err := app.Client(7).Issue(context.Background(), "milo-os", "x", 9, ""); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Issue() with a nulled issue = %v, want an error that isn't ErrNotFound", err)
	}
}

// TestForgetTokenKeepsANewerOne: a request that got a 401 on an old token
// doesn't drop a token another request has since stored.
func TestForgetTokenKeepsANewerOne(t *testing.T) {
	_, app := newFake(t)
	ctx := context.Background()
	old, err := app.Token(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	app.forgetToken(7, old)
	newer, err := app.Token(ctx, 7)
	if err != nil || newer == old {
		t.Fatalf("Token() after forgetting = %q, %v", newer, err)
	}
	app.forgetToken(7, old)
	if got, _ := app.Token(ctx, 7); got != newer {
		t.Errorf("forgetting a stale token dropped the newer one: got %q, want %q", got, newer)
	}
}

func issueJSON(n int, created time.Time) map[string]any {
	return map[string]any{
		"id": fmt.Sprintf("I_%d", n), "number": n, "url": fmt.Sprintf("https://github.com/datum-cloud/enhancements/issues/%d", n),
		"title": "T", "bodyHTML": "<p>b</p>", "bodyText": "b", "state": "CLOSED", "stateReason": "NOT_PLANNED",
		"createdAt": created.Format(time.RFC3339), "updatedAt": created.Format(time.RFC3339),
		"issueType":  map[string]any{"name": "Enhancement"},
		"repository": map[string]any{"name": "enhancements", "visibility": "PUBLIC", "owner": map[string]any{"login": "datum-cloud"}},
		"labels":     map[string]any{"nodes": []any{map[string]any{"name": "Build"}, map[string]any{"name": "feedback:hide"}}},
		"projectItems": map[string]any{"nodes": []any{
			map[string]any{"project": map[string]any{"number": 22, "owner": map[string]any{"login": "datum-cloud"}}, "status": map[string]any{"name": "Done"}},
			map[string]any{"project": map[string]any{"number": 60, "owner": map[string]any{"login": "datum-cloud"}}, "status": nil},
		}},
		"subIssuesSummary":               map[string]any{"total": 3},
		"closedByPullRequestsReferences": map[string]any{"totalCount": 1},
	}
}

func TestIssue(t *testing.T) {
	f, app := newFake(t)
	c := app.Client(7)
	created := time.Date(2026, 9, 30, 14, 12, 0, 0, time.UTC)
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		if vars["statusField"] != "Status" {
			t.Errorf("statusField = %v, want the default", vars["statusField"])
		}
		switch vars["number"] {
		case float64(912):
			respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issue": issueJSON(912, created)}}})
		case float64(1):
			respond(w, map[string]any{
				"data":   map[string]any{"repository": map[string]any{"issue": nil}},
				"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []any{"repository", "issue"}, "message": "Could not resolve to an Issue"}},
			})
		case float64(2):
			respond(w, map[string]any{
				"data":   map[string]any{"repository": nil},
				"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []any{"repository"}, "message": "Could not resolve to a Repository"}},
			})
		default:
			respond(w, map[string]any{"data": nil, "errors": []any{map[string]any{"type": "FORBIDDEN", "message": "nope"}}})
		}
	}
	ctx := context.Background()
	is, err := c.Issue(ctx, "datum-cloud", "enhancements", 912, "")
	if err != nil {
		t.Fatal(err)
	}
	if is.ID != "I_912" || is.Org != "datum-cloud" || is.Repo != "enhancements" || is.Number != 912 ||
		is.State != "closed" || is.StateReason != "not_planned" || is.Visibility != "public" ||
		is.IssueType != "Enhancement" || !is.CreatedAt.Equal(created) || len(is.Labels) != 2 ||
		is.SubIssues != 3 || is.PullRequests != 1 {
		t.Errorf("Issue() = %+v", is)
	}
	if len(is.ProjectItems) != 2 || is.ProjectItems[0] != (ProjectItem{Owner: "datum-cloud", Number: 22, Status: "Done"}) ||
		is.ProjectItems[1] != (ProjectItem{Owner: "datum-cloud", Number: 60}) {
		t.Errorf("ProjectItems = %+v", is.ProjectItems)
	}
	for _, n := range []int32{1, 2} {
		if _, err := c.Issue(ctx, "datum-cloud", "enhancements", n, "Status"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Issue(%d) error = %v, want ErrNotFound", n, err)
		}
	}
	if _, err := c.Issue(ctx, "datum-cloud", "enhancements", 3, "Status"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Issue(3) error = %v, want a non-NotFound error", err)
	}
	rl := c.RateLimit()
	if rl == nil || rl.Limit != 5000 || rl.Remaining != 4996 || !rl.ResetAt.Equal(time.Unix(1800000000, 0)) {
		t.Errorf("RateLimit() = %+v", rl)
	}
	if app.Client(7) != c {
		t.Error("Client() should return the same client for an installation")
	}
	// Without pull request read permission, the issue is read without its
	// closing pull requests.
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		is := issueJSON(912, created)
		is["closedByPullRequestsReferences"] = nil
		respond(w, map[string]any{
			"data":   map[string]any{"repository": map[string]any{"issue": is}},
			"errors": []any{map[string]any{"type": "FORBIDDEN", "path": []any{"repository", "issue", "closedByPullRequestsReferences"}, "message": "Resource not accessible by integration"}},
		})
	}
	if is, err := c.Issue(ctx, "datum-cloud", "enhancements", 912, ""); err != nil || is.PullRequests != 0 || is.SubIssues != 3 {
		t.Errorf("Issue() without pull request access = %+v, %v; want it without pull requests", is, err)
	}
	// Any other error about them fails the read, rather than reading as no
	// pull requests.
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		is := issueJSON(912, created)
		is["closedByPullRequestsReferences"] = nil
		respond(w, map[string]any{
			"data":   map[string]any{"repository": map[string]any{"issue": is}},
			"errors": []any{map[string]any{"type": "SERVICE_UNAVAILABLE", "path": []any{"repository", "issue", "closedByPullRequestsReferences"}, "message": "try again"}},
		})
	}
	if is, err := c.Issue(ctx, "datum-cloud", "enhancements", 912, ""); err == nil {
		t.Errorf("Issue() with a pull request read timing out = %+v, want an error", is)
	}
}

func TestRetriesWithANewTokenOn401(t *testing.T) {
	f, app := newFake(t)
	f.graphql = func(w http.ResponseWriter, _ string, _ map[string]any) {
		respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issue": issueJSON(1, time.Now())}}})
	}
	ctx := context.Background()
	if _, err := app.Client(7).Issue(ctx, "datum-cloud", "enhancements", 1, ""); err != nil {
		t.Fatal(err)
	}
	// GitHub revokes the token.
	f.mu.Lock()
	f.tokens = map[string]bool{}
	f.mu.Unlock()
	if _, err := app.Client(7).Issue(ctx, "datum-cloud", "enhancements", 1, ""); err != nil {
		t.Fatalf("after revocation: %v", err)
	}
	if f.exchanges != 2 {
		t.Errorf("exchanges = %d, want 2", f.exchanges)
	}
}

var createdRange = regexp.MustCompile(`created:(\S+)\.\.(\S+)`)

// TestSearchIssues pages through results and splits a query GitHub would cut
// off at 1000 results by creation date.
func TestSearchIssues(t *testing.T) {
	f, app := newFake(t)
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	const total = 2345
	created := make([]time.Time, total)
	for i := range created {
		created[i] = start.Add(time.Duration(i) * 7 * time.Hour)
	}
	var queries []string
	f.graphql = func(w http.ResponseWriter, _ string, vars map[string]any) {
		q := vars["q"].(string)
		queries = append(queries, q)
		if !strings.HasPrefix(q, "org:datum-cloud is:issue") {
			t.Errorf("query = %q", q)
		}
		from, to := time.Time{}, time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)
		if m := createdRange.FindStringSubmatch(q); m != nil {
			from, _ = time.Parse(time.RFC3339, m[1])
			to, _ = time.Parse(time.RFC3339, m[2])
		}
		var hits []int
		for i, c := range created {
			if !c.Before(from) && !c.After(to) {
				hits = append(hits, i)
			}
		}
		offset := 0
		if a, ok := vars["after"].(string); ok {
			offset, _ = strconv.Atoi(a)
		}
		first := int(vars["first"].(float64))
		nodes := []any{}
		if len(hits) <= 1000 {
			for _, i := range hits[offset:min(offset+first, len(hits))] {
				nodes = append(nodes, issueJSON(i+1, created[i]))
			}
			// Search can return a pull request (empty object) or a node the
			// installation can't see (null).
			if offset == 0 {
				nodes = append(nodes, map[string]any{}, nil)
			}
		}
		end := offset + first
		respond(w, map[string]any{"data": map[string]any{"search": map[string]any{
			"issueCount": len(hits),
			"pageInfo":   map[string]any{"hasNextPage": end < len(hits), "endCursor": strconv.Itoa(end)},
			"nodes":      nodes,
		}}})
	}
	issues, err := app.Client(7).SearchIssues(context.Background(), "org:datum-cloud is:issue", "Status", start.Add(total*7*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, is := range issues {
		seen[is.ID] = true
	}
	if len(seen) != total {
		t.Errorf("found %d distinct issues, want %d", len(seen), total)
	}
	if len(issues) != total {
		t.Errorf("SearchIssues() returned %d issues, want each once: %d", len(issues), total)
	}
	if !strings.Contains(strings.Join(queries, "\n"), "created:") {
		t.Error("expected the query to be split by creation date")
	}
	for _, q := range queries {
		if !strings.Contains(q, "sort:created-asc") {
			t.Errorf("query %q isn't sorted by creation", q)
		}
	}

	// A query under the limit isn't split.
	queries = nil
	created = created[:120]
	issues, err = app.Client(7).SearchIssues(context.Background(), "org:datum-cloud is:issue", "Status", time.Now())
	if err != nil || len(issues) != 120 {
		t.Fatalf("SearchIssues() = %d issues, %v", len(issues), err)
	}
	if len(queries) != 3 || strings.Contains(queries[0], "created:") {
		t.Errorf("queries = %q, want three unsplit pages", queries)
	}
}

func TestProjectItems(t *testing.T) {
	f, app := newFake(t)
	var batches []int
	f.graphql = func(w http.ResponseWriter, _ string, vars map[string]any) {
		ids := vars["ids"].([]any)
		batches = append(batches, len(ids))
		nodes := []any{}
		for _, id := range ids {
			if id == "gone" {
				nodes = append(nodes, nil)
				continue
			}
			nodes = append(nodes, map[string]any{"id": id, "projectItems": map[string]any{"nodes": []any{
				map[string]any{"project": map[string]any{"number": 22, "owner": map[string]any{"login": "datum-cloud"}}, "status": map[string]any{"name": "Planning"}},
			}}})
		}
		resp := map[string]any{"data": map[string]any{"nodes": nodes}}
		if slicesContains(ids, "gone") {
			resp["errors"] = []any{map[string]any{"type": "NOT_FOUND", "message": "Could not resolve to a node with the global id of 'gone'"}}
		}
		respond(w, resp)
	}
	ids := []string{"gone"}
	for i := range 150 {
		ids = append(ids, fmt.Sprintf("I_%d", i))
	}
	got, err := app.Client(7).ProjectItems(context.Background(), ids, "Status")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 150 || got["I_3"][0].Status != "Planning" {
		t.Errorf("ProjectItems() = %d issues, I_3 = %+v", len(got), got["I_3"])
	}
	if len(batches) != 2 || batches[0] != 100 || batches[1] != 51 {
		t.Errorf("batches = %v, want [100 51]", batches)
	}
}

func slicesContains(s []any, v any) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// TestRefusedIssuesAreReported: an error on an issue's projectItems nulls the
// whole issue. Search and ProjectItems return the rest with an
// IncompleteError rather than treating it as an issue that isn't there.
func TestRefusedIssuesAreReported(t *testing.T) {
	f, app := newFake(t)
	created := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	refusal := map[string]any{"type": "FORBIDDEN", "message": "Resource not accessible by integration"}
	at := func(path ...any) map[string]any {
		e := maps.Clone(refusal)
		e["path"] = path
		return e
	}
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		if strings.Contains(q, "search(") {
			respond(w, map[string]any{"data": map[string]any{"search": map[string]any{
				"issueCount": 4, "pageInfo": map[string]any{"hasNextPage": false},
				// Refused, then one the installation can't see.
				"nodes": []any{issueJSON(1, created), nil, nil, issueJSON(4, created)},
			}}, "errors": []any{at("search", "nodes", 1, "projectItems")}})
			return
		}
		ids := vars["ids"].([]any)
		respond(w, map[string]any{"data": map[string]any{"nodes": []any{
			map[string]any{"id": ids[0], "projectItems": map[string]any{"nodes": []any{}}}, nil,
		}}, "errors": []any{at("nodes", 1, "projectItems")}})
	}
	ctx := context.Background()
	found, err := app.Client(7).SearchIssues(ctx, "org:datum-cloud", "", time.Now())
	inc, ok := errors.AsType[*IncompleteError](err)
	if !ok || inc.Missing != 1 || len(found) != 2 {
		t.Errorf("SearchIssues() = %d issues, %v; want 2 and an IncompleteError for one", len(found), err)
	}
	items, err := app.Client(7).ProjectItems(ctx, []string{"I_1", "I_2"}, "")
	inc, ok = errors.AsType[*IncompleteError](err)
	if !ok || !slices.Equal(inc.IDs, []string{"I_2"}) {
		t.Errorf("ProjectItems() error = %v, want an IncompleteError naming I_2", err)
	}
	if _, ok := items["I_1"]; !ok || len(items) != 1 {
		t.Errorf("ProjectItems() = %v, want I_1 only", items)
	}
}

func TestRateLimitErrors(t *testing.T) {
	f, app := newFake(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	app.now = func() time.Time { return now }
	tests := []struct {
		name    string
		respond func(w http.ResponseWriter)
		want    time.Time // zero: not a rate limit
	}{
		{
			name: "secondary limit with Retry-After",
			respond: func(w http.ResponseWriter) {
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusForbidden)
				respond(w, map[string]any{"message": "You have exceeded a secondary rate limit."})
			},
			want: now.Add(30 * time.Second),
		},
		{
			name:    "429 without headers",
			respond: func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) },
			want:    now.Add(secondaryRateLimitWait),
		},
		{
			name: "hourly limit used up",
			respond: func(w http.ResponseWriter) {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.WriteHeader(http.StatusForbidden)
			},
			want: time.Unix(1800000000, 0).UTC(),
		},
		{
			name: "GraphQL RATE_LIMITED",
			respond: func(w http.ResponseWriter) {
				w.Header().Set("X-RateLimit-Remaining", "0")
				respond(w, map[string]any{"data": nil, "errors": []any{map[string]any{"type": "RATE_LIMITED", "message": "API rate limit exceeded"}}})
			},
			want: time.Unix(1800000000, 0).UTC(),
		},
		{
			name: "a 403 that isn't a rate limit",
			respond: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusForbidden)
				respond(w, map[string]any{"message": "Resource not accessible by integration"})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f.graphql = func(w http.ResponseWriter, _ string, _ map[string]any) { tt.respond(w) }
			_, err := app.Client(7).Issue(context.Background(), "datum-cloud", "enhancements", 1, "")
			rl, ok := errors.AsType[*RateLimitError](err)
			switch {
			case tt.want.IsZero() && (ok || err == nil):
				t.Errorf("Issue() error = %v, want an error that isn't a rate limit", err)
			case !tt.want.IsZero() && (!ok || !rl.RetryAt.Equal(tt.want)):
				t.Errorf("Issue() error = %v, want a RateLimitError retrying at %s", err, tt.want)
			}
		})
	}
}

// TestConcurrentCallersShareATokenExchange: callers that all need a new
// token wait for one exchange.
func TestConcurrentCallersShareATokenExchange(t *testing.T) {
	f, app := newFake(t)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := app.Token(context.Background(), 7); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if f.exchanges != 1 {
		t.Errorf("exchanges = %d, want 1", f.exchanges)
	}
}

// TestTruncatedListsAreLogged: an issue with more labels or project items
// than one read returns is logged.
func TestTruncatedListsAreLogged(t *testing.T) {
	f, app := newFake(t)
	f.graphql = func(w http.ResponseWriter, _ string, _ map[string]any) {
		is := issueJSON(1, time.Now())
		is["labels"].(map[string]any)["totalCount"] = 150
		is["projectItems"].(map[string]any)["totalCount"] = 2
		respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issue": is}}})
	}
	var logged []string
	log := funcr.New(func(prefix, args string) { logged = append(logged, args) }, funcr.Options{})
	ctx := logr.NewContext(context.Background(), log)
	if _, err := app.Client(7).Issue(ctx, "datum-cloud", "enhancements", 1, ""); err != nil {
		t.Fatal(err)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "labels") || !strings.Contains(logged[0], `"total"=150`) {
		t.Errorf("logged %q, want one line about the labels", logged)
	}
}

func TestIssueByNodeID(t *testing.T) {
	f, app := newFake(t)
	c := app.Client(7)
	f.graphql = func(w http.ResponseWriter, _ string, vars map[string]any) {
		switch vars["id"] {
		case "I_912":
			respond(w, map[string]any{"data": map[string]any{"node": map[string]any{
				"number": 912, "repository": map[string]any{"name": "enhancements", "owner": map[string]any{"login": "datum-cloud"}},
			}}})
		case "PR_1":
			// A node of another type matches no fragment.
			respond(w, map[string]any{"data": map[string]any{"node": map[string]any{}}})
		case "gone":
			respond(w, map[string]any{
				"data":   map[string]any{"node": nil},
				"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []any{"node"}, "message": "Could not resolve to a node"}},
			})
		default:
			respond(w, map[string]any{"data": nil, "errors": []any{map[string]any{"type": "FORBIDDEN", "message": "nope"}}})
		}
	}
	ctx := context.Background()
	ref, err := c.IssueByNodeID(ctx, "I_912")
	if err != nil {
		t.Fatal(err)
	}
	if *ref != (IssueRef{Org: "datum-cloud", Repo: "enhancements", Number: 912}) {
		t.Errorf("IssueByNodeID() = %+v", ref)
	}
	for _, id := range []string{"PR_1", "gone"} {
		if _, err := c.IssueByNodeID(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("IssueByNodeID(%s) error = %v, want ErrNotFound", id, err)
		}
	}
	if _, err := c.IssueByNodeID(ctx, "forbidden"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("IssueByNodeID(forbidden) error = %v, want a non-NotFound error", err)
	}
}

// TestIssueSummaries reads 100 issues per query by alias, and leaves a nil
// for an issue that isn't returned.
func TestIssueSummaries(t *testing.T) {
	f, app := newFake(t)
	var batches []int
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		n := len(vars) / 3
		batches = append(batches, n)
		data := map[string]any{}
		var errs []any
		for i := range n {
			alias := "i" + strconv.Itoa(i)
			if !strings.Contains(q, alias+": repository(owner: $o"+strconv.Itoa(i)) {
				t.Errorf("query has no alias %s", alias)
			}
			repo, num := vars["r"+strconv.Itoa(i)].(string), int(vars["n"+strconv.Itoa(i)].(float64))
			switch {
			case repo == "gone":
				data[alias] = map[string]any{"issue": nil}
				errs = append(errs, map[string]any{"type": "NOT_FOUND", "path": []any{alias, "issue"}, "message": "Could not resolve to an issue"})
			case repo == "refused":
				data[alias] = nil
				errs = append(errs, map[string]any{"type": "FORBIDDEN", "path": []any{alias}, "message": "Resource not accessible by integration"})
			default:
				if repo == "moved" {
					repo = "elsewhere"
				}
				data[alias] = map[string]any{"issue": map[string]any{
					"id": fmt.Sprintf("I_%d", num), "number": num, "state": "OPEN", "updatedAt": "2026-10-01T10:00:00Z",
					"repository": map[string]any{"name": repo, "visibility": "PUBLIC", "owner": map[string]any{"login": "datum-cloud"}},
					"labels":     map[string]any{"totalCount": 30, "nodes": []any{map[string]any{"name": "enhancement"}, map[string]any{"name": "ux"}}},
					"reactions":  map[string]any{"totalCount": num % 7},
				}}
			}
		}
		resp := map[string]any{"data": data}
		if len(errs) > 0 {
			resp["errors"] = errs
		}
		respond(w, resp)
	}
	refs := []IssueRef{{Org: "datum-cloud", Repo: "gone", Number: 1}, {Org: "datum-cloud", Repo: "refused", Number: 2}, {Org: "datum-cloud", Repo: "moved", Number: 3}}
	for i := range 147 {
		refs = append(refs, IssueRef{Org: "datum-cloud", Repo: "enhancements", Number: int32(i + 10)})
	}
	got, err := app.Client(7).IssueSummaries(context.Background(), refs)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(batches, []int{100, 50}) {
		t.Errorf("batches = %v, want [100 50]", batches)
	}
	if len(got) != 150 || got[0] != nil || got[1] != nil {
		t.Fatalf("IssueSummaries() = %d, first two %v %v; want 150 with the gone and refused ones nil", len(got), got[0], got[1])
	}
	if s := got[2]; s == nil || s.Ref.Repo != "elsewhere" {
		t.Errorf("transferred issue = %+v, want it answered from elsewhere", s)
	}
	want := IssueSummary{ID: "I_149", Ref: IssueRef{Org: "datum-cloud", Repo: "enhancements", Number: 149}, State: "open",
		UpdatedAt: time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC), Visibility: "public",
		Labels: []string{"enhancement", "ux"}, LabelCount: 30, ThumbsUp: 149 % 7}
	if s := got[142]; s == nil || !reflect.DeepEqual(*s, want) {
		t.Errorf("got[142] = %+v, want %+v", s, want)
	}

	// An error that isn't about one issue fails the read.
	f.graphql = func(w http.ResponseWriter, _ string, _ map[string]any) {
		respond(w, map[string]any{"errors": []any{map[string]any{"type": "INTERNAL", "message": "Something went wrong"}}})
	}
	if _, err := app.Client(7).IssueSummaries(context.Background(), refs[:1]); err == nil {
		t.Error("IssueSummaries() with a query error: want an error")
	}
}

// TestRepositories reads 100 repositories per query by alias, follows
// renames, and leaves a nil for a repository that isn't returned.
func TestRepositories(t *testing.T) {
	f, app := newFake(t)
	var batches []int
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		n := len(vars) / 2
		batches = append(batches, n)
		data := map[string]any{}
		var errs []any
		for i := range n {
			alias := "r" + strconv.Itoa(i)
			if !strings.Contains(q, alias+": repository(owner: $o"+strconv.Itoa(i)+", name: $r"+strconv.Itoa(i)+")") {
				t.Errorf("query has no alias %s", alias)
			}
			repo := vars["r"+strconv.Itoa(i)].(string)
			switch repo {
			case "gone":
				data[alias] = nil
				errs = append(errs, map[string]any{"type": "NOT_FOUND", "path": []any{alias}, "message": "Could not resolve to a Repository"})
			case "secret":
				data[alias] = map[string]any{"name": repo, "visibility": "PRIVATE", "owner": map[string]any{"login": "datum-cloud"}}
			case "old":
				data[alias] = map[string]any{"name": "new", "visibility": "PUBLIC", "owner": map[string]any{"login": "datum-cloud"}}
			default:
				data[alias] = map[string]any{"name": repo, "visibility": "PUBLIC", "owner": map[string]any{"login": "datum-cloud"}}
			}
		}
		resp := map[string]any{"data": data}
		if len(errs) > 0 {
			resp["errors"] = errs
		}
		respond(w, resp)
	}
	refs := []RepositoryRef{{Org: "datum-cloud", Repo: "gone"}, {Org: "datum-cloud", Repo: "secret"}, {Org: "datum-cloud", Repo: "old"}}
	for i := range 120 {
		refs = append(refs, RepositoryRef{Org: "datum-cloud", Repo: fmt.Sprintf("repo%d", i)})
	}
	got, err := app.Client(7).Repositories(context.Background(), refs)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(batches, []int{100, 23}) {
		t.Errorf("batches = %v, want [100 23]", batches)
	}
	if len(got) != len(refs) || got[0] != nil {
		t.Fatalf("Repositories() = %d, first %v; want %d with the gone one nil", len(got), got[0], len(refs))
	}
	if *got[1] != (Repository{Ref: RepositoryRef{Org: "datum-cloud", Repo: "secret"}, Visibility: "private"}) {
		t.Errorf("private repository = %+v", got[1])
	}
	if got[2].Ref.Repo != "new" {
		t.Errorf("renamed repository = %+v, want it answered as new", got[2])
	}
	if *got[122] != (Repository{Ref: RepositoryRef{Org: "datum-cloud", Repo: "repo119"}, Visibility: "public"}) {
		t.Errorf("got[122] = %+v", got[122])
	}

	f.graphql = func(w http.ResponseWriter, _ string, _ map[string]any) {
		respond(w, map[string]any{"errors": []any{map[string]any{"type": "INTERNAL", "message": "Something went wrong"}}})
	}
	if _, err := app.Client(7).Repositories(context.Background(), refs[:1]); err == nil {
		t.Error("Repositories() with a query error: want an error")
	}
}

// TestThumbsUp pages through an issue's 👍 newest first, so a long list
// keeps the newest, returns them oldest first, and leaves out deleted
// accounts.
func TestThumbsUp(t *testing.T) {
	f, app := newFake(t)
	at := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	var afters []any
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		if !strings.Contains(q, "content: THUMBS_UP") || !strings.Contains(q, "direction: DESC") {
			t.Errorf("query doesn't ask for 👍 newest first: %s", q)
		}
		if vars["repo"] == "gone" {
			respond(w, map[string]any{"data": map[string]any{"repository": nil},
				"errors": []any{map[string]any{"type": "NOT_FOUND", "message": "Could not resolve to a Repository"}}})
			return
		}
		afters = append(afters, vars["after"])
		page := map[string]any{"hasNextPage": vars["after"] == nil, "endCursor": "c1"}
		user, when := map[string]any{"login": "grace"}, at.Add(time.Hour)
		if vars["after"] != nil {
			user, when = map[string]any{"login": "ada"}, at
		}
		respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issue": map[string]any{
			"number": 9, "repository": map[string]any{"name": "enhancements", "owner": map[string]any{"login": "datum-cloud"}},
			"reactions": map[string]any{"totalCount": 3, "pageInfo": page, "nodes": []any{
				map[string]any{"createdAt": when.Format(time.RFC3339), "user": user},
				map[string]any{"createdAt": at.Format(time.RFC3339), "user": nil},
			}},
		}}}})
	}
	got, err := app.Client(7).ThumbsUp(context.Background(), "datum-cloud", "enhancements", 9)
	if err != nil {
		t.Fatal(err)
	}
	if len(afters) != 2 || afters[0] != nil || afters[1] != "c1" {
		t.Errorf("pages after %v, want nil then c1", afters)
	}
	want := []Reaction{{Login: "ada", At: at}, {Login: "grace", At: at.Add(time.Hour)}}
	if got.Total != 3 || !slices.Equal(got.Users, want) || got.Ref.Number != 9 {
		t.Errorf("ThumbsUp() = %+v, want 3 in all and %v", got, want)
	}
	if _, err := app.Client(7).ThumbsUp(context.Background(), "datum-cloud", "gone", 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("ThumbsUp(gone) = %v, want ErrNotFound", err)
	}
}

func TestWork(t *testing.T) {
	f, app := newFake(t)
	repo := func(org, name, vis string) map[string]any {
		return map[string]any{"name": name, "visibility": vis, "owner": map[string]any{"login": org}}
	}
	pr := func(org, name string, n int, state, vis string) map[string]any {
		return map[string]any{"number": n, "url": fmt.Sprintf("https://github.com/%s/%s/pull/%d", org, name, n), "title": "PR", "state": state, "repository": repo(org, name, vis)}
	}
	f.graphql = func(w http.ResponseWriter, q string, vars map[string]any) {
		if vars["subIssues"] != (vars["number"] != float64(3)) {
			t.Errorf("subIssues = %v for issue %v", vars["subIssues"], vars["number"])
		}
		for _, want := range []string{"subIssues(first: 50) @include(if: $subIssues)", "closedByPullRequestsReferences(first: 10, includeClosedPrs: true)"} {
			if !strings.Contains(q, want) {
				t.Errorf("query doesn't ask for %s: %s", want, q)
			}
		}
		switch vars["number"] {
		case float64(912):
			respond(w, map[string]any{
				"data": map[string]any{"repository": map[string]any{"issue": map[string]any{
					"number": 912, "url": "https://github.com/datum-cloud/enhancements/issues/912",
					"repository":                     repo("datum-cloud", "enhancements", "PUBLIC"),
					"closedByPullRequestsReferences": map[string]any{"totalCount": 1, "nodes": []any{pr("datum-cloud", "enhancements", 950, "MERGED", "PUBLIC")}},
					"subIssues": map[string]any{"totalCount": 3, "nodes": []any{
						map[string]any{
							"id": "I_311", "number": 311, "url": "https://github.com/datum-cloud/compute/issues/311", "title": "BMC inventory API",
							"state": "OPEN", "stateReason": nil, "repository": repo("datum-cloud", "compute", "PUBLIC"),
							"projectItems": map[string]any{"nodes": []any{
								map[string]any{"project": map[string]any{"number": 22, "owner": map[string]any{"login": "datum-cloud"}}, "status": map[string]any{"name": "In progress"}},
							}},
							"closedByPullRequestsReferences": map[string]any{"totalCount": 2, "nodes": []any{
								pr("datum-cloud", "compute", 318, "OPEN", "PUBLIC"), nil,
							}},
						},
						nil,
						map[string]any{
							"id": "I_7", "number": 7, "url": "https://github.com/milo-os/secret/issues/7", "title": "Hidden",
							"state": "CLOSED", "stateReason": "COMPLETED", "repository": repo("milo-os", "secret", "PRIVATE"),
							"projectItems": map[string]any{"nodes": []any{}}, "closedByPullRequestsReferences": map[string]any{"nodes": []any{}},
						},
					}},
				}}},
				"errors": []any{
					map[string]any{"type": "FORBIDDEN", "path": []any{"repository", "issue", "subIssues", "nodes", 1}, "message": "Resource not accessible by integration"},
					map[string]any{"type": "FORBIDDEN", "path": []any{"repository", "issue", "subIssues", "nodes", 0, "closedByPullRequestsReferences", "nodes", 1}, "message": "Resource not accessible by integration"},
				},
			})
		case float64(1):
			respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issue": nil}},
				"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []any{"repository", "issue"}, "message": "Could not resolve to an Issue"}}})
		case float64(4), float64(5):
			// A sub-issue or a closing pull request GitHub failed to
			// answer for, rather than refused.
			path := []any{"repository", "issue", "subIssues", "nodes", 0}
			if vars["number"] == float64(5) {
				path = []any{"repository", "issue", "closedByPullRequestsReferences", "nodes", 0}
			}
			respond(w, map[string]any{
				"data": map[string]any{"repository": map[string]any{"issue": map[string]any{
					"number": 4, "repository": repo("datum-cloud", "enhancements", "PUBLIC"),
					"closedByPullRequestsReferences": map[string]any{"totalCount": 1, "nodes": []any{nil}},
					"subIssues":                      map[string]any{"totalCount": 1, "nodes": []any{nil}},
				}}},
				"errors": []any{map[string]any{"type": "SERVICE_UNAVAILABLE", "path": path, "message": "try again"}},
			})
		case float64(3):
			respond(w, map[string]any{"data": map[string]any{"repository": map[string]any{"issue": map[string]any{
				"number": 3, "repository": repo("datum-cloud", "enhancements", "PUBLIC"),
				"closedByPullRequestsReferences": map[string]any{"totalCount": 0, "nodes": []any{}},
			}}}})
		default:
			// An error about a whole list: an empty list would read as no
			// work.
			respond(w, map[string]any{
				"data": map[string]any{"repository": map[string]any{"issue": map[string]any{
					"number": 2, "repository": repo("datum-cloud", "enhancements", "PUBLIC"), "subIssues": nil,
				}}},
				"errors": []any{map[string]any{"type": "SERVICE_UNAVAILABLE", "path": []any{"repository", "issue", "subIssues"}, "message": "try again"}},
			})
		}
	}
	ctx := context.Background()
	c := app.Client(7)
	w, err := c.Work(ctx, "datum-cloud", "enhancements", 912, "", true)
	if err != nil {
		t.Fatal(err)
	}
	want := &Work{
		Ref: IssueRef{Org: "datum-cloud", Repo: "enhancements", Number: 912},
		SubIssues: []SubIssue{{
			ID: "I_311", Ref: IssueRef{Org: "datum-cloud", Repo: "compute", Number: 311},
			URL: "https://github.com/datum-cloud/compute/issues/311", Title: "BMC inventory API",
			State: "open", Visibility: "public",
			ProjectItems: []ProjectItem{{Owner: "datum-cloud", Number: 22, Status: "In progress"}},
			PullRequests: []PullRequest{{Ref: IssueRef{Org: "datum-cloud", Repo: "compute", Number: 318}, URL: "https://github.com/datum-cloud/compute/pull/318", Title: "PR", State: "open", Visibility: "public"}},
		}, {
			ID: "I_7", Ref: IssueRef{Org: "milo-os", Repo: "secret", Number: 7},
			URL: "https://github.com/milo-os/secret/issues/7", Title: "Hidden",
			State: "closed", StateReason: "completed", Visibility: "private",
		}},
		PullRequests: []PullRequest{{Ref: IssueRef{Org: "datum-cloud", Repo: "enhancements", Number: 950}, URL: "https://github.com/datum-cloud/enhancements/pull/950", Title: "PR", State: "merged", Visibility: "public"}},
	}
	if !reflect.DeepEqual(w, want) {
		t.Errorf("Work() =\n%+v\nwant\n%+v", w, want)
	}
	if _, err := c.Work(ctx, "datum-cloud", "enhancements", 1, "", true); !errors.Is(err, ErrNotFound) {
		t.Errorf("Work(1) error = %v, want ErrNotFound", err)
	}
	if w, err := c.Work(ctx, "datum-cloud", "enhancements", 3, "", false); err != nil || w.Ref.Number != 3 || len(w.SubIssues) != 0 {
		t.Errorf("Work(3) = %+v, %v; want no work", w, err)
	}
	if _, err := c.Work(ctx, "datum-cloud", "enhancements", 2, "", true); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Work(2) error = %v, want an error that isn't ErrNotFound", err)
	}
	for _, n := range []int32{4, 5} {
		if w, err := c.Work(ctx, "datum-cloud", "enhancements", n, "", true); err == nil {
			t.Errorf("Work(%d) = %+v, want an error: leaving the item out would change the totals", n, w)
		}
	}
}
