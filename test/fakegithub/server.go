package fakegithub

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// Options configure a Server.
type Options struct {
	// AppID is the GitHub App's ID. App JWTs must name it as their issuer;
	// 0 accepts any issuer.
	AppID int64
	// AppSlug names the app's bot, which issues created through GraphQL are
	// opened by: "<AppSlug>[bot]". Defaults to "datum-cloud-feedback".
	AppSlug string
	// WebhookURL is where webhooks are delivered. Empty records them
	// without sending.
	WebhookURL    string
	WebhookSecret string
	// WebhooksDisabled records webhooks without sending them.
	WebhooksDisabled bool
	// HTMLBaseURL is the start of html URLs. Defaults to
	// "https://github.com".
	HTMLBaseURL string
	// RateLimit is each installation's hourly GraphQL limit. Defaults to
	// 5000.
	RateLimit int
	// TokenTTL is how long installation tokens last. Defaults to an hour.
	TokenTTL time.Duration
	// HTTPClient delivers webhooks. Defaults to one with a 10s timeout,
	// as GitHub's.
	HTTPClient *http.Client
	// Now defaults to time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// Server is a fake GitHub: the REST endpoints the app authenticates with,
// GraphQL at /graphql, webhook deliveries, and a control API for tests at
// /_fake/. It is an http.Handler.
type Server struct {
	opts Options
	mux  *http.ServeMux

	mu sync.Mutex
	// cond is signalled when the webhook queue changes.
	cond *sync.Cond

	orgs      map[string]*org
	nodeIndex map[string]any
	lastID    int

	tokens map[string]token
	rates  map[int64]*rateWindow

	writes     []Write
	requests   []Request
	failures   []*Failure
	lastFail   int
	deliveries []*Delivery
	lastSeq    int

	webhookURL      string
	webhookSecret   string
	webhooksEnabled bool
	// quiet stops changes sending webhooks, for seeds and ?webhooks=false.
	quiet    bool
	queue    []*Delivery
	inflight int
	closed   bool
	done     chan struct{}
}

type token struct {
	installationID int64
	expiresAt      time.Time
}

type rateWindow struct {
	used    int
	resetAt time.Time
}

// New returns a Server with an empty GitHub. Close stops its webhook
// sender.
func New(o Options) *Server {
	if o.AppSlug == "" {
		o.AppSlug = "datum-cloud-feedback"
	}
	if o.HTMLBaseURL == "" {
		o.HTMLBaseURL = "https://github.com"
	}
	o.HTMLBaseURL = strings.TrimSuffix(o.HTMLBaseURL, "/")
	if o.RateLimit <= 0 {
		o.RateLimit = 5000
	}
	if o.TokenTTL <= 0 {
		o.TokenTTL = time.Hour
	}
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Server{
		opts:            o,
		tokens:          map[string]token{},
		rates:           map[int64]*rateWindow{},
		webhookURL:      o.WebhookURL,
		webhookSecret:   o.WebhookSecret,
		webhooksEnabled: !o.WebhooksDisabled,
		done:            make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)
	s.resetLocked()
	s.mux = http.NewServeMux()
	s.mux.HandleFunc("GET /orgs/{org}/installation", s.serveInstallation)
	s.mux.HandleFunc("POST /app/installations/{id}/access_tokens", s.serveAccessToken)
	s.mux.HandleFunc("POST /graphql", s.serveGraphQL)
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	s.routeControl()
	go s.sendWebhooks()
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// Close stops the webhook sender. Deliveries still queued aren't sent.
func (s *Server) Close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.cond.Broadcast()
	}
	s.mu.Unlock()
	<-s.done
}

// resetLocked empties the model, the logs and the failures. Tokens are
// kept, so clients holding one carry on.
func (s *Server) resetLocked() {
	s.orgs = map[string]*org{}
	s.nodeIndex = map[string]any{}
	s.writes = nil
	s.requests = nil
	s.failures = nil
	s.deliveries = nil
	s.queue = nil
	s.rates = map[int64]*rateWindow{}
}

// Reset empties the fake, as POST /_fake/reset does.
func (s *Server) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetLocked()
}

func (s *Server) now() time.Time { return s.opts.Now().UTC().Truncate(time.Second) }

// botLogin is the login of the app's bot.
func (s *Server) botLogin() string { return s.opts.AppSlug + "[bot]" }

// --- REST ---

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// restError answers as GitHub's REST API does.
func restError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"message": msg, "documentation_url": "https://docs.github.com/rest", "status": strconv.Itoa(code)})
}

// checkAppJWT accepts a bearer JWT whose claims name the app and haven't
// expired. The signature isn't checked.
func (s *Server) checkAppJWT(r *http.Request) error {
	tok, ok := bearer(r)
	parts := strings.Split(tok, ".")
	if !ok || len(parts) != 3 {
		return fmt.Errorf("a JSON web token could not be decoded")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fmt.Errorf("a JSON web token could not be decoded")
	}
	var claims struct {
		Iss json.RawMessage `json:"iss"`
		Iat int64           `json:"iat"`
		Exp int64           `json:"exp"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		return fmt.Errorf("a JSON web token could not be decoded")
	}
	now := s.opts.Now()
	if claims.Exp == 0 || time.Unix(claims.Exp, 0).Before(now) {
		return fmt.Errorf("'Expiration time' claim ('exp') must be a numeric value representing the future time at which the assertion expires")
	}
	if claims.Exp-claims.Iat > 600 {
		return fmt.Errorf("'Expiration time' claim ('exp') is too far in the future")
	}
	if s.opts.AppID != 0 && strings.Trim(string(claims.Iss), `"`) != strconv.FormatInt(s.opts.AppID, 10) {
		return fmt.Errorf("'Issuer' claim ('iss') must be the app ID %d", s.opts.AppID)
	}
	return nil
}

// bearer returns the token of an Authorization header, whose scheme GitHub
// matches without case.
func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	scheme, tok, ok := strings.Cut(h, " ")
	if !ok || !(strings.EqualFold(scheme, "bearer") || strings.EqualFold(scheme, "token")) {
		return "", false
	}
	return strings.TrimSpace(tok), true
}

func (s *Server) serveInstallation(w http.ResponseWriter, r *http.Request) {
	if err := s.checkAppJWT(r); err != nil {
		restError(w, http.StatusUnauthorized, err.Error())
		return
	}
	s.mu.Lock()
	if s.restFailure(w, "installation") {
		s.mu.Unlock()
		return
	}
	o := s.org(r.PathValue("org"))
	var id int64
	var login string
	if o != nil {
		id, login = o.installationID, o.login
	}
	s.mu.Unlock()
	if id == 0 {
		restError(w, http.StatusNotFound, "Not Found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "app_id": s.opts.AppID, "app_slug": s.opts.AppSlug,
		"account":     map[string]any{"login": login, "type": "Organization"},
		"target_type": "Organization", "repository_selection": "all",
	})
}

func (s *Server) serveAccessToken(w http.ResponseWriter, r *http.Request) {
	if err := s.checkAppJWT(r); err != nil {
		restError(w, http.StatusUnauthorized, err.Error())
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		restError(w, http.StatusNotFound, "Not Found")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restFailure(w, "access_tokens") {
		return
	}
	if s.orgByInstallation(id) == nil {
		restError(w, http.StatusNotFound, "Not Found")
		return
	}
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	tok := "ghs_" + hex.EncodeToString(b)
	exp := s.now().Add(s.opts.TokenTTL)
	s.tokens[tok] = token{installationID: id, expiresAt: exp}
	writeJSON(w, http.StatusCreated, map[string]any{
		"token": tok, "expires_at": exp.Format(time.RFC3339),
		"permissions":          map[string]string{"issues": "write", "pull_requests": "read", "organization_projects": "write", "discussions": "read", "metadata": "read"},
		"repository_selection": "all",
	})
}

// RevokeTokens invalidates every installation token, as tokens expiring
// would: the next GraphQL request with one gets a 401.
func (s *Server) RevokeTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.tokens)
}

// --- rate limits ---

func (s *Server) rate(installationID int64) *rateWindow {
	now := s.now()
	rw := s.rates[installationID]
	if rw == nil || !now.Before(rw.resetAt) {
		rw = &rateWindow{resetAt: now.Add(time.Hour)}
		s.rates[installationID] = rw
	}
	return rw
}

func (s *Server) setRateHeaders(w http.ResponseWriter, rw *rateWindow) {
	h := w.Header()
	h.Set("X-RateLimit-Limit", strconv.Itoa(s.opts.RateLimit))
	h.Set("X-RateLimit-Remaining", strconv.Itoa(max(s.opts.RateLimit-rw.used, 0)))
	h.Set("X-RateLimit-Used", strconv.Itoa(rw.used))
	h.Set("X-RateLimit-Reset", strconv.FormatInt(rw.resetAt.Unix(), 10))
	h.Set("X-RateLimit-Resource", "graphql")
}

// --- GraphQL ---

type graphQLRequest struct {
	Query         string         `json:"query"`
	Variables     map[string]any `json:"variables"`
	OperationName string         `json:"operationName"`
}

func (s *Server) serveGraphQL(w http.ResponseWriter, r *http.Request) {
	tok, _ := bearer(r)
	var req graphQLRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err == nil {
		err = json.Unmarshal(body, &req)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[tok]
	if !ok || !s.opts.Now().Before(t.expiresAt) {
		restError(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Problems parsing JSON"})
		return
	}
	rw := s.rate(t.installationID)
	doc, perr := parser.ParseQuery(&ast.Source{Name: "query", Input: req.Query})
	fields := fieldNames(doc)
	logReq := Request{At: s.now(), InstallationID: t.installationID, Fields: rootFields(doc, req.OperationName)}
	defer func() { s.requests = appendCapped(s.requests, logReq, 1000) }()

	if f := s.takeFailure(fields, failureModesRequest...); f != nil {
		logReq.Failure = f.ID
		logReq.Status = s.failRequest(w, f, rw, t.installationID)
		return
	}
	if rw.used >= s.opts.RateLimit {
		s.setRateHeaders(w, rw)
		logReq.Status = http.StatusForbidden
		restError(w, http.StatusForbidden, fmt.Sprintf("API rate limit exceeded for installation ID %d.", t.installationID))
		return
	}
	rw.used++
	s.setRateHeaders(w, rw)
	logReq.Status = http.StatusOK
	if perr != nil {
		writeJSON(w, http.StatusOK, map[string]any{"errors": []gqlError{{Message: "Parse error: " + perr.Error()}}})
		logReq.Errors = 1
		return
	}
	ex := &executor{
		s:      s,
		viewer: viewer{installationID: t.installationID, org: s.orgByInstallation(t.installationID)},
		doc:    doc,
		vars:   req.Variables,
	}
	for _, f := range s.takeFailures(fields, "field") {
		ex.fieldFailures = append(ex.fieldFailures, f)
		logReq.Failure = f.ID
	}
	resp := ex.run(req.OperationName)
	logReq.Errors = len(ex.errors)
	if f := s.takeFailureWhen(fields, true, failureModesRequest...); f != nil {
		// The request ran; its answer is lost.
		logReq.Failure = f.ID
		logReq.Status = s.failRequest(w, f, rw, t.installationID)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// fieldNames are the names of every field a document selects, anywhere.
func fieldNames(doc *ast.QueryDocument) map[string]bool {
	out := map[string]bool{}
	if doc == nil {
		return out
	}
	var walk func(ast.SelectionSet)
	walk = func(ss ast.SelectionSet) {
		for _, sel := range ss {
			switch x := sel.(type) {
			case *ast.Field:
				out[x.Name] = true
				walk(x.SelectionSet)
			case *ast.InlineFragment:
				walk(x.SelectionSet)
			}
		}
	}
	for _, op := range doc.Operations {
		walk(op.SelectionSet)
	}
	for _, f := range doc.Fragments {
		walk(f.SelectionSet)
	}
	return out
}

// rootFields are the names of the fields the operation selects at its root.
func rootFields(doc *ast.QueryDocument, name string) []string {
	if doc == nil {
		return nil
	}
	var out []string
	for _, op := range doc.Operations {
		if name != "" && op.Name != name {
			continue
		}
		for _, sel := range op.SelectionSet {
			if f, ok := sel.(*ast.Field); ok && f.Name != "__typename" {
				out = append(out, string(op.Operation)+"."+f.Name)
			}
		}
		break
	}
	return out
}

func appendCapped[T any](s []T, v T, n int) []T {
	s = append(s, v)
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return s
}

// Request is one GraphQL request, as GET /_fake/requests lists them.
type Request struct {
	At             time.Time `json:"at"`
	InstallationID int64     `json:"installationID"`
	// Fields are the operation's root fields, such as "query.repository"
	// or "mutation.createIssue".
	Fields []string `json:"fields"`
	Status int      `json:"status"`
	// Errors is how many GraphQL errors the response had.
	Errors int `json:"errors"`
	// Failure is the ID of the injected failure the request hit, if any.
	Failure int `json:"failure,omitempty"`
}

// Flush waits until every queued webhook has been sent, or ctx is done.
func (s *Server) Flush(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	for (len(s.queue) > 0 || s.inflight > 0) && ctx.Err() == nil && !s.closed {
		s.cond.Wait()
	}
	return ctx.Err()
}
