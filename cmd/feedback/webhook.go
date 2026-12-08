package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"go.miloapis.com/feedback/internal/ghwebhook"
	"go.miloapis.com/feedback/internal/version"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// natsFlags are the flags for reaching NATS and the webhook event stream,
// shared by feedback-webhook and feedback-sync. Only feedback-webhook
// publishes, so only it has a subject prefix.
type natsFlags struct {
	url, caFile, certFile, keyFile string
	stream, subjectPrefix          string
}

func (n *natsFlags) bind(f *pflag.FlagSet, urlHelp string) {
	f.StringVar(&n.url, "nats-url", "", urlHelp)
	f.StringVar(&n.caFile, "nats-tls-ca", "", "CA bundle that NATS's server certificate chains to.")
	f.StringVar(&n.certFile, "nats-tls-cert", "", "Client certificate for NATS mutual TLS.")
	f.StringVar(&n.keyFile, "nats-tls-key", "", "Client certificate key for NATS mutual TLS.")
	f.StringVar(&n.stream, "nats-stream", ghwebhook.DefaultStream, "JetStream stream holding webhook events.")
}

func (n *natsFlags) options(name string) ghwebhook.NATSOptions {
	return ghwebhook.NATSOptions{URL: n.url, CAFile: n.caFile, CertFile: n.certFile, KeyFile: n.keyFile, Name: name}
}

type webhookOptions struct {
	miloKubeconfig string
	addr           string
	metricsAddr    string
	secretFile     string
	nats           natsFlags
}

func newWebhookCommand() *cobra.Command {
	o := webhookOptions{}
	zapOpts := zap.Options{}
	cmd := &cobra.Command{
		Use:   "webhook",
		Short: "Receive the GitHub App's webhooks and queue them for feedback-sync",
		Long: `webhook answers the GitHub App's webhook deliveries on POST /webhook. It
checks each delivery's X-Hub-Signature-256 against the webhook secret,
drops deliveries from installations no FeedbackSource names and events in
repositories that aren't public, and publishes an event naming the item to
JetStream, with the delivery's GUID as the message ID. feedback-sync
consumes them.

The webhook secret comes from --github-webhook-secret-file or, if that is
empty, GITHUB_WEBHOOK_SECRET.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
			return runWebhook(ctrl.SetupSignalHandler(), o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.miloKubeconfig, "milo-kubeconfig", "", "Kubeconfig for Milo, where FeedbackSources live. Empty uses the in-cluster config.")
	f.StringVar(&o.addr, "listen-address", ":8080", "Address to serve webhooks on. TLS is terminated in front of the service.")
	f.StringVar(&o.metricsAddr, "metrics-bind-address", ":9090", "Address to serve Prometheus metrics on, apart from --listen-address so they aren't public; 0 disables it.")
	f.StringVar(&o.secretFile, "github-webhook-secret-file", "", "File holding the GitHub App's webhook secret. Empty reads it from GITHUB_WEBHOOK_SECRET.")
	o.nats.bind(f, "NATS server URL, such as tls://nats.nats-system.svc.cluster.local:4222.")
	f.StringVar(&o.nats.subjectPrefix, "nats-subject-prefix", ghwebhook.DefaultSubjectPrefix, "Subject prefix of webhook events; the stream captures <prefix>.>.")
	goFlags := flag.NewFlagSet("zap", flag.ExitOnError)
	zapOpts.BindFlags(goFlags)
	f.AddGoFlagSet(goFlags)
	return cmd
}

// webhookSecret reads the webhook secret from the file, or from
// GITHUB_WEBHOOK_SECRET when there is none. Secrets often end in a newline,
// which GitHub's copy doesn't have, so surrounding space is ignored.
func webhookSecret(file string) ([]byte, error) {
	s := os.Getenv("GITHUB_WEBHOOK_SECRET")
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		s = string(b)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("no GitHub webhook secret: set --github-webhook-secret-file or GITHUB_WEBHOOK_SECRET")
	}
	return []byte(s), nil
}

func runWebhook(ctx context.Context, o webhookOptions) error {
	log := ctrl.Log.WithName("webhook")
	i := version.Get()
	log.Info("Starting feedback-webhook", "version", i.Version, "gitCommit", i.GitCommit)
	secret, err := webhookSecret(o.secretFile)
	if err != nil {
		return err
	}
	if o.nats.url == "" {
		return errors.New("--nats-url is required")
	}

	cfg, err := restConfig(o.miloKubeconfig)
	if err != nil {
		return fmt.Errorf("loading Milo config: %w", err)
	}
	// The FeedbackSources, to know which installations to accept. Only
	// their specs matter.
	sources, err := cache.New(cfg, cache.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	if _, err := sources.GetInformer(ctx, &v1.FeedbackSource{}); err != nil {
		return err
	}
	go func() {
		if err := sources.Start(ctx); err != nil {
			log.Error(err, "FeedbackSource cache stopped")
		}
	}()
	var synced atomic.Bool
	go func() { synced.Store(sources.WaitForCacheSync(ctx)) }()

	nc, err := ghwebhook.Connect(o.nats.options("feedback-webhook"))
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}

	s := &ghwebhook.Server{
		Secret:        secret,
		Installations: ghwebhook.SourceInstallations{Reader: sources},
		Publisher:     ghwebhook.JetStream{JS: js, Stream: o.nats.stream},
		SubjectPrefix: o.nats.subjectPrefix,
		Ready: func() error {
			if !synced.Load() {
				return errors.New("FeedbackSources not read yet")
			}
			if !nc.IsConnected() {
				return fmt.Errorf("not connected to NATS: %s", nc.Status())
			}
			return nil
		},
	}
	servers := []*http.Server{}
	if o.metricsAddr != "0" {
		reg := prometheus.NewRegistry()
		reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
		s.Metrics = ghwebhook.NewMetrics(reg)
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
		servers = append(servers, &http.Server{Addr: o.metricsAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second})
		log.Info("Serving metrics", "address", o.metricsAddr)
	}
	servers = append(servers, ghwebhook.NewHTTPServer(o.addr, logged(log, s.Handler())))
	log.Info("Serving webhooks", "address", o.addr)
	return serve(ctx, servers)
}

// logged puts log in each request's context.
func logged(log logr.Logger, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(logr.NewContext(r.Context(), log)))
	})
}

// serve runs the servers until ctx ends or one of them fails, then shuts
// them all down.
func serve(ctx context.Context, servers []*http.Server) error {
	shutdown := func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, srv := range servers {
			_ = srv.Shutdown(c)
		}
	}
	go func() {
		<-ctx.Done()
		shutdown()
	}()
	errs := make(chan error, len(servers))
	for _, srv := range servers {
		go func() { errs <- srv.ListenAndServe() }()
	}
	// The first server to stop, for a signal or an error, stops the rest.
	err := <-errs
	if !errors.Is(err, http.ErrServerClosed) {
		shutdown()
		return err
	}
	return nil
}
