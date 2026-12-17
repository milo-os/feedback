package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"go.miloapis.com/feedback/internal/mcpserver"
	"go.miloapis.com/feedback/internal/version"
)

type mcpOptions struct {
	miloKubeconfig string
	addr           string
	metricsAddr    string
	tls            mcpserver.TLSFiles
}

func newMCPCommand() *cobra.Command {
	o := mcpOptions{}
	zapOpts := zap.Options{}
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve feedback's tools to Datum's assistant over MCP",
		Long: `Serve feedback's tools to Datum's assistant (Patch) over Streamable HTTP MCP:
search, get, vote, unvote, submit and mine at /mcp, and the security report
tools report and mine at /security/mcp.

The server holds no credential. Each request calls Milo with the caller's
bearer token, in the caller's own user context, so a tool sees and changes
only what that person could themselves. --milo-kubeconfig names the Milo API
server and its CA; any credentials in it are ignored.

The assistant only sends a caller's token over HTTPS, so a deployment sets
--tls-cert-file and --tls-key-file. Without them the server answers plain
HTTP, which is only useful locally.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
			return runMCP(ctrl.SetupSignalHandler(), o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.miloKubeconfig, "milo-kubeconfig", "", "Kubeconfig naming the Milo API server and its CA. Required: this server never uses the cluster it runs in.")
	f.StringVar(&o.addr, "listen-address", ":8080", "Address to serve MCP on.")
	f.StringVar(&o.metricsAddr, "metrics-bind-address", ":9090", "Address to serve Prometheus metrics on, apart from --listen-address; 0 disables it.")
	f.StringVar(&o.tls.CertFile, "tls-cert-file", "", "Certificate to serve HTTPS with; requires --tls-key-file. Plain HTTP when both are unset.")
	f.StringVar(&o.tls.KeyFile, "tls-key-file", "", "Private key to serve HTTPS with; requires --tls-cert-file.")
	goFlags := flag.NewFlagSet("zap", flag.ExitOnError)
	zapOpts.BindFlags(goFlags)
	f.AddGoFlagSet(goFlags)
	return cmd
}

func runMCP(ctx context.Context, o mcpOptions) error {
	log := ctrl.Log.WithName("mcp")
	// Before anything else, so half a certificate is the error reported.
	if err := o.tls.Validate(); err != nil {
		return err
	}
	if o.miloKubeconfig == "" {
		return errors.New("--milo-kubeconfig is required")
	}
	// No in-cluster fallback: the tools call Milo, never this cluster.
	base, err := clientcmd.BuildConfigFromFlags("", o.miloKubeconfig)
	if err != nil {
		return fmt.Errorf("loading Milo config: %w", err)
	}

	opts := mcpserver.Options{BaseConfig: base, Version: version.Get().Version}
	var metrics *http.Server
	if o.metricsAddr != "0" {
		reg := prometheus.NewRegistry()
		reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
		opts.Metrics = mcpserver.NewMetrics(reg)
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
		metrics = &http.Server{Addr: o.metricsAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		log.Info("Serving metrics", "address", o.metricsAddr)
	}
	handler, err := mcpserver.NewHandler(opts)
	if err != nil {
		return err
	}

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return mcpserver.Serve(ctx, o.addr, handler, o.tls) })
	if metrics != nil {
		g.Go(func() error { return serve(ctx, []*http.Server{metrics}) })
	}
	return g.Wait()
}
