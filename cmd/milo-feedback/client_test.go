// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

const (
	testUser = "312983457298312345"
	userBase = "/apis/iam.miloapis.com/v1alpha1/users/" + testUser + "/control-plane"
	fbBase   = userBase + "/apis/feedback.miloapis.com/v1alpha1"
)

// request is one request the stand-in Milo received.
type request struct {
	method, path, query, contentType, auth, agent string
	body                                          map[string]any
	raw                                           []byte
}

// milo is a stand-in for Milo and feedback-uploads: it records requests and
// answers from routes, keyed "METHOD path".
type milo struct {
	t      *testing.T
	mu     sync.Mutex
	got    []request
	routes map[string]func(w http.ResponseWriter, r request)
	server *httptest.Server
}

func newMilo(t *testing.T) (*milo, *datumClient) {
	m := &milo{t: t, routes: map[string]func(http.ResponseWriter, request){}}
	m.routes["POST /apis/authentication.k8s.io/v1/selfsubjectreviews"] = func(w http.ResponseWriter, _ request) {
		reply(w, 201, map[string]any{"status": map[string]any{"userInfo": map[string]any{"uid": testUser}}})
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := request{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, contentType: r.Header.Get("Content-Type"),
			auth: r.Header.Get("Authorization"), agent: r.Header.Get("User-Agent"), raw: raw}
		_ = json.Unmarshal(raw, &req.body)
		m.mu.Lock()
		m.got = append(m.got, req)
		m.mu.Unlock()
		if h := m.routes[r.Method+" "+r.URL.Path]; h != nil {
			h(w, req)
			return
		}
		reply(w, 404, map[string]any{"message": "no route " + r.Method + " " + r.URL.Path})
	}))
	t.Cleanup(m.server.Close)

	t.Setenv("DATUM_API_HOST", m.server.URL)
	t.Setenv("DATUM_CREDENTIALS_HELPER", "datumctl")
	t.Setenv(uploadsURLEnv, m.server.URL+"/uploads")
	c, err := newDatumClient()
	if err != nil {
		t.Fatal(err)
	}
	client := c.(*datumClient)
	// The real token comes from running datumctl.
	client.token = func() (string, error) { return "token", nil }
	return m, client
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// last is the newest request to path.
func (m *milo) last(path string) request {
	m.t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.got) - 1; i >= 0; i-- {
		if m.got[i].path == path {
			return m.got[i]
		}
	}
	m.t.Fatalf("no request to %s; got %v", path, m.paths())
	return request{}
}

func (m *milo) paths() []string {
	var out []string
	for _, r := range m.got {
		out = append(out, r.method+" "+r.path)
	}
	return out
}

func TestUserAgent(t *testing.T) {
	platform := " (" + runtime.GOOS + "/" + runtime.GOARCH + ")"
	for _, tc := range []struct{ version, want string }{
		{"0.7.4", "datumctl-feedback/0.7.4"},
		{"1.0 (local)/x", "datumctl-feedback/1.0localx"},
		{"", "datumctl-feedback/dev"},
	} {
		if got := userAgent(tc.version); got != tc.want+platform {
			t.Errorf("userAgent(%q) = %q, want %q", tc.version, got, tc.want+platform)
		}
	}
}

func TestUploadsURL(t *testing.T) {
	for _, tc := range []struct{ api, override, want string }{
		{"https://api.datum.net", "", "https://feedback-uploads.datum.net"},
		{"https://api.staging.env.datum.net", "", "https://feedback-uploads.staging.env.datum.net"},
		{"https://api.datum.net", "uploads.example.com/", "https://uploads.example.com"},
		{"https://api.datum.net", "http://localhost:8080", "http://localhost:8080"},
		// Nothing to go on: the upload says to set the override.
		{"http://127.0.0.1:1234", "", ""},
	} {
		if got := uploadsURL(tc.api, tc.override); got != tc.want {
			t.Errorf("uploadsURL(%q, %q) = %q, want %q", tc.api, tc.override, got, tc.want)
		}
	}
}

// TestReadsInTheUserContext: everything is read from the caller's own
// control plane, found by asking Milo who they are, once.
func TestReadsInTheUserContext(t *testing.T) {
	m, c := newMilo(t)
	ctx := context.Background()
	page := 0
	m.routes["GET "+fbBase+"/posts"] = func(w http.ResponseWriter, r request) {
		page++
		if page == 1 {
			reply(w, 200, map[string]any{"metadata": map[string]any{"continue": "next"}, "items": []any{map[string]any{"metadata": map[string]any{"name": "a.b.1"}}}})
			return
		}
		reply(w, 200, map[string]any{"items": []any{map[string]any{"metadata": map[string]any{"name": "a.b.2"}, "status": map[string]any{"title": "Two"}}}})
	}
	posts, err := c.listPosts(ctx, "feedback.miloapis.com/status=planning")
	if err != nil || len(posts) != 2 || posts[1].Status.Title != "Two" {
		t.Fatalf("listPosts() = %+v, %v", posts, err)
	}
	last := m.last(fbBase + "/posts")
	if !strings.Contains(last.query, "continue=next") || !strings.Contains(last.query, "labelSelector=feedback.miloapis.com%2Fstatus%3Dplanning") || !strings.Contains(last.query, "limit=500") {
		t.Errorf("second page query = %q", last.query)
	}
	if last.auth != "Bearer token" || last.agent != userAgent(pluginVersion) {
		t.Errorf("auth %q, agent %q", last.auth, last.agent)
	}

	m.routes["GET "+fbBase+"/posts/a.b.2"] = func(w http.ResponseWriter, _ request) {
		reply(w, 200, map[string]any{"metadata": map[string]any{"name": "a.b.2"}})
	}
	if p, err := c.getPost(ctx, "a.b.2"); err != nil || p.Name != "a.b.2" {
		t.Errorf("getPost() = %+v, %v", p, err)
	}
	if _, err := c.getPost(ctx, "a.b.3"); !errors.Is(err, errNotFound) {
		t.Errorf("getPost(missing) = %v, want errNotFound", err)
	}
	for _, list := range []func() error{
		func() error { _, err := c.listVotes(ctx); return err },
		func() error { _, err := c.listSubscriptions(ctx); return err },
		func() error { _, err := c.listSubmissions(ctx); return err },
		func() error { _, err := c.listSecurityReports(ctx); return err },
	} {
		// No route: the list is refused as not found, not read from elsewhere.
		if err := list(); !errors.Is(err, errNotFound) {
			t.Errorf("list = %v", err)
		}
	}
	for _, res := range []string{"votes", "subscriptions", "submissions", "securityreports"} {
		m.last(fbBase + "/" + res)
	}
	asked := 0
	for _, p := range m.paths() {
		if strings.HasSuffix(p, "/selfsubjectreviews") {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("asked who the caller is %d times, want once", asked)
	}
}

func TestSearchRequest(t *testing.T) {
	m, c := newMilo(t)
	path := userBase + "/apis/search.miloapis.com/v1alpha1/resourcesearchqueries"
	m.routes["POST "+path] = func(w http.ResponseWriter, _ request) {
		reply(w, 201, map[string]any{"status": map[string]any{"results": []any{
			map[string]any{"relevanceScore": 1, "resource": map[string]any{"metadata": map[string]any{"name": "a.b.1"}}},
			map[string]any{"relevanceScore": 0.5, "resource": map[string]any{"metadata": map[string]any{"name": "a.b.2"}}},
		}}})
	}
	names, err := c.searchPosts(context.Background(), "wildcard hostnames", 7)
	if err != nil || strings.Join(names, ",") != "a.b.1,a.b.2" {
		t.Fatalf("searchPosts() = %v, %v", names, err)
	}
	got, _ := json.Marshal(m.last(path).body["spec"])
	if want := `{"limit":7,"query":"wildcard hostnames","targetResources":[{"group":"feedback.miloapis.com","kind":"Post","version":"v1alpha1"}]}`; string(got) != want {
		t.Errorf("spec = %s\nwant   %s", got, want)
	}

	m.routes["POST "+path] = func(w http.ResponseWriter, _ request) { reply(w, 403, map[string]any{"message": "forbidden"}) }
	if _, err := c.searchPosts(context.Background(), "x", 1); err == nil || !strings.Contains(err.Error(), "`datumctl feedback list` still works") {
		t.Errorf("search without access = %v", err)
	}
}

func TestVotesAndFollows(t *testing.T) {
	m, c := newMilo(t)
	ctx := context.Background()
	const post = "datum-cloud.enhancements.913"
	name := post + "." + testUser
	created := func(w http.ResponseWriter, _ request) { reply(w, 201, map[string]any{}) }
	m.routes["POST "+fbBase+"/votes"], m.routes["POST "+fbBase+"/subscriptions"] = created, created
	m.routes["DELETE "+fbBase+"/votes/"+name] = func(w http.ResponseWriter, _ request) { reply(w, 200, map[string]any{}) }

	if err := c.createVote(ctx, post); err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(m.last(fbBase + "/votes").body)
	if want := `{"apiVersion":"feedback.miloapis.com/v1alpha1","kind":"Vote","metadata":{"name":"` + name + `"},"spec":{"postRef":{"name":"` + post + `"},"source":"datumctl"}}`; string(got) != want {
		t.Errorf("vote = %s\nwant   %s", got, want)
	}
	if err := c.createSubscription(ctx, post); err != nil {
		t.Fatal(err)
	}
	got, _ = json.Marshal(m.last(fbBase + "/subscriptions").body["spec"])
	if want := `{"postRef":{"name":"` + post + `"},"reason":"manual"}`; string(got) != want {
		t.Errorf("subscription spec = %s", got)
	}
	if err := c.deleteVote(ctx, post); err != nil {
		t.Errorf("deleteVote() = %v", err)
	}
	if err := c.deleteSubscription(ctx, post); !errors.Is(err, errNotFound) {
		t.Errorf("deleteSubscription(none) = %v, want errNotFound", err)
	}
	m.routes["POST "+fbBase+"/votes"] = func(w http.ResponseWriter, _ request) { reply(w, 409, map[string]any{"message": "exists"}) }
	if err := c.createVote(ctx, post); !errors.Is(err, errExists) {
		t.Errorf("createVote(again) = %v, want errExists", err)
	}
}

func TestCreateSubmissionAndReport(t *testing.T) {
	m, c := newMilo(t)
	ctx := context.Background()
	m.routes["POST "+fbBase+"/submissions"] = func(w http.ResponseWriter, _ request) {
		reply(w, 201, map[string]any{"metadata": map[string]any{"name": "sub-x7k2p"}})
	}
	m.routes["POST "+fbBase+"/securityreports"] = func(w http.ResponseWriter, _ request) {
		reply(w, 201, map[string]any{"metadata": map[string]any{"name": "sec-4m8q1"}})
	}
	sub, err := c.createSubmission(ctx, v1.SubmissionSpec{Kind: v1.SubmissionKindIdea, Title: "T", Body: "B",
		Attachments: []v1.AttachmentReference{{UploadRef: "att-1"}}, Context: v1.SubmissionContext{Client: v1.ClientDatumctl}})
	if err != nil || sub.Name != "sub-x7k2p" {
		t.Fatalf("createSubmission() = %+v, %v", sub, err)
	}
	// Milo names it and sets who sent it.
	got, _ := json.Marshal(m.last(fbBase + "/submissions").body)
	if want := `{"apiVersion":"feedback.miloapis.com/v1alpha1","kind":"Submission","metadata":{"generateName":"sub-"},"spec":{"attachments":[{"uploadRef":"att-1"}],"body":"B","context":{"client":"datumctl"},"kind":"idea","title":"T"}}`; string(got) != want {
		t.Errorf("submission = %s\nwant         %s", got, want)
	}
	rep, err := c.createSecurityReport(ctx, v1.SecurityReportSpec{Title: "T", Description: "D", Context: v1.SecurityReportContext{FiledByAgent: true}})
	if err != nil || rep.Name != "sec-4m8q1" {
		t.Fatalf("createSecurityReport() = %+v, %v", rep, err)
	}
	got, _ = json.Marshal(m.last(fbBase + "/securityreports").body)
	if want := `{"apiVersion":"feedback.miloapis.com/v1alpha1","kind":"SecurityReport","metadata":{"generateName":"sec-"},"spec":{"context":{"filedByAgent":true},"description":"D","title":"T"}}`; string(got) != want {
		t.Errorf("report = %s", got)
	}
}

func TestUpload(t *testing.T) {
	m, c := newMilo(t)
	ctx := context.Background()
	path := "/uploads/users/" + testUser + "/uploads/submissions"
	m.routes["POST "+path] = func(w http.ResponseWriter, _ request) {
		reply(w, 201, map[string]any{"uploadRef": "att-91ac", "name": "err log.txt", "contentType": "text/plain", "sha256": "x"})
	}
	ref, err := c.upload(ctx, resourceSubmissions, "err log.txt", "text/plain", []byte("boom"))
	if err != nil || ref.UploadRef != "att-91ac" || ref.Name != "err log.txt" {
		t.Fatalf("upload() = %+v, %v", ref, err)
	}
	got := m.last(path)
	if got.query != "name=err+log.txt" || got.contentType != "text/plain" || string(got.raw) != "boom" || got.auth != "Bearer token" {
		t.Errorf("upload request = %+v", got)
	}

	for code, want := range map[int]string{
		400: "err.log can't be attached: the content looks like text/plain, not image/png",
		413: "err.log can't be attached: the file is larger than 10 bytes",
		429: "uploading err.log: too many uploads; try again shortly (try again in 7s)",
		503: "uploading err.log: the service is busy; try again shortly (try again in 7s)",
		401: "your session has expired; run `datumctl login`",
	} {
		msg := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(want, "err.log can't be attached: "), "uploading err.log: "), " (try again in 7s)")
		m.routes["POST "+path] = func(w http.ResponseWriter, _ request) {
			w.Header().Set("Retry-After", "7")
			reply(w, code, map[string]any{"message": msg})
		}
		_, err := c.upload(ctx, resourceSubmissions, "err.log", "image/png", []byte("x"))
		if err == nil || err.Error() != want {
			t.Errorf("upload answered %d = %v, want %q", code, err, want)
		}
		if _, usage := errors.AsType[*usageError](err); usage != (code == 400 || code == 413) {
			t.Errorf("upload answered %d: usage error = %v", code, usage)
		}
	}

	// With nowhere to upload to, it says how to say where.
	c.uploadsURL = ""
	if _, err := c.upload(ctx, resourceSubmissions, "a", "text/plain", []byte("x")); err == nil || !strings.Contains(err.Error(), uploadsURLEnv) {
		t.Errorf("upload with no URL = %v", err)
	}
}

func TestDescribeError(t *testing.T) {
	for _, tc := range []struct {
		err   error
		want  string
		usage bool
	}{
		{&apiError{Status: 401}, "your session has expired; run `datumctl login`", false},
		{&apiError{Status: 403, Message: `admission webhook "submission.feedback.miloapis.com" denied the request: verify your email address to send feedback`}, "verify your email address to send feedback", false},
		{&apiError{Status: 403}, "you don't have access to feedback with this account", false},
		{&apiError{Status: 429, Message: "you can send 5 every 10m", RetryAfter: "30"}, "you can send 5 every 10m (try again in 30s)", false},
		{&apiError{Status: 503}, "the feedback service is unavailable; try again shortly", false},
		{&apiError{Status: 422, Message: "spec.title: Too long"}, "spec.title: Too long", true},
		{&apiError{Status: 500, Message: "boom"}, "boom (HTTP 500)", false},
		{errors.New("dial tcp: no route"), "dial tcp: no route", false},
	} {
		got := describeError(tc.err)
		_, usage := errors.AsType[*usageError](got)
		if got.Error() != tc.want || usage != tc.usage {
			t.Errorf("describeError(%v) = %q (usage %v), want %q (usage %v)", tc.err, got, usage, tc.want, tc.usage)
		}
	}
	if describeError(nil) != nil {
		t.Error("describeError(nil) isn't nil")
	}
}

func TestWhoAmIFailures(t *testing.T) {
	m, c := newMilo(t)
	m.routes["POST /apis/authentication.k8s.io/v1/selfsubjectreviews"] = func(w http.ResponseWriter, _ request) {
		reply(w, 201, map[string]any{"status": map[string]any{"userInfo": map[string]any{}}})
	}
	if _, err := c.listVotes(context.Background()); err == nil || !strings.Contains(err.Error(), "couldn't tell who you are") {
		t.Errorf("no uid = %v", err)
	}
	// Without a session, the plugin says how it should be run.
	t.Setenv("DATUM_API_HOST", "")
	if _, err := newDatumClient(); err == nil || !strings.Contains(err.Error(), "run this as `datumctl feedback`") {
		t.Errorf("no session = %v", err)
	}
}

func TestPostNameAndSimilarQuery(t *testing.T) {
	for arg, want := range map[string]string{
		"datum-cloud.enhancements.913":                               "datum-cloud.enhancements.913",
		" Datum-Cloud.Enhancements.913 ":                             "datum-cloud.enhancements.913",
		"Datum-Cloud/enhancements#913":                               "datum-cloud.enhancements.913",
		"https://github.com/milo-os/milo/issues/7":                   "milo-os.milo.7",
		"https://github.com/milo-os/milo/issues/7?x=1#issuecomment-": "milo-os.milo.7",
		// A pull request isn't a post.
		"https://github.com/milo-os/milo/pull/7": "https://github.com/milo-os/milo/pull/7",
	} {
		if got := postName(arg); got != want {
			t.Errorf("postName(%q) = %q, want %q", arg, got, want)
		}
	}
	long := strings.Repeat("é", 300)
	if got := similarQuery("  A   title ", long); got != "A title "+strings.Repeat("é", 200) {
		t.Errorf("similarQuery() = %q", got)
	}
}
