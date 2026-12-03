package ghwebhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// MaxBody is the largest delivery accepted. GitHub allows 25 MB, but the
// events the app subscribes to are small: the largest carry at most three
// issue, comment or discussion bodies (an edited comment has the issue's
// body, the comment's and the comment's old one), each at most 65,536
// characters, so under 1.2 MiB even if every character is JSON-escaped.
const MaxBody = 2 << 20

// PublishTimeout bounds publishing one event. GitHub gives up on a delivery
// after 10 seconds.
const PublishTimeout = 5 * time.Second

// Installations says which GitHub App installations FeedbackSources name.
type Installations interface {
	// Known reports whether a FeedbackSource names the installation.
	Known(ctx context.Context, id int64) (bool, error)
}

// Publisher queues an event.
type Publisher interface {
	// Publish stores data on subject once per id. duplicate is true when
	// the stream already had a message with id, so this one was dropped.
	Publish(ctx context.Context, subject, id string, data []byte) (duplicate bool, err error)
}

// Server answers the GitHub App's webhook deliveries.
type Server struct {
	// Secret is the app's webhook secret.
	Secret        []byte
	Installations Installations
	Publisher     Publisher
	// SubjectPrefix defaults to DefaultSubjectPrefix.
	SubjectPrefix string
	// Ready reports whether the server can take deliveries, for /readyz.
	// Nil is always ready.
	Ready   func() error
	Metrics *Metrics
	// Now defaults to time.Now.
	Now func() time.Time
}

// Handler serves POST /webhook, which GitHub delivers to, and /healthz and
// /readyz.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/webhook", s.serveWebhook)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if s.Ready != nil {
			if err := s.Ready(); err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = io.WriteString(w, "ok")
	})
	return mux
}

// NewHTTPServer returns an HTTP server for h with timeouts that suit
// webhook deliveries.
func NewHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) prefix() string {
	if s.SubjectPrefix != "" {
		return s.SubjectPrefix
	}
	return DefaultSubjectPrefix
}

// reply is the body of every webhook answer. GitHub shows it in the app's
// delivery log.
type reply struct {
	Result  Result `json:"result"`
	Message string `json:"message,omitempty"`
	Subject string `json:"subject,omitempty"`
}

func (s *Server) serveWebhook(w http.ResponseWriter, r *http.Request) {
	start := s.now()
	name := r.Header.Get("X-GitHub-Event")
	result, code, msg, subject := s.handle(w, r, name)
	s.Metrics.observe(name, result, s.now().Sub(start))
	log := logf.FromContext(r.Context()).WithValues("delivery", r.Header.Get("X-GitHub-Delivery"), "event", name, "result", result)
	switch {
	case code >= 500:
		log.Error(errors.New(msg), "Webhook delivery failed")
	case result == ResultRejected:
		log.Info("Rejected a webhook delivery", "reason", msg, "remoteAddr", r.RemoteAddr)
	default:
		log.V(1).Info("Webhook delivery", "subject", subject, "message", msg)
	}
	if code == http.StatusMethodNotAllowed {
		w.Header().Set("Allow", http.MethodPost)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(reply{Result: result, Message: msg, Subject: subject})
}

// handle decides what to do with a delivery and does it. It returns the
// result, the HTTP status code, a message for the reply and the subject the
// event was published on, if it was.
func (s *Server) handle(w http.ResponseWriter, r *http.Request, name string) (Result, int, string, string) {
	if r.Method != http.MethodPost {
		return ResultInvalid, http.StatusMethodNotAllowed, "webhooks are POSTed", ""
	}
	// Rejecting a delivery that can't be signed before reading it keeps
	// unsigned requests from making the server buffer their bodies.
	sigHeader := r.Header.Get("X-Hub-Signature-256")
	if !wellFormedSignature(sigHeader) {
		return ResultRejected, http.StatusUnauthorized, "X-Hub-Signature-256 is missing or isn't a SHA-256 signature", ""
	}
	if r.ContentLength > MaxBody {
		return ResultInvalid, http.StatusRequestEntityTooLarge, "payload too large", ""
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return ResultInvalid, http.StatusRequestEntityTooLarge, "payload too large", ""
	}
	if err != nil {
		return ResultInvalid, http.StatusBadRequest, "reading the payload: " + err.Error(), ""
	}
	// Nothing about the delivery is trusted, or logged, before this.
	if !ValidSignature(s.Secret, body, sigHeader) {
		return ResultRejected, http.StatusUnauthorized, "X-Hub-Signature-256 doesn't match the payload", ""
	}
	delivery := r.Header.Get("X-GitHub-Delivery")
	if name == "" || delivery == "" {
		return ResultInvalid, http.StatusBadRequest, "X-GitHub-Event and X-GitHub-Delivery are required", ""
	}
	// The signature doesn't cover the headers, so a replayed payload can
	// carry any delivery ID. GitHub's are UUIDs, which also keeps an event
	// well under the stream's message size limit.
	if !isUUID(delivery) {
		return ResultInvalid, http.StatusBadRequest, "X-GitHub-Delivery isn't a UUID", ""
	}
	if name == "ping" {
		return ResultPing, http.StatusOK, "pong", ""
	}
	ev, installation, drop := Parse(name, delivery, body)
	if drop == DropInvalid {
		return ResultInvalid, http.StatusBadRequest, "the payload is missing fields a " + name + " event has", ""
	}
	if drop == DropUnsupported {
		return ResultUnsupported, http.StatusOK, "feedback-sync doesn't use this event", ""
	}
	// An event from an installation no source names says nothing about a
	// source's items, whatever repository it names: the app is public.
	known, err := s.Installations.Known(r.Context(), installation)
	if err != nil {
		return ResultFailed, http.StatusServiceUnavailable, "checking the installation: " + err.Error(), ""
	}
	if !known {
		return ResultUnknownInstallation, http.StatusOK, "no FeedbackSource names this installation", ""
	}
	if drop == DropPrivate {
		return ResultPrivate, http.StatusOK, "the repository isn't public", ""
	}

	ev.ReceivedAt = s.now().UTC().Truncate(time.Millisecond)
	data, err := json.Marshal(ev)
	if err != nil {
		return ResultFailed, http.StatusInternalServerError, err.Error(), ""
	}
	subject := ev.Subject(s.prefix())
	ctx, cancel := context.WithTimeout(r.Context(), PublishTimeout)
	defer cancel()
	pubStart := s.now()
	duplicate, err := s.Publisher.Publish(ctx, subject, delivery, data)
	s.Metrics.observePublish(s.now().Sub(pubStart), err)
	if err != nil {
		return ResultFailed, http.StatusServiceUnavailable, "queueing the event: " + err.Error(), subject
	}
	if duplicate {
		return ResultDuplicate, http.StatusOK, "this delivery was already queued", subject
	}
	return ResultQueued, http.StatusAccepted, "", subject
}

// ValidSignature reports whether header, X-Hub-Signature-256, is the
// HMAC-SHA256 of body with secret. An empty secret matches nothing.
func ValidSignature(secret, body []byte, header string) bool {
	if len(secret) == 0 {
		return false
	}
	hexSig, ok := strings.CutPrefix(header, "sha256=")
	if !ok {
		return false
	}
	sig, err := hex.DecodeString(hexSig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(sig, mac.Sum(nil))
}

// wellFormedSignature reports whether header looks like an
// X-Hub-Signature-256: "sha256=" and 64 hex digits.
func wellFormedSignature(header string) bool {
	hexSig, ok := strings.CutPrefix(header, "sha256=")
	if !ok || len(hexSig) != 2*sha256.Size {
		return false
	}
	_, err := hex.DecodeString(hexSig)
	return err == nil
}

// isUUID reports whether s is a UUID in its usual form, such as
// "72d3162e-cc78-11e3-81ab-4c9367dc0958".
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", rune(c)) {
				return false
			}
		}
	}
	return true
}

// Sign returns the X-Hub-Signature-256 GitHub sends for body.
func Sign(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}
