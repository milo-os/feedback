package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/client-go/rest"
)

const (
	userPrefix = "/apis/iam.miloapis.com/v1alpha1/users/"
	alice      = "alice-id"
	aliceToken = "alice-token"
)

// request is one request the fake Milo received.
type request struct {
	Method, Path, Auth, UserAgent string
	Body                          map[string]any
}

// fakeMilo stands in for Milo: who each token is, the posts, and each
// person's votes, follows, feedback and reports in their own context.
type fakeMilo struct {
	mu sync.Mutex
	// users maps a bearer token to the user it is.
	users map[string]string
	posts map[string]string // name -> JSON
	// searchResults are the post names search returns, best first.
	searchResults []string
	searchStatus  int
	votes         map[string]bool // "<post>.<user>"
	follows       map[string]string
	submissions   []map[string]any
	reports       []map[string]any
	// failWrites answers every create with this status.
	failWrites  int
	failMessage string
	requests    []request
}

func newFakeMilo() *fakeMilo {
	return &fakeMilo{
		users: map[string]string{aliceToken: alice, "bob-token": "bob-id"},
		posts: map[string]string{
			"datum-cloud.enhancements.913": `{"metadata":{"name":"datum-cloud.enhancements.913"},"status":{
				"title":"Wildcard hostnames on load balancers","summary":"Let *.example.com reach one load balancer.",
				"bodyHTML":"<p>Let <code>*.example.com</code> reach one load balancer.</p><ul><li>Certificates</li><li>Routing</li></ul>",
				"state":"in-progress","categories":["deliver"],"votes":{"total":12,"datum":9},
				"github":{"org":"datum-cloud","repository":"enhancements","number":913,"url":"https://github.com/datum-cloud/enhancements/issues/913","state":"open","updatedAt":"2026-12-01T10:00:00Z"},
				"delivery":{"stage":"picked-up","history":[{"stage":"requested","at":"2026-10-01T09:00:00Z"},{"stage":"picked-up","at":"2026-12-10T09:00:00Z","cause":"A pull request was opened"}],
					"work":{"total":2,"done":1,"items":[{"kind":"issue","ref":"datum-cloud/alb#4","title":"Wildcard certificates","state":"closed","url":"https://github.com/datum-cloud/alb/issues/4"}]}}}}`,
			"datum-cloud.enhancements.700": `{"metadata":{"name":"datum-cloud.enhancements.700"},"status":{
				"title":"Custom hostnames","state":"shipped","votes":{"total":30},"delivery":{"stage":"released"}}}`,
			"datum-cloud.enhancements.701": `{"metadata":{"name":"datum-cloud.enhancements.701"},"status":{
				"title":"Wildcard hostnames on gateways","state":"shipped","votes":{"total":8},"delivery":{"stage":"released"}}}`,
			"datum-cloud.enhancements.650": `{"metadata":{"name":"datum-cloud.enhancements.650"},"status":{
				"title":"Wildcard hostnames, the old idea","state":"closed","votes":{"total":1}}}`,
			"datum-cloud.enhancements.800": `{"metadata":{"name":"datum-cloud.enhancements.800"},"status":{
				"title":"Wildcards, again","state":"closed","mergedInto":"datum-cloud.enhancements.913"}}`,
		},
		votes:   map[string]bool{},
		follows: map[string]string{},
	}
}

func (f *fakeMilo) seen() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]request(nil), f.requests...)
}

// wrote lists the requests that changed something.
func (f *fakeMilo) wrote() []request {
	var out []request
	for _, r := range f.seen() {
		if r.Method != http.MethodGet && !strings.HasSuffix(r.Path, "/selfsubjectreviews") && !strings.HasSuffix(r.Path, "/resourcesearchqueries") {
			out = append(out, r)
		}
	}
	return out
}

func status(w http.ResponseWriter, code int, message string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"message": message})
}

func (f *fakeMilo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.requests = append(f.requests, request{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), UserAgent: r.Header.Get("User-Agent"), Body: body})
	w.Header().Set("Content-Type", "application/json")

	user, known := f.users[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if !known {
		status(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if r.URL.Path == "/apis/authentication.k8s.io/v1/selfsubjectreviews" {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{"userInfo": map[string]any{"uid": user}}})
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, userPrefix+user+"/control-plane")
	if !ok {
		// Someone else's context, or the platform's.
		status(w, http.StatusForbidden, "forbidden")
		return
	}
	if rest == searchAPI+"/resourcesearchqueries" {
		if f.searchStatus != 0 {
			status(w, f.searchStatus, "search failed")
			return
		}
		results := []map[string]any{}
		for _, name := range f.searchResults {
			results = append(results, map[string]any{"resource": map[string]any{"metadata": map[string]any{"name": name}}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{"results": results}})
		return
	}
	resource, name, _ := strings.Cut(strings.TrimPrefix(rest, feedbackAPI+"/"), "/")
	switch {
	case resource == "posts" && r.Method == http.MethodGet && name != "":
		post, ok := f.posts[name]
		if !ok {
			status(w, http.StatusNotFound, "not found")
			return
		}
		_, _ = io.WriteString(w, post)
	case (resource == "votes" || resource == "subscriptions") && r.Method == http.MethodGet && name == "":
		items := []map[string]any{}
		add := func(key, reason string) {
			post, owner, _ := cutLast(key, ".")
			if owner == user {
				items = append(items, map[string]any{
					"metadata": map[string]any{"name": key, "creationTimestamp": "2026-12-01T00:00:00Z"},
					"spec":     map[string]any{"postRef": map[string]any{"name": post}, "userRef": map[string]any{"name": owner}, "reason": reason},
				})
			}
		}
		if resource == "votes" {
			for key := range f.votes {
				add(key, "")
			}
		} else {
			for key, reason := range f.follows {
				add(key, reason)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	case (resource == "votes" || resource == "subscriptions") && r.Method == http.MethodGet:
		_, has := f.follows[name]
		if resource == "votes" {
			has = f.votes[name]
		}
		if !has {
			status(w, http.StatusNotFound, "not found")
			return
		}
		_, _ = io.WriteString(w, `{}`)
	case resource == "votes" && r.Method == http.MethodPost:
		key := body["metadata"].(map[string]any)["name"].(string)
		if f.failWrites != 0 {
			status(w, f.failWrites, f.failMessage)
			return
		}
		if f.votes[key] {
			status(w, http.StatusConflict, "already exists")
			return
		}
		f.votes[key] = true
		f.follows[key] = "voted"
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{}`)
	case resource == "votes" && r.Method == http.MethodDelete:
		if !f.votes[name] {
			status(w, http.StatusNotFound, "not found")
			return
		}
		delete(f.votes, name)
		_, _ = io.WriteString(w, `{}`)
	case (resource == "submissions" || resource == "securityreports") && r.Method == http.MethodGet:
		items := f.submissions
		if resource == "securityreports" {
			items = f.reports
		}
		if items == nil {
			items = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	case (resource == "submissions" || resource == "securityreports") && r.Method == http.MethodPost:
		if f.failWrites != 0 {
			status(w, f.failWrites, f.failMessage)
			return
		}
		prefix := body["metadata"].(map[string]any)["generateName"].(string)
		created := map[string]any{
			"metadata": map[string]any{"name": fmt.Sprintf("%sx%d", prefix, len(f.submissions)+len(f.reports)+1), "creationTimestamp": "2026-12-17T12:00:00Z"},
			"spec":     body["spec"],
		}
		if resource == "submissions" {
			f.submissions = append(f.submissions, created)
		} else {
			f.reports = append(f.reports, created)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(created)
	default:
		status(w, http.StatusNotFound, "no such route in the fake: "+r.Method+" "+r.URL.Path)
	}
}

func cutLast(s, sep string) (string, string, bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

type headerTransport struct{ headers map[string]string }

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.headers {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// env is one server under test, in front of a fake Milo.
type env struct {
	milo    *fakeMilo
	url     string
	clock   *time.Time
	metrics *Metrics
}

func setup(t *testing.T) *env {
	t.Helper()
	fake := newFakeMilo()
	miloServer := httptest.NewServer(fake)
	t.Cleanup(miloServer.Close)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	e := &env{milo: fake, clock: &now, metrics: NewMetrics(prometheus.NewRegistry())}
	handler, err := NewHandler(Options{
		// The bearer token here is the server's own; no request may carry it.
		BaseConfig: &rest.Config{Host: miloServer.URL, BearerToken: "server-own-token"},
		Version:    "v1.2.3",
		Metrics:    e.metrics,
		Now:        func() time.Time { return *e.clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	e.url = server.URL
	return e
}

func (e *env) session(t *testing.T, path string, headers map[string]string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   e.url + path,
		HTTPClient: &http.Client{Transport: headerTransport{headers: headers}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

var asAlice = map[string]string{"Authorization": "Bearer " + aliceToken, ProjectHeader: "web"}

// call runs a tool and returns its text and whether it was an error.
func call(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

// ok runs a tool that must succeed and decodes what it returned.
func ok[T any](t *testing.T, session *mcp.ClientSession, name string, args map[string]any) T {
	t.Helper()
	text, isErr := call(t, session, name, args)
	if isErr {
		t.Fatalf("%s failed: %s", name, text)
	}
	var out T
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s returned %q: %v", name, text, err)
	}
	return out
}

func (e *env) calls(tool, result string) float64 {
	return testutil.ToFloat64(e.metrics.calls.WithLabelValues(tool, result))
}

func TestEachEndpointOffersItsOwnTools(t *testing.T) {
	e := setup(t)
	for path, want := range map[string][]string{MCPPath: FeedbackTools, SecurityMCPPath: SecurityTools} {
		res, err := e.session(t, path, asAlice).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tool := range res.Tools {
			got = append(got, tool.Name)
		}
		if fmt.Sprint(sorted(got)) != fmt.Sprint(sorted(want)) {
			t.Errorf("%s offers %v, want %v", path, got, want)
		}
	}
}

func sorted(s []string) []string {
	out := append([]string(nil), s...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func TestToolsSayWhatTheyChange(t *testing.T) {
	e := setup(t)
	readOnly := map[string]bool{
		MCPPath + " " + ToolSearch: true, MCPPath + " " + ToolGet: true, MCPPath + " " + ToolMine: true,
		SecurityMCPPath + " " + ToolSecurityMine: true,
	}
	for _, path := range []string{MCPPath, SecurityMCPPath} {
		res, err := e.session(t, path, asAlice).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range res.Tools {
			if tool.Annotations == nil {
				t.Fatalf("%s %s has no annotations", path, tool.Name)
			}
			if got, want := tool.Annotations.ReadOnlyHint, readOnly[path+" "+tool.Name]; got != want {
				t.Errorf("%s %s: read-only is %v, want %v", path, tool.Name, got, want)
			}
		}
	}
}

// The routing between the two tracks lives in the descriptions, which is all
// the model has to go on.
func TestDescriptionsRouteSecurityProblemsToTheSecurityTeam(t *testing.T) {
	e := setup(t)
	describe := func(path, name string) string {
		res, err := e.session(t, path, asAlice).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range res.Tools {
			if tool.Name == name {
				return tool.Description
			}
		}
		t.Fatalf("%s has no %s", path, name)
		return ""
	}
	submit := describe(MCPPath, ToolSubmit)
	for _, want := range []string{"security__report", "vulnerability", "confirm in a message of their own", "sends nothing", "Never put passwords, tokens or keys"} {
		if !strings.Contains(submit, want) {
			t.Errorf("submit's description doesn't say %q:\n%s", want, submit)
		}
	}
	report := describe(SecurityMCPPath, ToolSecurityReport)
	for _, want := range []string{"Never include credentials", "other customers", "confirm in a message of their own", "files nothing", "never compared with public posts"} {
		if !strings.Contains(report, want) {
			t.Errorf("report's description doesn't say %q:\n%s", want, report)
		}
	}
}

func TestEveryRequestIsMadeAsTheCallerInTheirOwnContext(t *testing.T) {
	e := setup(t)
	e.milo.searchResults = []string{"datum-cloud.enhancements.913"}
	s := e.session(t, MCPPath, asAlice)
	ok[searchOut](t, s, ToolSearch, map[string]any{"query": "wildcard"})
	ok[mineOut](t, s, ToolMine, nil)
	ok[voteOut](t, s, ToolVote, map[string]any{"post": "datum-cloud.enhancements.913"})

	seen := e.milo.seen()
	if len(seen) == 0 {
		t.Fatal("nothing reached Milo")
	}
	for _, r := range seen {
		if r.Auth != "Bearer "+aliceToken {
			t.Errorf("%s %s was sent as %q, not as the caller", r.Method, r.Path, r.Auth)
		}
		if !strings.HasPrefix(r.UserAgent, "datum-feedback-mcp/v1.2.3") {
			t.Errorf("%s %s has User-Agent %q", r.Method, r.Path, r.UserAgent)
		}
		if !strings.HasSuffix(r.Path, "/selfsubjectreviews") && !strings.HasPrefix(r.Path, userPrefix+alice+"/control-plane/") {
			t.Errorf("%s %s isn't in the caller's own context", r.Method, r.Path)
		}
	}
}

func TestARequestWithoutATokenNeverReachesMilo(t *testing.T) {
	e := setup(t)
	s := e.session(t, MCPPath, map[string]string{ProjectHeader: "web"})
	text, isErr := call(t, s, ToolMine, nil)
	if !isErr || !strings.Contains(text, "did not forward the user's identity") || !strings.Contains(text, "signing in again will not help") {
		t.Errorf("got %v %q", isErr, text)
	}
	if seen := e.milo.seen(); len(seen) != 0 {
		t.Errorf("Milo was called without a caller: %+v", seen)
	}
	if got := e.calls(ToolMine, resultError); got != 1 {
		t.Errorf("error calls = %v, want 1", got)
	}
}

func TestAnExpiredSessionSaysToSignInAgain(t *testing.T) {
	e := setup(t)
	s := e.session(t, MCPPath, map[string]string{"Authorization": "Bearer nobody"})
	text, isErr := call(t, s, ToolMine, nil)
	if !isErr || !strings.Contains(text, "sign in again") {
		t.Errorf("got %v %q", isErr, text)
	}
}

func TestSearchReturnsPostsBestFirstWithTheCallersVotes(t *testing.T) {
	e := setup(t)
	e.milo.searchResults = []string{"datum-cloud.enhancements.700", "datum-cloud.enhancements.913", "datum-cloud.gone.1"}
	e.milo.votes["datum-cloud.enhancements.913."+alice] = true
	e.milo.votes["datum-cloud.enhancements.700.bob-id"] = true
	out := ok[searchOut](t, e.session(t, MCPPath, asAlice), ToolSearch, map[string]any{"query": "  wildcard   hostnames ", "limit": 99})

	if len(out.Posts) != 2 {
		t.Fatalf("got %d posts, want the two that exist: %+v", len(out.Posts), out.Posts)
	}
	first, second := out.Posts[0], out.Posts[1]
	if first.Name != "datum-cloud.enhancements.700" || first.Status != "shipped" || first.YouVoted || first.DeliveryStage != "released" {
		t.Errorf("first = %+v", first)
	}
	if second.Name != "datum-cloud.enhancements.913" || !second.YouVoted || second.Votes != 12 || second.Status != "in-progress" ||
		second.DeliveryStage != "picked-up" || second.URL != "https://github.com/datum-cloud/enhancements/issues/913" ||
		second.Title != "Wildcard hostnames on load balancers" {
		t.Errorf("second = %+v", second)
	}
	for _, r := range e.milo.seen() {
		if strings.HasSuffix(r.Path, "/resourcesearchqueries") {
			spec := r.Body["spec"].(map[string]any)
			if spec["query"] != "wildcard hostnames" || spec["limit"] != float64(maxSearchLimit) {
				t.Errorf("search asked for %v", spec)
			}
			target := spec["targetResources"].([]any)[0].(map[string]any)
			if target["kind"] != "Post" || target["group"] != "feedback.miloapis.com" {
				t.Errorf("search targeted %v", target)
			}
		}
	}
}

func TestSearchWithNothingToLookForIsRefused(t *testing.T) {
	e := setup(t)
	text, isErr := call(t, e.session(t, MCPPath, asAlice), ToolSearch, map[string]any{"query": "   "})
	if !isErr || !strings.Contains(text, "query is required") {
		t.Errorf("got %v %q", isErr, text)
	}
	if len(e.milo.seen()) != 0 {
		t.Error("an empty search reached Milo")
	}
}

func TestSearchSaysWhenNothingMatched(t *testing.T) {
	e := setup(t)
	out := ok[searchOut](t, e.session(t, MCPPath, asAlice), ToolSearch, map[string]any{"query": "teleport"})
	if out.Posts == nil || len(out.Posts) != 0 || !strings.Contains(out.Note, "No posts matched") {
		t.Errorf("got %+v", out)
	}
}

func TestSearchFailuresAreWordedForThePerson(t *testing.T) {
	for status, want := range map[int]string{
		http.StatusForbidden:           "Search isn't available to this account yet",
		http.StatusServiceUnavailable:  "isn't available right now",
		http.StatusInternalServerError: "isn't available right now",
	} {
		e := setup(t)
		e.milo.searchStatus = status
		text, isErr := call(t, e.session(t, MCPPath, asAlice), ToolSearch, map[string]any{"query": "x"})
		if !isErr || !strings.Contains(text, want) {
			t.Errorf("%d: got %v %q", status, isErr, text)
		}
	}
}

func TestGetShowsThePostInFull(t *testing.T) {
	e := setup(t)
	e.milo.votes["datum-cloud.enhancements.913."+alice] = true
	e.milo.follows["datum-cloud.enhancements.913."+alice] = "voted"
	// The GitHub issue names the same post.
	for _, name := range []string{"datum-cloud.enhancements.913", "datum-cloud/enhancements#913", "https://github.com/Datum-Cloud/enhancements/issues/913"} {
		out := ok[postDetail](t, e.session(t, MCPPath, asAlice), ToolGet, map[string]any{"post": name})
		if out.Name != "datum-cloud.enhancements.913" || !out.YouVoted || !out.YouFollow {
			t.Fatalf("%s: got %+v", name, out)
		}
		if want := "Let *.example.com reach one load balancer.\n- Certificates\n- Routing"; out.Body != want {
			t.Errorf("body = %q, want %q", out.Body, want)
		}
		if out.Summary != "" {
			t.Errorf("the summary repeats the body: %q", out.Summary)
		}
		d := out.Delivery
		if d == nil || d.Stage != "picked-up" || len(d.History) != 2 || d.History[1].Cause != "A pull request was opened" ||
			d.History[1].At != "2026-12-10T09:00:00Z" || d.WorkTotal != 2 || d.WorkDone != 1 || len(d.Work) != 1 || d.Work[0].Ref != "datum-cloud/alb#4" {
			t.Errorf("delivery = %+v", d)
		}
	}
}

func TestTextIsNotEscapedForAWebPage(t *testing.T) {
	e := setup(t)
	e.milo.posts["datum-cloud.enhancements.5"] = `{"metadata":{"name":"datum-cloud.enhancements.5"},"status":{"title":"Health & readiness <probes>","state":"none"}}`
	text, isErr := call(t, e.session(t, MCPPath, asAlice), ToolGet, map[string]any{"post": "datum-cloud.enhancements.5"})
	if isErr || !strings.Contains(text, `"title": "Health & readiness <probes>"`) {
		t.Errorf("got %v %s", isErr, text)
	}
}

func TestGetSaysWhenThePersonHasNotVotedOrFollowed(t *testing.T) {
	e := setup(t)
	// Someone else's vote and follow aren't theirs.
	e.milo.votes["datum-cloud.enhancements.913.bob-id"] = true
	e.milo.follows["datum-cloud.enhancements.913.bob-id"] = "voted"
	out := ok[postDetail](t, e.session(t, MCPPath, asAlice), ToolGet, map[string]any{"post": "datum-cloud.enhancements.913"})
	if out.YouVoted || out.YouFollow {
		t.Errorf("got voted=%v follow=%v", out.YouVoted, out.YouFollow)
	}
}

func TestAPostThatIsNotThereOrNotAPostIsRefused(t *testing.T) {
	e := setup(t)
	s := e.session(t, MCPPath, asAlice)
	for _, tool := range []string{ToolGet, ToolVote} {
		text, isErr := call(t, s, tool, map[string]any{"post": "datum-cloud.enhancements.1"})
		if !isErr || !strings.Contains(text, "no post named datum-cloud.enhancements.1") {
			t.Errorf("%s: got %v %q", tool, isErr, text)
		}
	}
	for _, tool := range []string{ToolGet, ToolVote, ToolUnvote} {
		for _, bad := range []string{"", "wildcards", "../../votes", "datum-cloud.enhancements.913/../x"} {
			before := len(e.milo.seen())
			text, isErr := call(t, s, tool, map[string]any{"post": bad})
			if !isErr || !strings.Contains(text, "isn't a post") {
				t.Errorf("%s %q: got %v %q", tool, bad, isErr, text)
			}
			if len(e.milo.seen()) != before {
				t.Errorf("%s %q reached Milo", tool, bad)
			}
		}
	}
	if len(e.milo.wrote()) != 0 {
		t.Errorf("something was written: %+v", e.milo.wrote())
	}
}

func TestVoteVotesOnceAsThePerson(t *testing.T) {
	e := setup(t)
	s := e.session(t, MCPPath, asAlice)
	out := ok[voteOut](t, s, ToolVote, map[string]any{"post": "datum-cloud/enhancements#913"})
	if !out.YouVoted || out.Title != "Wildcard hostnames on load balancers" || !strings.Contains(out.Note, "follow this post now") {
		t.Errorf("got %+v", out)
	}
	wrote := e.milo.wrote()
	if len(wrote) != 1 || wrote[0].Method != http.MethodPost || !strings.HasSuffix(wrote[0].Path, "/votes") {
		t.Fatalf("wrote %+v", wrote)
	}
	body := wrote[0].Body
	spec := body["spec"].(map[string]any)
	if body["kind"] != "Vote" || body["metadata"].(map[string]any)["name"] != "datum-cloud.enhancements.913."+alice ||
		spec["postRef"].(map[string]any)["name"] != "datum-cloud.enhancements.913" || spec["source"] != "patch" {
		t.Errorf("vote = %v", body)
	}
	// Whose vote it is comes from Milo, never from this server.
	if _, set := spec["userRef"]; set {
		t.Errorf("the vote names its own user: %v", spec)
	}

	again := ok[voteOut](t, s, ToolVote, map[string]any{"post": "datum-cloud.enhancements.913"})
	if !again.YouVoted || !strings.Contains(again.Note, "already voted") {
		t.Errorf("second vote = %+v", again)
	}
	if !e.milo.votes["datum-cloud.enhancements.913."+alice] || len(e.milo.votes) != 1 {
		t.Errorf("votes = %v", e.milo.votes)
	}
}

func TestVoteSendsADuplicatesVotersToThePostItWasMergedInto(t *testing.T) {
	e := setup(t)
	text, isErr := call(t, e.session(t, MCPPath, asAlice), ToolVote, map[string]any{"post": "datum-cloud.enhancements.800"})
	if !isErr || !strings.Contains(text, "duplicate of datum-cloud.enhancements.913") {
		t.Errorf("got %v %q", isErr, text)
	}
	if len(e.milo.wrote()) != 0 {
		t.Errorf("a vote was written: %+v", e.milo.wrote())
	}
}

func TestVoteRefusalsFromMiloAreShownWithoutTheWebhookPrefix(t *testing.T) {
	e := setup(t)
	e.milo.failWrites = http.StatusForbidden
	e.milo.failMessage = `admission webhook "vvote.feedback.miloapis.com" denied the request: closed posts can't be voted for`
	text, isErr := call(t, e.session(t, MCPPath, asAlice), ToolVote, map[string]any{"post": "datum-cloud.enhancements.913"})
	if !isErr || text != "closed posts can't be voted for" {
		t.Errorf("got %v %q", isErr, text)
	}
	if got := e.calls(ToolVote, resultRefused); got != 1 {
		t.Errorf("refused calls = %v, want 1", got)
	}
}

func TestUnvoteTakesOnlyThePersonsOwnVoteOff(t *testing.T) {
	e := setup(t)
	e.milo.votes["datum-cloud.enhancements.913."+alice] = true
	e.milo.votes["datum-cloud.enhancements.913.bob-id"] = true
	s := e.session(t, MCPPath, asAlice)
	out := ok[voteOut](t, s, ToolUnvote, map[string]any{"post": "datum-cloud.enhancements.913"})
	if out.YouVoted || !strings.Contains(out.Note, "vote is removed. They still follow the post") {
		t.Errorf("got %+v", out)
	}
	if e.milo.votes["datum-cloud.enhancements.913."+alice] || !e.milo.votes["datum-cloud.enhancements.913.bob-id"] {
		t.Errorf("votes = %v", e.milo.votes)
	}
	again := ok[voteOut](t, s, ToolUnvote, map[string]any{"post": "datum-cloud.enhancements.913"})
	if !strings.Contains(again.Note, "hadn't voted") {
		t.Errorf("second unvote = %+v", again)
	}
}

func TestMineListsWhatThePersonSentAndFollows(t *testing.T) {
	e := setup(t)
	e.milo.submissions = []map[string]any{
		{"metadata": map[string]any{"name": "sub-old", "creationTimestamp": "2026-11-01T08:00:00Z"},
			"spec":   map[string]any{"kind": "idea", "title": "Wildcards please", "body": "private details"},
			"status": map[string]any{"phase": "Merged", "postRef": map[string]any{"name": "datum-cloud.enhancements.913"}}},
		{"metadata": map[string]any{"name": "sub-new", "creationTimestamp": "2026-12-16T08:00:00Z"},
			"spec": map[string]any{"kind": "bug", "title": "Status is vague", "body": "more private details"}},
		{"metadata": map[string]any{"name": "sub-no", "creationTimestamp": "2026-11-20T08:00:00Z"},
			"spec":   map[string]any{"kind": "other", "title": "Make it purple", "body": "x"},
			"status": map[string]any{"phase": "Rejected", "reason": "Not something we plan to do."}},
	}
	e.milo.follows["datum-cloud.enhancements.913."+alice] = "merged"
	e.milo.follows["datum-cloud.enhancements.700."+alice] = "voted"
	e.milo.follows["datum-cloud.hidden.5."+alice] = "voted"
	e.milo.follows["datum-cloud.enhancements.650.bob-id"] = "voted"
	e.milo.votes["datum-cloud.enhancements.700."+alice] = true

	text, isErr := call(t, e.session(t, MCPPath, asAlice), ToolMine, nil)
	if isErr {
		t.Fatal(text)
	}
	if strings.Contains(text, "private details") {
		t.Errorf("mine repeats the bodies of what was sent:\n%s", text)
	}
	var out mineOut
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.FeedbackYouSent) != 3 {
		t.Fatalf("sent = %+v", out.FeedbackYouSent)
	}
	newest, rejected, merged := out.FeedbackYouSent[0], out.FeedbackYouSent[1], out.FeedbackYouSent[2]
	if newest.Name != "sub-new" || newest.Review != "in review" || newest.Sent != "2026-12-16" || newest.Kind != "bug" {
		t.Errorf("newest = %+v", newest)
	}
	if rejected.Name != "sub-no" || rejected.Review != "not accepted" || rejected.Reason != "Not something we plan to do." {
		t.Errorf("rejected = %+v", rejected)
	}
	if merged.Name != "sub-old" || merged.Review != "merged into an existing post" || merged.Post != "datum-cloud.enhancements.913" {
		t.Errorf("merged = %+v", merged)
	}

	// The hidden post they follow is left out; someone else's follow never shows.
	if len(out.PostsYouFollow) != 2 {
		t.Fatalf("follows = %+v", out.PostsYouFollow)
	}
	byName := map[string]followedOut{}
	for _, f := range out.PostsYouFollow {
		byName[f.Name] = f
	}
	wild, custom := byName["datum-cloud.enhancements.913"], byName["datum-cloud.enhancements.700"]
	if wild.DeliveryStage != "picked-up" || wild.LastChange != "2026-12-10" || wild.Why != "merged" || wild.YouVoted {
		t.Errorf("wildcards = %+v", wild)
	}
	if custom.Status != "shipped" || !custom.YouVoted || custom.Why != "voted" {
		t.Errorf("custom hostnames = %+v", custom)
	}
}

func TestMineSaysWhenThereIsNothing(t *testing.T) {
	e := setup(t)
	out := ok[mineOut](t, e.session(t, MCPPath, asAlice), ToolMine, nil)
	if out.FeedbackYouSent == nil || out.PostsYouFollow == nil || len(out.Notes) != 1 || !strings.Contains(out.Notes[0], "haven't sent any feedback") {
		t.Errorf("got %+v", out)
	}
}

func TestHealthz(t *testing.T) {
	e := setup(t)
	res, err := http.Get(e.url + HealthzPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Errorf("status = %d", res.StatusCode)
	}
}

func TestCheckBaseConfig(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")
	for host, wantErr := range map[string]string{
		"":                             "endpoint is empty",
		"https://milo.example":         "",
		"milo.example:6443":            "",
		"https://user:pw@milo.example": "bare address",
		"https://milo.example?x=1":     "bare address",
		"https://milo.example/apis/x":  "already has a path",
		"https://10.0.0.1:443":         "this cluster's own API server",
	} {
		err := CheckBaseConfig(&rest.Config{Host: host})
		switch {
		case wantErr == "" && err != nil:
			t.Errorf("%q: unexpected error %v", host, err)
		case wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)):
			t.Errorf("%q: got %v, want an error about %q", host, err, wantErr)
		}
	}
	if _, err := NewHandler(Options{BaseConfig: &rest.Config{}}); err == nil {
		t.Error("a handler was built without a Milo endpoint")
	}
}
