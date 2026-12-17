// Package mcpserver serves feedback's tools to Datum's assistant (Patch)
// over MCP:
//
//	POST /mcp            Streamable HTTP MCP, stateless: the feedback tools
//	POST /security/mcp   The same for the security report tools
//	GET  /healthz        Liveness
//
// The two endpoints are two MCP servers, so Patch can offer their tools as
// "feedback__<tool>" and "security__<tool>".
//
// The server holds no credential of its own. Each request is served by a
// fresh MCP server whose tools call Milo with the caller's bearer token, in
// the caller's own user context. A tool call never sees or changes more than
// the person who asked could themselves, and Milo stays the only enforcement
// point. Feedback belongs to the person, not a project, so the tools work
// whatever project the conversation is about.
//
// The assistant only sends a caller's token over HTTPS, so a deployment
// serves with a certificate (see Serve); plain HTTP is for local runs.
package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
)

const (
	// MCPPath serves the feedback tools.
	MCPPath = "/mcp"
	// SecurityMCPPath serves the security report tools.
	SecurityMCPPath = "/security/mcp"
	// HealthzPath serves liveness.
	HealthzPath = "/healthz"

	// ProjectHeader names the project the conversation is about. It is set
	// by the already-authenticated client calling this server (Patch), never
	// by the model. No tool needs it: it only goes in the private context of
	// feedback that is sent, to help staff place it.
	ProjectHeader = "X-Datum-Project"

	// ToolCallTimeout bounds one tool call end to end. It sits below the 60
	// second budget Patch gives a tool call, so a slow request fails as a
	// tool error instead of being cut off.
	ToolCallTimeout = 50 * time.Second

	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	// The response streams while a tool runs, so the write timeout has to
	// outlast the slowest tool call.
	writeTimeout    = ToolCallTimeout + 10*time.Second
	idleTimeout     = 120 * time.Second
	shutdownTimeout = 25 * time.Second // inside the default 30s termination grace period

	// maxRequestBytes caps an /mcp request body. The largest argument is a
	// security report's description, at 50,000 characters.
	maxRequestBytes = 1 << 20

	// misconfiguredClientNote closes an error that is the calling client's
	// configuration, so the assistant doesn't tell the person to sign in again.
	misconfiguredClientNote = "The person who asked did nothing wrong and signing in again will not " +
		"help: this is a configuration problem for whoever operates that client"
)

// Options configures the handler.
type Options struct {
	// BaseConfig supplies the Milo API endpoint and CA. Any credentials it
	// carries are ignored. It must pass CheckBaseConfig.
	BaseConfig *rest.Config
	// Version identifies the server to MCP clients, in the User-Agent of its
	// requests to Milo and in the context of what it sends.
	Version string
	// Metrics records tool calls. Nil records nothing.
	Metrics *Metrics
	// Now is the clock confirm tokens expire by; it defaults to time.Now.
	Now func() time.Time
}

// NewHandler returns the mux serving every route.
func NewHandler(opts Options) (http.Handler, error) {
	if err := CheckBaseConfig(opts.BaseConfig); err != nil {
		return nil, err
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	mux := http.NewServeMux()
	mux.Handle(MCPPath, http.MaxBytesHandler(newMCPHandler(opts, "feedback", registerFeedbackTools), maxRequestBytes))
	mux.Handle(SecurityMCPPath, http.MaxBytesHandler(newMCPHandler(opts, "security", registerSecurityTools), maxRequestBytes))
	mux.HandleFunc(HealthzPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ok")
	})
	return mux, nil
}

// newMCPHandler returns a stateless Streamable HTTP handler. Every request
// gets its own MCP server bound to that caller, so nothing is shared between
// callers.
func newMCPHandler(opts Options, name string, register func(*mcp.Server, *tools)) http.Handler {
	return mcp.NewStreamableHTTPHandler(
		func(r *http.Request) *mcp.Server {
			s := mcp.NewServer(&mcp.Implementation{Name: name, Version: opts.Version}, nil)
			s.AddReceivingMiddleware(recoverMiddleware)
			register(s, &tools{
				resolve: callerFromRequest(r, opts.BaseConfig, opts.Version),
				now:     opts.Now,
				version: opts.Version,
				metrics: opts.Metrics,
			})
			return s
		},
		// No tool needs a session; stateless also keeps the server robust
		// against client restarts and replica changes.
		&mcp.StreamableHTTPOptions{Stateless: true},
	)
}

// caller is one request's identity: the person who asked.
type caller struct {
	milo  *milo
	token string
	// project is the project the conversation is about, or "" when the
	// request didn't name one or named something that isn't a project name.
	project string
}

// callerFromRequest reads the caller's bearer token from r. Nothing is
// checked until a tool needs it, so an MCP handshake (initialize,
// tools/list) works without one.
func callerFromRequest(r *http.Request, base *rest.Config, version string) func() (*caller, error) {
	token := bearerToken(r)
	project := strings.TrimSpace(r.Header.Get(ProjectHeader))
	if len(validation.IsDNS1123Label(project)) > 0 {
		project = ""
	}
	var (
		once sync.Once
		c    *caller
		err  error
	)
	return func() (*caller, error) {
		once.Do(func() {
			if token == "" {
				err = fmt.Errorf("no credentials on this request: the client that called this tool did not "+
					"forward the user's identity. %s", misconfiguredClientNote)
				return
			}
			var m *milo
			if m, err = newMilo(base, token, version); err == nil {
				c = &caller{milo: m, token: token, project: project}
			}
		})
		return c, err
	}
}

func bearerToken(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// recoverMiddleware turns a panic in an MCP handler into an error instead of
// a crash: the SDK runs handlers on its own goroutines without a recover, so
// one bad record could otherwise take down every caller's request.
func recoverMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (result mcp.Result, err error) {
		defer func() {
			if r := recover(); r != nil {
				logPanic(method, r)
				if method == "tools/call" {
					result, err = errorResult("Internal error while running this tool. The failure has been logged."), nil
					return
				}
				result, err = nil, fmt.Errorf("internal error handling %s", method)
			}
		}()
		return next(ctx, method, req)
	}
}
