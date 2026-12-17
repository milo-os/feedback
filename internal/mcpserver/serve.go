package mcpserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime/debug"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
)

var log = ctrl.Log.WithName("mcp")

func logPanic(method string, r any) {
	log.Error(fmt.Errorf("panic: %v", r), "MCP handler panicked", "method", method, "stack", string(debug.Stack()))
}

// TLSFiles names the certificate and private key Serve answers HTTPS with.
// The zero value serves plain HTTP, which the assistant refuses to send a
// caller's token over, so it is only good for local runs.
type TLSFiles struct {
	CertFile string
	KeyFile  string
}

// Validate rejects half a TLS configuration. Falling back to plain HTTP when
// one file is missing would silently drop the transport security the
// deployment asked for.
func (t TLSFiles) Validate() error {
	if (t.CertFile == "") != (t.KeyFile == "") {
		return errors.New("the TLS certificate and key must be set together: " +
			"set both to serve HTTPS, or neither to serve plain HTTP")
	}
	return nil
}

func (t TLSFiles) enabled() bool { return t.CertFile != "" }

// Serve listens on addr and serves handler until ctx is cancelled, then
// drains in-flight requests. With tlsFiles set it serves HTTPS, and reads
// the certificate again whenever its files change, so a rotation needs no
// restart.
func Serve(ctx context.Context, addr string, handler http.Handler, tlsFiles TLSFiles) error {
	if err := tlsFiles.Validate(); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", addr, err)
	}
	return serve(ctx, ln, handler, tlsFiles)
}

// serve is Serve on a listener the caller opened. It closes the listener.
func serve(ctx context.Context, ln net.Listener, handler http.Handler, tlsFiles TLSFiles) error {
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		// Requests keep ctx's values but not its cancellation: on SIGTERM,
		// Shutdown stops accepting and lets in-flight tool calls finish.
		BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}

	// The watcher stops when serve returns, whatever the reason.
	watchCtx, stopWatching := context.WithCancel(ctx)
	defer stopWatching()

	scheme := "http"
	// Nil without TLS, so the select below never takes its case.
	var watchErr chan error
	if tlsFiles.enabled() {
		watcher, err := certwatcher.New(tlsFiles.CertFile, tlsFiles.KeyFile)
		if err != nil {
			_ = ln.Close()
			return fmt.Errorf("loading the TLS certificate: %w", err)
		}
		server.TLSConfig = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: watcher.GetCertificate,
		}
		scheme = "https"
		watchErr = make(chan error, 1)
		go func() { watchErr <- watcher.Start(watchCtx) }()
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Info("Serving feedback MCP", "scheme", scheme, "address", ln.Addr().String(),
			"feedback", MCPPath, "security", SecurityMCPPath)
		if server.TLSConfig != nil {
			// The certificate comes from TLSConfig.GetCertificate.
			serveErr <- server.ServeTLS(ln, "", "")
			return
		}
		serveErr <- server.Serve(ln)
	}()

	var failure error
	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serving %s on %s: %w", scheme, ln.Addr(), err)
		}
		return nil
	case err := <-watchErr:
		// The watcher returns early only when it cannot set up its watches,
		// and serving on with a certificate nothing will refresh is worse
		// than restarting.
		if err != nil {
			failure = fmt.Errorf("watching the TLS certificate: %w", err)
		}
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && failure == nil {
		failure = err
	}
	return failure
}
