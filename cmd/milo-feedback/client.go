// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"go.datum.net/datumctl/plugin"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// api is what the commands need from Datum Cloud; tests swap in a fake.
// Everything outside staffAPI is read and written in the caller's own user
// context, where Milo shows them every visible post and only their own votes,
// follows, submissions and reports.
type api interface {
	staffAPI

	// listPosts lists the posts matching a label selector; "" lists them all.
	listPosts(ctx context.Context, selector string) ([]v1.Post, error)
	// getPost returns errNotFound for a post that doesn't exist or is hidden.
	getPost(ctx context.Context, name string) (*v1.Post, error)
	// searchPosts returns the names of the posts matching a keyword query,
	// best first.
	searchPosts(ctx context.Context, query string, limit int) ([]string, error)

	listVotes(ctx context.Context) ([]v1.Vote, error)
	// createVote returns errExists when the caller has voted already.
	createVote(ctx context.Context, post string) error
	// deleteVote returns errNotFound when the caller hasn't voted.
	deleteVote(ctx context.Context, post string) error

	listSubscriptions(ctx context.Context) ([]v1.Subscription, error)
	createSubscription(ctx context.Context, post string) error
	deleteSubscription(ctx context.Context, post string) error

	listSubmissions(ctx context.Context) ([]v1.Submission, error)
	createSubmission(ctx context.Context, spec v1.SubmissionSpec) (*v1.Submission, error)

	listSecurityReports(ctx context.Context) ([]v1.SecurityReport, error)
	getSecurityReport(ctx context.Context, name string) (*v1.SecurityReport, error)
	createSecurityReport(ctx context.Context, spec v1.SecurityReportSpec) (*v1.SecurityReport, error)

	// upload sends a file to feedback-uploads for a submission
	// (resourceSubmissions) or a report (resourceSecurityReports).
	upload(ctx context.Context, resource, name, contentType string, data []byte) (v1.AttachmentReference, error)

	// clientVersion is what a submission's context.clientVersion says.
	clientVersion(ctx context.Context) string
}

// The resources attachments are uploaded for.
const (
	resourceSubmissions     = "submissions"
	resourceSecurityReports = "securityreports"
)

var (
	errNotFound = errors.New("not found")
	errExists   = errors.New("already exists")
)

// apiError is a non-2xx response, with the server's message when it sent one.
type apiError struct {
	Status  int
	Message string
	// RetryAfter is the server's Retry-After, when it sent one.
	RetryAfter string
}

func (e *apiError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

const (
	feedbackAPI = "/apis/feedback.miloapis.com/v1alpha1"
	searchAPI   = "/apis/search.miloapis.com/v1alpha1"
	// resourceManagerAPI has the organizations and their members.
	resourceManagerAPI = "/apis/resourcemanager.miloapis.com/v1alpha1"
	// pageSize is how many objects one list request asks for.
	pageSize = 500
	// uploadsURLEnv overrides where attachments are uploaded.
	uploadsURLEnv = "DATUM_FEEDBACK_UPLOADS_URL"
	tokenTimeout  = 15 * time.Second
)

// datumClient calls Milo and feedback-uploads as the datumctl session that
// runs the plugin. It never stores a credential: it asks datumctl's
// credentials helper for a fresh token before every request.
type datumClient struct {
	baseURL    string
	uploadsURL string
	http       *http.Client
	token      func() (string, error)
	userAgent  string
	// helper is the datumctl binary, asked for its version.
	helper string

	userOnce sync.Once
	user     string
	userErr  error
}

// newDatumClient builds a client from the context datumctl injects into a
// plugin it runs.
func newDatumClient() (api, error) {
	ctx := plugin.Context()
	if ctx.APIHost == "" || ctx.CredentialsHelper == "" {
		return nil, fmt.Errorf("no Datum Cloud session found; run this as `datumctl feedback`")
	}
	base := strings.TrimRight(ensureScheme(ctx.APIHost), "/")
	return &datumClient{
		baseURL:    base,
		uploadsURL: uploadsURL(base, os.Getenv(uploadsURLEnv)),
		// Long enough for a 10 MiB attachment on a slow link; requests are
		// also cancelled by Ctrl-C.
		http:      &http.Client{Timeout: 5 * time.Minute},
		token:     helperToken,
		userAgent: userAgent(pluginVersion),
		helper:    ctx.CredentialsHelper,
	}, nil
}

// helperToken asks datumctl for a token, giving up if it hangs.
func helperToken() (string, error) {
	type result struct {
		token string
		err   error
	}
	// Buffered, so the goroutine still finishes if we time out.
	done := make(chan result, 1)
	go func() {
		token, err := plugin.Token()
		done <- result{token, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return "", helperError(r.err)
		}
		return r.token, nil
	case <-time.After(tokenTimeout):
		return "", fmt.Errorf("timed out after %s waiting for datumctl to return a token", tokenTimeout)
	}
}

// helperError renders a credentials helper failure for the terminal. The SDK
// leads with the helper's exit status and puts its stderr behind a newline;
// the stderr text is what says what went wrong.
func helperError(err error) error {
	msg := err.Error()
	if _, stderr, ok := strings.Cut(msg, "\nstderr: "); ok && strings.TrimSpace(stderr) != "" {
		msg = strings.TrimPrefix(strings.TrimSpace(stderr), "error: ")
		msg = strings.TrimPrefix(msg, "failed to get token: ")
	}
	return fmt.Errorf("datumctl could not get a token: %s; run `datumctl login` if your session has expired", msg)
}

// userAgent is the User-Agent of every request to Datum Cloud. The platform
// attributes a request to the CLI by its first product token, which must stay
// "datumctl-<plugin>".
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
	return fmt.Sprintf("datumctl-%s/%s (%s/%s)", pluginName, version, runtime.GOOS, runtime.GOARCH)
}

// ensureScheme prepends https:// when datumctl provides a bare host.
func ensureScheme(host string) string {
	if strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://") {
		return host
	}
	return "https://" + host
}

// uploadsURL is where attachments are uploaded: the override when there is
// one, otherwise feedback-uploads next to the API ("api.datum.net" has
// "feedback-uploads.datum.net"). It is "" when it can't be worked out.
func uploadsURL(apiBase, override string) string {
	if override != "" {
		return strings.TrimRight(ensureScheme(override), "/")
	}
	u, err := url.Parse(apiBase)
	if err != nil {
		return ""
	}
	rest, ok := strings.CutPrefix(u.Host, "api.")
	if !ok {
		return ""
	}
	return u.Scheme + "://feedback-uploads." + rest
}

// do sends one request as the caller and decodes a JSON response into out,
// when out isn't nil.
func (c *datumClient) do(ctx context.Context, method, rawURL, contentType string, body []byte, out any) error {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return err
	}
	token, err := c.token()
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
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

func (c *datumClient) doJSON(ctx context.Context, method, rawURL string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	return c.do(ctx, method, rawURL, "application/json", body, out)
}

// userID asks Milo who the session is. A user's context is addressed by their
// ID, which datumctl doesn't pass to plugins.
func (c *datumClient) userID(ctx context.Context) (string, error) {
	c.userOnce.Do(func() {
		var review struct {
			Status struct {
				UserInfo struct {
					UID string `json:"uid"`
				} `json:"userInfo"`
			} `json:"status"`
		}
		in := map[string]string{"apiVersion": "authentication.k8s.io/v1", "kind": "SelfSubjectReview"}
		err := c.doJSON(ctx, http.MethodPost, c.baseURL+"/apis/authentication.k8s.io/v1/selfsubjectreviews", in, &review)
		switch {
		case err != nil:
			c.userErr = describeError(err)
		case review.Status.UserInfo.UID == "":
			c.userErr = errors.New("couldn't tell who you are from your session; run `datumctl login` and try again")
		default:
			c.user = review.Status.UserInfo.UID
		}
	})
	return c.user, c.userErr
}

// userContext is the base URL of the caller's own control plane.
func (c *datumClient) userContext(ctx context.Context) (string, string, error) {
	user, err := c.userID(ctx)
	if err != nil {
		return "", "", err
	}
	return c.baseURL + "/apis/iam.miloapis.com/v1alpha1/users/" + url.PathEscape(user) + "/control-plane", user, nil
}

// feedback is the URL of a feedback resource, or one object of it, in the
// caller's context.
func (c *datumClient) feedback(ctx context.Context, resource, name string) (string, string, error) {
	base, user, err := c.userContext(ctx)
	if err != nil {
		return "", "", err
	}
	u := base + feedbackAPI + "/" + resource
	if name != "" {
		u += "/" + url.PathEscape(name)
	}
	return u, user, nil
}

// list reads every page of a resource into items.
func list[T any](ctx context.Context, c *datumClient, resource, selector string) ([]T, error) {
	base, _, err := c.feedback(ctx, resource, "")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	if selector != "" {
		query.Set("labelSelector", selector)
	}
	return listAt[T](ctx, c, base, query)
}

// listAll reads a resource in the platform's context, for one user or, when
// user is "", for everyone.
func listAll[T any](ctx context.Context, c *datumClient, resource, user string) ([]T, error) {
	query := url.Values{}
	if user != "" {
		query.Set("fieldSelector", "spec.userRef.name="+user)
	}
	return listAt[T](ctx, c, c.baseURL+feedbackAPI+"/"+resource, query)
}

func (c *datumClient) allVotes(ctx context.Context, user string) ([]v1.Vote, error) {
	return listAll[v1.Vote](ctx, c, "votes", user)
}

func (c *datumClient) allSubscriptions(ctx context.Context, user string) ([]v1.Subscription, error) {
	return listAll[v1.Subscription](ctx, c, "subscriptions", user)
}

func (c *datumClient) allSubmissions(ctx context.Context, user string) ([]v1.Submission, error) {
	return listAll[v1.Submission](ctx, c, resourceSubmissions, user)
}

func (c *datumClient) allSubmissionReviews(ctx context.Context) ([]v1.SubmissionReview, error) {
	return listAll[v1.SubmissionReview](ctx, c, "submissionreviews", "")
}

func (c *datumClient) platformPost(ctx context.Context, name string) (*v1.Post, error) {
	var post v1.Post
	if err := c.doJSON(ctx, http.MethodGet, c.baseURL+feedbackAPI+"/posts/"+url.PathEscape(name), nil, &post); err != nil {
		return nil, describeError(err)
	}
	return &post, nil
}

func (c *datumClient) organizationMembers(ctx context.Context, organization string) ([]string, error) {
	type membership struct {
		Spec struct {
			UserRef struct {
				Name string `json:"name"`
			} `json:"userRef"`
		} `json:"spec"`
	}
	// The organization's own context refuses staff who aren't in it, so this
	// reads its namespace on the platform.
	base := c.baseURL + resourceManagerAPI
	memberships, err := listAt[membership](ctx, c, base+"/namespaces/organization-"+url.PathEscape(organization)+"/organizationmemberships", url.Values{})
	if err != nil {
		return nil, err
	}
	if len(memberships) == 0 {
		// The namespace of an organization that doesn't exist is just empty.
		if err := c.doJSON(ctx, http.MethodGet, base+"/organizations/"+url.PathEscape(organization), nil, nil); err != nil {
			return nil, describeError(err)
		}
	}
	var ids []string
	for _, m := range memberships {
		if m.Spec.UserRef.Name != "" {
			ids = append(ids, m.Spec.UserRef.Name)
		}
	}
	return ids, nil
}

// listAt reads every page of the list at a URL.
func listAt[T any](ctx context.Context, c *datumClient, base string, query url.Values) ([]T, error) {
	var all []T
	cont := ""
	for {
		q := maps.Clone(query)
		q.Set("limit", fmt.Sprint(pageSize))
		if cont != "" {
			q.Set("continue", cont)
		}
		var page struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items []T `json:"items"`
		}
		if err := c.doJSON(ctx, http.MethodGet, base+"?"+q.Encode(), nil, &page); err != nil {
			return nil, describeError(err)
		}
		all = append(all, page.Items...)
		if cont = page.Metadata.Continue; cont == "" {
			return all, nil
		}
	}
}

func (c *datumClient) listPosts(ctx context.Context, selector string) ([]v1.Post, error) {
	return list[v1.Post](ctx, c, "posts", selector)
}

func (c *datumClient) getPost(ctx context.Context, name string) (*v1.Post, error) {
	u, _, err := c.feedback(ctx, "posts", name)
	if err != nil {
		return nil, err
	}
	var post v1.Post
	if err := c.doJSON(ctx, http.MethodGet, u, nil, &post); err != nil {
		return nil, describeError(err)
	}
	return &post, nil
}

func (c *datumClient) searchPosts(ctx context.Context, query string, limit int) ([]string, error) {
	base, _, err := c.userContext(ctx)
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
	if err := c.doJSON(ctx, http.MethodPost, base+searchAPI+"/resourcesearchqueries", in, &out); err != nil {
		if apiErr, ok := errors.AsType[*apiError](err); ok && apiErr.Status == http.StatusForbidden {
			return nil, errors.New("you don't have access to search here yet; `datumctl feedback list` still works")
		}
		return nil, describeError(err)
	}
	names := make([]string, 0, len(out.Status.Results))
	for _, r := range out.Status.Results {
		if r.Resource.Metadata.Name != "" {
			names = append(names, r.Resource.Metadata.Name)
		}
	}
	return names, nil
}

func (c *datumClient) listVotes(ctx context.Context) ([]v1.Vote, error) {
	return list[v1.Vote](ctx, c, "votes", "")
}

// owned creates the caller's vote or follow for a post. Both are named
// "<post>.<user>", and Milo's webhook sets who they belong to.
func (c *datumClient) owned(ctx context.Context, resource, kind, post string, spec map[string]any) error {
	u, user, err := c.feedback(ctx, resource, "")
	if err != nil {
		return err
	}
	spec["postRef"] = map[string]string{"name": post}
	in := map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       kind,
		"metadata":   map[string]string{"name": v1.OwnedName(post, user)},
		"spec":       spec,
	}
	return describeError(c.doJSON(ctx, http.MethodPost, u, in, nil))
}

func (c *datumClient) disown(ctx context.Context, resource, post string) error {
	_, user, err := c.userContext(ctx)
	if err != nil {
		return err
	}
	u, _, err := c.feedback(ctx, resource, v1.OwnedName(post, user))
	if err != nil {
		return err
	}
	return describeError(c.doJSON(ctx, http.MethodDelete, u, nil, nil))
}

func (c *datumClient) createVote(ctx context.Context, post string) error {
	return c.owned(ctx, "votes", "Vote", post, map[string]any{"source": string(v1.ClientDatumctl)})
}

func (c *datumClient) deleteVote(ctx context.Context, post string) error {
	return c.disown(ctx, "votes", post)
}

func (c *datumClient) listSubscriptions(ctx context.Context) ([]v1.Subscription, error) {
	return list[v1.Subscription](ctx, c, "subscriptions", "")
}

func (c *datumClient) createSubscription(ctx context.Context, post string) error {
	return c.owned(ctx, "subscriptions", "Subscription", post, map[string]any{"reason": string(v1.SubscriptionReasonManual)})
}

func (c *datumClient) deleteSubscription(ctx context.Context, post string) error {
	return c.disown(ctx, "subscriptions", post)
}

func (c *datumClient) listSubmissions(ctx context.Context) ([]v1.Submission, error) {
	return list[v1.Submission](ctx, c, resourceSubmissions, "")
}

// create posts a new object whose name Milo generates from prefix.
func (c *datumClient) create(ctx context.Context, resource, kind, prefix string, spec, out any) error {
	u, _, err := c.feedback(ctx, resource, "")
	if err != nil {
		return err
	}
	in := map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       kind,
		"metadata":   map[string]string{"generateName": prefix},
		"spec":       spec,
	}
	return describeError(c.doJSON(ctx, http.MethodPost, u, in, out))
}

func (c *datumClient) createSubmission(ctx context.Context, spec v1.SubmissionSpec) (*v1.Submission, error) {
	// Milo sets userRef from the request; an empty one isn't sent.
	body, err := withoutUserRef(spec)
	if err != nil {
		return nil, err
	}
	var out v1.Submission
	if err := c.create(ctx, resourceSubmissions, "Submission", "sub-", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *datumClient) listSecurityReports(ctx context.Context) ([]v1.SecurityReport, error) {
	return list[v1.SecurityReport](ctx, c, resourceSecurityReports, "")
}

func (c *datumClient) getSecurityReport(ctx context.Context, name string) (*v1.SecurityReport, error) {
	u, _, err := c.feedback(ctx, resourceSecurityReports, name)
	if err != nil {
		return nil, err
	}
	var report v1.SecurityReport
	if err := c.doJSON(ctx, http.MethodGet, u, nil, &report); err != nil {
		return nil, describeError(err)
	}
	return &report, nil
}

func (c *datumClient) createSecurityReport(ctx context.Context, spec v1.SecurityReportSpec) (*v1.SecurityReport, error) {
	var out v1.SecurityReport
	if err := c.create(ctx, resourceSecurityReports, "SecurityReport", "sec-", spec, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// withoutUserRef is a submission spec as JSON without its userRef, which is
// required by the type but set by Milo.
func withoutUserRef(spec v1.SubmissionSpec) (map[string]any, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	delete(body, "userRef")
	return body, nil
}

func (c *datumClient) upload(ctx context.Context, resource, name, contentType string, data []byte) (v1.AttachmentReference, error) {
	var ref v1.AttachmentReference
	if c.uploadsURL == "" {
		return ref, fmt.Errorf("can't tell where to upload attachments for %s; set %s to the feedback-uploads URL", c.baseURL, uploadsURLEnv)
	}
	user, err := c.userID(ctx)
	if err != nil {
		return ref, err
	}
	u := c.uploadsURL + "/users/" + url.PathEscape(user) + "/uploads/" + resource + "?" + url.Values{"name": {name}}.Encode()
	var out struct {
		UploadRef   string `json:"uploadRef"`
		Name        string `json:"name"`
		ContentType string `json:"contentType"`
	}
	if err := c.do(ctx, http.MethodPost, u, contentType, data, &out); err != nil {
		return ref, describeUploadError(err, name)
	}
	if out.UploadRef == "" {
		return ref, fmt.Errorf("uploading %s: the upload service returned no reference", name)
	}
	return v1.AttachmentReference{UploadRef: out.UploadRef, Name: out.Name, ContentType: out.ContentType}, nil
}

// clientVersion is "datumctl@<version>, feedback@<version>". datumctl doesn't
// pass its version to plugins, so it is asked; a failure leaves it out.
func (c *datumClient) clientVersion(ctx context.Context) string {
	plug := "feedback@" + pluginVersion
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, c.helper, "version", "-o", "json").Output()
	if err != nil {
		return plug
	}
	var v struct {
		ClientVersion struct {
			GitVersion string `json:"gitVersion"`
		} `json:"clientVersion"`
	}
	if json.Unmarshal(out, &v) != nil || v.ClientVersion.GitVersion == "" {
		return plug
	}
	return "datumctl@" + v.ClientVersion.GitVersion + ", " + plug
}

// admissionDenial is how Kubernetes prefixes a webhook's reason.
const admissionDenial = " denied the request: "

// describeError turns an API failure into something the person at the
// terminal can act on. errNotFound and errExists are returned as themselves
// so commands can word them for what was asked.
func describeError(err error) error {
	apiErr, ok := errors.AsType[*apiError](err)
	if !ok {
		return err
	}
	msg := apiErr.Message
	if _, reason, ok := strings.Cut(msg, admissionDenial); ok {
		msg = reason
	}
	switch apiErr.Status {
	case http.StatusUnauthorized:
		return errors.New("your session has expired; run `datumctl login`")
	case http.StatusNotFound:
		return errNotFound
	case http.StatusConflict:
		return errExists
	case http.StatusForbidden:
		if msg == "" {
			msg = "you don't have access to feedback with this account"
		}
		return &forbiddenError{msg}
	case http.StatusTooManyRequests:
		if msg == "" {
			msg = "too many requests"
		}
		return errors.New(msg + retryHint(apiErr.RetryAfter))
	case http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusGatewayTimeout:
		return errors.New("the feedback service is unavailable; try again shortly")
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		if msg != "" {
			return usageErrorf("%s", msg)
		}
	}
	return err
}

// forbiddenError is a refusal, worded by the server.
type forbiddenError struct{ msg string }

func (e *forbiddenError) Error() string { return e.msg }

func (e *forbiddenError) Is(target error) bool { return target == errForbidden }

// describeUploadError words a feedback-uploads failure about the file.
func describeUploadError(err error, name string) error {
	apiErr, ok := errors.AsType[*apiError](err)
	if !ok {
		return fmt.Errorf("uploading %s: %w", name, err)
	}
	switch apiErr.Status {
	case http.StatusUnauthorized:
		return errors.New("your session has expired; run `datumctl login`")
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return usageErrorf("%s can't be attached: %s", name, apiErr.Message)
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return fmt.Errorf("uploading %s: %s%s", name, apiErr.Message, retryHint(apiErr.RetryAfter))
	}
	if apiErr.Message != "" {
		return fmt.Errorf("uploading %s: %s", name, apiErr.Message)
	}
	return fmt.Errorf("uploading %s: %w", name, err)
}

func retryHint(retryAfter string) string {
	if retryAfter == "" {
		return ""
	}
	return fmt.Sprintf(" (try again in %ss)", retryAfter)
}
