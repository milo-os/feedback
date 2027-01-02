package main

import (
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"

	"go.miloapis.com/feedback/internal/attachments"
	"go.miloapis.com/feedback/internal/controller"
	"go.miloapis.com/feedback/internal/index"
	"go.miloapis.com/feedback/internal/milo"
	"go.miloapis.com/feedback/internal/version"
	"go.miloapis.com/feedback/internal/webhook"
	feedbackv1alpha1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(feedbackv1alpha1.AddToScheme(scheme))
}

type operatorOptions struct {
	miloKubeconfig          string
	metricsAddr             string
	probeAddr               string
	leaderElect             bool
	leaderElectionNamespace string
	webhookPort             int
	webhookCertDir          string
	submissionLimit         int
	submissionWindow        time.Duration
	attachmentsBucket       string
	attachmentRetention     time.Duration
	digest                  controller.DigestEmail
	security                controller.SecurityEmail
}

func newOperatorCommand() *cobra.Command {
	o := operatorOptions{}
	zapOpts := zap.Options{}
	cmd := &cobra.Command{
		Use:   "operator",
		Short: "Reconcile feedback resources in Milo and serve their admission webhooks",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
			return runOperator(o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.miloKubeconfig, "milo-kubeconfig", "", "Kubeconfig for Milo, where the feedback resources live. Empty uses the in-cluster config.")
	f.StringVar(&o.metricsAddr, "metrics-bind-address", ":8080", "Address the metrics endpoint binds to; 0 disables it.")
	f.StringVar(&o.probeAddr, "health-probe-bind-address", ":8081", "Address the health probes bind to.")
	f.BoolVar(&o.leaderElect, "leader-elect", false, "Elect a leader, so only one replica reconciles. The lease lives in the cluster the operator runs in.")
	f.StringVar(&o.leaderElectionNamespace, "leader-election-namespace", "feedback-system", "Namespace of the leader election lease.")
	f.IntVar(&o.webhookPort, "webhook-port", 9443, "Port the admission webhook server listens on.")
	f.StringVar(&o.webhookCertDir, "webhook-cert-dir", "/etc/kubernetes/pki/webhook", "Directory holding tls.crt and tls.key for the webhook server.")
	f.IntVar(&o.submissionLimit, "submission-limit", 5, "Submissions a user may send per --submission-window; 0 disables the limit.")
	f.DurationVar(&o.submissionWindow, "submission-window", 10*time.Minute, "Window for --submission-limit.")
	f.StringVar(&o.attachmentsBucket, "attachments-bucket", "", "Bucket URL for attachments, shared with feedback-uploads. Empty refuses attachments.")
	f.DurationVar(&o.attachmentRetention, "attachment-retention", controller.DefaultAttachmentRetention, "How long a submission keeps its attachments after its decision; then the operator deletes them and the submission stays. 0 keeps them until the submission is deleted.")
	f.IntVar(&o.digest.Hour, "digest-hour", 15, "UTC hour of the day the daily digest emails are sent at, 0 to 23.")
	f.StringVar(&o.digest.PortalURL, "portal-url", "", "The cloud portal's address, e.g. https://cloud.datum.net. Digest emails and reporters' security report emails link into it. Empty sends no digest emails.")
	f.StringVar(&o.security.TeamAddress, "security-email", "", "Address told about each new security report, with a link and nothing from the report. Empty sends no security report emails, to reporters either.")
	f.StringVar(&o.security.StaffPortalURL, "staff-portal-url", "", "The staff portal's address, e.g. https://staff.datum.net. Needed with --security-email, which links into it.")
	f.StringVar(&o.security.Namespace, "security-email-namespace", "milo-system", "Milo namespace the security report Emails are created in.")
	f.StringVar(&o.digest.Namespace, "digest-email-namespace", "milo-system", "Milo namespace the digest Emails are created in.")
	f.StringVar(&o.digest.Template, "digest-email-template", "feedback-digest", "Name of the digest EmailTemplate.")
	goFlags := flag.NewFlagSet("zap", flag.ExitOnError)
	zapOpts.BindFlags(goFlags)
	f.AddGoFlagSet(goFlags)
	return cmd
}

func runOperator(o operatorOptions) error {
	log := ctrl.Log.WithName("setup")
	i := version.Get()
	log.Info("Starting feedback operator", "version", i.Version, "gitCommit", i.GitCommit)

	if o.digest.Hour < 0 || o.digest.Hour > 23 {
		return fmt.Errorf("--digest-hour must be 0 to 23, not %d", o.digest.Hour)
	}
	if o.digest.PortalURL == "" {
		log.Info("No --portal-url; digest emails won't be sent")
	}

	if o.security.TeamAddress == "" {
		log.Info("No --security-email; security report emails won't be sent")
	} else if o.security.StaffPortalURL == "" {
		return errors.New("--security-email needs --staff-portal-url, which its emails link into")
	}
	o.security.PortalURL = o.digest.PortalURL

	miloConfig, err := restConfig(o.miloKubeconfig)
	if err != nil {
		return fmt.Errorf("loading Milo config: %w", err)
	}
	// The lease lives where the operator runs, not in Milo.
	localConfig, err := rest.InClusterConfig()
	if err != nil {
		localConfig = miloConfig
	}

	mgr, err := ctrl.NewManager(miloConfig, ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsserver.Options{BindAddress: o.metricsAddr},
		HealthProbeBindAddress:        o.probeAddr,
		LeaderElection:                o.leaderElect,
		LeaderElectionID:              "feedback.miloapis.com",
		LeaderElectionNamespace:       o.leaderElectionNamespace,
		LeaderElectionConfig:          localConfig,
		LeaderElectionReleaseOnCancel: true,
		WebhookServer:                 ctrlwebhook.NewServer(ctrlwebhook.Options{Port: o.webhookPort, CertDir: o.webhookCertDir}),
	})
	if err != nil {
		return fmt.Errorf("creating manager: %w", err)
	}

	ctx := ctrl.SetupSignalHandler()
	if err := index.Add(ctx, mgr); err != nil {
		return fmt.Errorf("adding indexes: %w", err)
	}
	var files *attachments.Store
	if o.attachmentsBucket != "" {
		if files, err = attachments.Open(ctx, o.attachmentsBucket); err != nil {
			return err
		}
		defer files.Close()
	} else {
		log.Info("No --attachments-bucket; submissions and reports with attachments will be refused")
	}
	webhook.Register(mgr, webhook.Options{SubmissionLimit: o.submissionLimit, SubmissionWindow: o.submissionWindow, Files: files})

	users, err := milo.NewClient(miloConfig)
	if err != nil {
		return fmt.Errorf("creating Milo user client: %w", err)
	}
	if err := controller.Setup(ctx, mgr, controller.Options{Users: users, Files: files, Retention: o.attachmentRetention, Digest: o.digest, Security: o.security}); err != nil {
		return fmt.Errorf("setting up controllers: %w", err)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	// Ready only once the webhook server answers TLS: Milo calls the
	// admission webhooks with failurePolicy Fail, so a pod that took
	// traffic before then would fail requests during rollouts.
	// GetWebhookServer also registers the server with the manager.
	if err := mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
		return err
	}

	log.Info("Starting manager")
	return mgr.Start(ctx)
}

// restConfig loads kubeconfig, or the in-cluster config when it is empty.
func restConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig == "" {
		return rest.InClusterConfig()
	}
	return clientcmd.BuildConfigFromFlags("", kubeconfig)
}
