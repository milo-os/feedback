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
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"go.miloapis.com/feedback/internal/attachments"
	"go.miloapis.com/feedback/internal/ratelimit"
	"go.miloapis.com/feedback/internal/scan"
	"go.miloapis.com/feedback/internal/uploads"
)

type uploadsOptions struct {
	miloKubeconfig   string
	addr             string
	metricsAddr      string
	bucket           string
	maxSize          int
	perMinute        float64
	burst            int
	clamd            string
	dailyBytes       int64
	maxUploads       int
	maxDownloads     int
	maxUserUploads   int
	maxUserDownloads int
}

func newUploadsCommand() *cobra.Command {
	o := uploadsOptions{}
	zapOpts := zap.Options{}
	cmd := &cobra.Command{
		Use:   "uploads",
		Short: "Serve attachment uploads and downloads",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
			return runUploads(ctrl.SetupSignalHandler(), o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.miloKubeconfig, "milo-kubeconfig", "", "Kubeconfig for Milo. Empty uses the in-cluster config.")
	f.StringVar(&o.addr, "listen-address", ":8080", "Address to serve HTTP on. TLS is terminated in front of the service.")
	f.StringVar(&o.metricsAddr, "metrics-bind-address", ":9090", "Address to serve Prometheus metrics on, apart from --listen-address so they aren't public; 0 disables it.")
	f.StringVar(&o.bucket, "attachments-bucket", "", "Bucket URL for attachments: gs://BUCKET, s3://BUCKET?region=REGION, or s3://BUCKET?endpoint=URL&region=REGION&use_path_style=true for an S3-compatible store. file:///PATH for local development.")
	f.IntVar(&o.maxSize, "attachment-max-size", attachments.DefaultMaxSize, "Largest file accepted, in bytes.")
	f.Float64Var(&o.perMinute, "uploads-per-minute", 2, "Uploads a user may make per minute, on average; 0 disables the limit.")
	f.IntVar(&o.burst, "uploads-burst", 10, "Uploads a user may make at once.")
	f.StringVar(&o.clamd, "clamd-address", "", "ClamAV daemon that scans each upload before it is stored: tcp://HOST:PORT or unix:///PATH. A file it recognises is refused with 422, and while it can't be reached uploads are refused with 503. Empty doesn't scan.")
	f.Int64Var(&o.dailyBytes, "upload-bytes-per-day", 200<<20, "Bytes a user may upload in a day, across every file; more get 429. It is read from the bucket, so it holds across replicas. 0 disables the cap.")
	f.IntVar(&o.maxUploads, "max-concurrent-uploads", uploads.DefaultMaxUploads, "Uploads one replica handles at once; more get 503 with Retry-After. Each can hold up to twice --attachment-max-size, plus about 16 MiB of bucket client buffers, so lower this if you raise that. 0 disables the cap.")
	f.IntVar(&o.maxDownloads, "max-concurrent-downloads", uploads.DefaultMaxDownloads, "Downloads one replica streams at once; more get 503 with Retry-After. 0 disables the cap.")
	f.IntVar(&o.maxUserUploads, "max-concurrent-uploads-per-user", uploads.DefaultMaxUploadsPerUser, "Uploads one user may run at once on one replica; more get 429 with Retry-After. Must be below --max-concurrent-uploads, so one user can't take every slot. 0 disables the cap.")
	f.IntVar(&o.maxUserDownloads, "max-concurrent-downloads-per-user", uploads.DefaultMaxDownloadsPerUser, "Downloads one user may run at once on one replica; more get 429 with Retry-After. Must be below --max-concurrent-downloads. 0 disables the cap.")
	goFlags := flag.NewFlagSet("zap", flag.ExitOnError)
	zapOpts.BindFlags(goFlags)
	f.AddGoFlagSet(goFlags)
	return cmd
}

func runUploads(ctx context.Context, o uploadsOptions) error {
	log := ctrl.Log.WithName("uploads")
	if o.bucket == "" {
		return errors.New("--attachments-bucket is required")
	}
	if err := checkUserCap("uploads", o.maxUserUploads, o.maxUploads); err != nil {
		return err
	}
	if err := checkUserCap("downloads", o.maxUserDownloads, o.maxDownloads); err != nil {
		return err
	}
	files, err := attachments.Open(ctx, o.bucket)
	if err != nil {
		return err
	}
	defer files.Close()
	files.MaxSize = o.maxSize

	cfg, err := restConfig(o.miloKubeconfig)
	if err != nil {
		return fmt.Errorf("loading Milo config: %w", err)
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	objects, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	milo := uploads.Milo{Client: kube}
	s := &uploads.Server{
		Files: files, Authn: milo, Authz: milo, Objects: objects,
		Limiter:    ratelimit.NewLimiter(o.perMinute, o.burst),
		DailyBytes: o.dailyBytes,
		Uploads:    uploads.NewSlots(o.maxUploads), Downloads: uploads.NewSlots(o.maxDownloads),
		UploadsPerUser:   uploads.NewUserSlots(o.maxUserUploads),
		DownloadsPerUser: uploads.NewUserSlots(o.maxUserDownloads),
	}
	if o.clamd != "" {
		// Assigned only when set: a nil *scan.Clamd in the interface would
		// not be a nil Scanner.
		clamd, err := scan.NewClamd(o.clamd)
		if err != nil {
			return err
		}
		s.Scanner = clamd
	}
	servers := []*http.Server{}
	if o.metricsAddr != "0" {
		reg := prometheus.NewRegistry()
		reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
		s.Metrics = uploads.NewMetrics(reg)
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
		servers = append(servers, &http.Server{Addr: o.metricsAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second})
		log.Info("Serving metrics", "address", o.metricsAddr)
	}
	servers = append(servers, uploads.NewHTTPServer(o.addr, s.Handler()))
	log.Info("Serving uploads", "address", o.addr)
	return serve(ctx, servers)
}

// checkUserCap refuses a per-user cap that would let one user take every one
// of the replica's slots.
func checkUserCap(kind string, perUser, replica int) error {
	if perUser > 0 && replica > 0 && perUser >= replica {
		return fmt.Errorf("--max-concurrent-%s-per-user (%d) must be below --max-concurrent-%s (%d), so one user can't take every slot", kind, perUser, kind, replica)
	}
	return nil
}
