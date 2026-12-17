package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"k8s.io/client-go/rest"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

const (
	feedbackAPI = "/apis/feedback.miloapis.com/v1alpha1"
	searchAPI   = "/apis/search.miloapis.com/v1alpha1"
	// pageSize is how many objects one list request asks for.
	pageSize = 500
	// maxPages bounds a list walk. A person's own votes, follows, feedback
	// and reports are far below it.
	maxPages = 10
	// maxResponseBytes caps what is read of one Milo response.
	maxResponseBytes = 8 << 20

	// userAgentProduct opens the User-Agent of every request to Milo. The
	// platform attributes a request to an MCP server by a first product
	// token of the form "datum-<service>-mcp".
	userAgentProduct = "datum-feedback-mcp"
)

var (
	errNotFound = errors.New("not found")
	errExists   = errors.New("already exists")
)

// apiError is a non-2xx answer from Milo, with its message when it sent one.
type apiError struct {
	Status     int
	Message    string
	RetryAfter string
}

func (e *apiError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

// milo reads and writes feedback as one caller, in their own user context,
// where Milo shows them every visible post and only their own votes,
// follows, feedback and reports. It holds no credential but the caller's.
type milo struct {
	baseURL   string
	http      *http.Client
	token     string
	userAgent string

	userOnce sync.Once
	user     string
	userErr  error
}

// newMilo builds a client for one caller. Only the endpoint and CA come from
// base: every credential it might carry is dropped, so this server's own
// identity can never reach a caller's request.
func newMilo(base *rest.Config, token, version string) (*milo, error) {
	httpClient, err := rest.HTTPClientFor(rest.AnonymousClientConfig(base))
	if err != nil {
		return nil, fmt.Errorf("building HTTP client: %w", err)
	}
	return &milo{
		baseURL:   strings.TrimRight(withScheme(base.Host), "/"),
		http:      httpClient,
		token:     token,
		userAgent: userAgent(version),
	}, nil
}

func userAgent(version string) string {
	version = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("._+-", r):
			return r
		}
		return -1
	}, version)
	if version == "" {
		version = "dev"
	}
	return userAgentProduct + "/" + version
}

func withScheme(host string) string {
	if strings.Contains(host, "://") {
		return host
	}
	return "https://" + host
}

// CheckBaseConfig refuses a base configuration this server can't use safely,
// so a deployment mistake fails at boot instead of as a stream of tool
// errors that read like the caller's fault.
func CheckBaseConfig(cfg *rest.Config) error {
	if cfg == nil || cfg.Host == "" {
		return errors.New("control plane endpoint is empty: the kubeconfig must name the Milo API server")
	}
	u, err := url.Parse(withScheme(cfg.Host))
	if err != nil {
		return fmt.Errorf("parsing control plane host %q: %w", cfg.Host, err)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("control plane endpoint %s must be a bare address: requests are made only with each caller's own token", cfg.Host)
	}
	if p := strings.TrimSuffix(u.Path, "/"); p != "" {
		return fmt.Errorf("control plane endpoint %s already has a path (%q): requests append each caller's control-plane path themselves", cfg.Host, u.Path)
	}
	// This server talks to Milo, never the cluster it runs in, so an
	// in-cluster fallback is always a mistake.
	if host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT"); host != "" && port != "" {
		if strings.TrimSuffix(cfg.Host, "/") == "https://"+host+":"+port {
			return fmt.Errorf("control plane endpoint %s is this cluster's own API server; mount a kubeconfig naming the Milo API server", cfg.Host)
		}
	}
	return nil
}

// do sends one request as the caller and decodes a JSON answer into out,
// when out isn't nil.
func (m *milo) do(ctx context.Context, method, rawURL string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", m.userAgent)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxResponseBytes {
		return errors.New("the answer from Datum Cloud was too large to read")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var status struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &status)
		return &apiError{Status: resp.StatusCode, Message: status.Message, RetryAfter: resp.Header.Get("Retry-After")}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

// userID asks Milo who the caller is. A user's context is addressed by their
// ID, which the assistant doesn't pass along.
func (m *milo) userID(ctx context.Context) (string, error) {
	m.userOnce.Do(func() {
		var review struct {
			Status struct {
				UserInfo struct {
					UID string `json:"uid"`
				} `json:"userInfo"`
			} `json:"status"`
		}
		in := map[string]string{"apiVersion": "authentication.k8s.io/v1", "kind": "SelfSubjectReview"}
		err := m.do(ctx, http.MethodPost, m.baseURL+"/apis/authentication.k8s.io/v1/selfsubjectreviews", in, &review)
		switch {
		case err != nil:
			m.userErr = err
		case review.Status.UserInfo.UID == "":
			m.userErr = errors.New("Datum Cloud couldn't tell who is asking from this session")
		default:
			m.user = review.Status.UserInfo.UID
		}
	})
	return m.user, m.userErr
}

// userContext is the base URL of the caller's own control plane.
func (m *milo) userContext(ctx context.Context) (string, string, error) {
	user, err := m.userID(ctx)
	if err != nil {
		return "", "", err
	}
	return m.baseURL + "/apis/iam.miloapis.com/v1alpha1/users/" + url.PathEscape(user) + "/control-plane", user, nil
}

// resource is the URL of a feedback resource, or one object of it, in the
// caller's context.
func (m *milo) resource(ctx context.Context, resource, name string) (string, string, error) {
	base, user, err := m.userContext(ctx)
	if err != nil {
		return "", "", err
	}
	u := base + feedbackAPI + "/" + resource
	if name != "" {
		u += "/" + url.PathEscape(name)
	}
	return u, user, nil
}

// list reads every page of one of the caller's resources.
func list[T any](ctx context.Context, m *milo, resource string) ([]T, error) {
	base, _, err := m.resource(ctx, resource, "")
	if err != nil {
		return nil, err
	}
	var all []T
	cont := ""
	for range maxPages {
		q := url.Values{"limit": {fmt.Sprint(pageSize)}}
		if cont != "" {
			q.Set("continue", cont)
		}
		var page struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items []T `json:"items"`
		}
		if err := m.do(ctx, http.MethodGet, base+"?"+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if cont = page.Metadata.Continue; cont == "" {
			break
		}
	}
	return all, nil
}

// getPost returns errNotFound for a post that doesn't exist or is hidden.
func (m *milo) getPost(ctx context.Context, name string) (*v1.Post, error) {
	u, _, err := m.resource(ctx, "posts", name)
	if err != nil {
		return nil, err
	}
	var post v1.Post
	if err := m.do(ctx, http.MethodGet, u, nil, &post); err != nil {
		return nil, notFoundOr(err)
	}
	return &post, nil
}

// searchPosts returns the names of the posts matching a keyword query, best
// first.
func (m *milo) searchPosts(ctx context.Context, query string, limit int) ([]string, error) {
	base, _, err := m.userContext(ctx)
	if err != nil {
		return nil, err
	}
	in := map[string]any{
		"apiVersion": "search.miloapis.com/v1alpha1",
		"kind":       "ResourceSearchQuery",
		"spec": map[string]any{
			"query": query,
			"limit": limit,
			"targetResources": []map[string]string{
				{"group": v1.GroupName, "version": "v1alpha1", "kind": "Post"},
			},
		},
	}
	var out struct {
		Status struct {
			Results []struct {
				Resource struct {
					Metadata struct {
						Name string `json:"name"`
					} `json:"metadata"`
				} `json:"resource"`
			} `json:"results"`
		} `json:"status"`
	}
	if err := m.do(ctx, http.MethodPost, base+searchAPI+"/resourcesearchqueries", in, &out); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(out.Status.Results))
	for _, r := range out.Status.Results {
		if r.Resource.Metadata.Name != "" {
			names = append(names, r.Resource.Metadata.Name)
		}
	}
	return names, nil
}

// has reports whether the caller has a vote or a follow for a post. Both are
// named "<post>.<user>".
func (m *milo) has(ctx context.Context, resource, post string) (bool, error) {
	_, user, err := m.userContext(ctx)
	if err != nil {
		return false, err
	}
	u, _, err := m.resource(ctx, resource, v1.OwnedName(post, user))
	if err != nil {
		return false, err
	}
	err = notFoundOr(m.do(ctx, http.MethodGet, u, nil, nil))
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	return err == nil, err
}

// createVote returns errExists when the caller has voted already. Milo's
// webhook sets who the vote belongs to, and follows the post for them.
func (m *milo) createVote(ctx context.Context, post string) error {
	u, user, err := m.resource(ctx, "votes", "")
	if err != nil {
		return err
	}
	in := map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "Vote",
		"metadata":   map[string]string{"name": v1.OwnedName(post, user)},
		"spec": map[string]any{
			"postRef": map[string]string{"name": post},
			"source":  string(v1.ClientPatch),
		},
	}
	return notFoundOr(m.do(ctx, http.MethodPost, u, in, nil))
}

// deleteVote returns errNotFound when the caller hasn't voted.
func (m *milo) deleteVote(ctx context.Context, post string) error {
	_, user, err := m.userContext(ctx)
	if err != nil {
		return err
	}
	u, _, err := m.resource(ctx, "votes", v1.OwnedName(post, user))
	if err != nil {
		return err
	}
	return notFoundOr(m.do(ctx, http.MethodDelete, u, nil, nil))
}

func (m *milo) listVotes(ctx context.Context) ([]v1.Vote, error) {
	return list[v1.Vote](ctx, m, "votes")
}

func (m *milo) listSubscriptions(ctx context.Context) ([]v1.Subscription, error) {
	return list[v1.Subscription](ctx, m, "subscriptions")
}

func (m *milo) listSubmissions(ctx context.Context) ([]v1.Submission, error) {
	return list[v1.Submission](ctx, m, "submissions")
}

func (m *milo) listSecurityReports(ctx context.Context) ([]v1.SecurityReport, error) {
	return list[v1.SecurityReport](ctx, m, "securityreports")
}

// create posts a new object whose name Milo generates from prefix.
func (m *milo) create(ctx context.Context, resource, kind, prefix string, spec, out any) error {
	u, _, err := m.resource(ctx, resource, "")
	if err != nil {
		return err
	}
	in := map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       kind,
		"metadata":   map[string]string{"generateName": prefix},
		"spec":       spec,
	}
	return m.do(ctx, http.MethodPost, u, in, out)
}

// createSubmission sends feedback for staff review. Milo sets who sent it.
func (m *milo) createSubmission(ctx context.Context, spec map[string]any) (*v1.Submission, error) {
	var out v1.Submission
	if err := m.create(ctx, "submissions", "Submission", "sub-", spec, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// createSecurityReport sends a private report to the Security Team.
func (m *milo) createSecurityReport(ctx context.Context, spec v1.SecurityReportSpec) (*v1.SecurityReport, error) {
	var out v1.SecurityReport
	if err := m.create(ctx, "securityreports", "SecurityReport", "sec-", spec, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// notFoundOr maps Milo's 404 and 409 to errNotFound and errExists, so tools
// can word them for what was asked.
func notFoundOr(err error) error {
	apiErr, ok := errors.AsType[*apiError](err)
	if !ok {
		return err
	}
	switch apiErr.Status {
	case http.StatusNotFound:
		return errNotFound
	case http.StatusConflict:
		return errExists
	}
	return err
}
