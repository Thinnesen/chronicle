// Command manager runs the chronicle controller: the reconcilers, the admission webhooks and the metrics.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"os"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"go.opentelemetry.io/otel"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	chroniclev1alpha1 "github.com/Thinnesen/chronicle/api/v1alpha1"
	"github.com/Thinnesen/chronicle/internal/archive"
	"github.com/Thinnesen/chronicle/internal/controller"
	"github.com/Thinnesen/chronicle/internal/telemetry"
	webhookv1alpha1 "github.com/Thinnesen/chronicle/internal/webhook/v1alpha1"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(chroniclev1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var webhookPort int
	var enableLeaderElection bool
	var leaseDuration, renewDeadline, retryPeriod time.Duration
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	// A slow etcd needs longer lease timings: with the defaults, the leader can lose its lease and exit.
	flag.DurationVar(&leaseDuration, "leader-elect-lease-duration", 15*time.Second,
		"The time that a replica waits before it takes the lease of a leader that does not renew it.")
	flag.DurationVar(&renewDeadline, "leader-elect-renew-deadline", 10*time.Second,
		"The time that the leader tries to renew its lease before it stops. Keep it below the lease duration.")
	flag.DurationVar(&retryPeriod, "leader-elect-retry-period", 2*time.Second,
		"The time between two tries to get or renew the lease.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "Port the webhook server listens on. "+
		"Defaults to 9443. Set -1 to disable the webhook server.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	opts := zap.Options{
		Development: true,
	}
	var executorImage, archiveDSNFile string
	var executorImageVolume bool
	var workflowWorkers, podCreateBurst int
	var podCreateQPS float64
	var archiveRetention time.Duration
	flag.IntVar(&workflowWorkers, "workflow-workers", 32,
		"The number of runs that the controller reconciles at the same time.")
	flag.Float64Var(&podCreateQPS, "pod-create-qps", 0,
		"The largest number of workflow Pods that the controller creates each second, for all runs. 0 means no limit.")
	flag.IntVar(&podCreateBurst, "pod-create-burst", 10,
		"The number of workflow Pods that the controller can create at once above --pod-create-qps.")
	flag.StringVar(&archiveDSNFile, "archive-dsn-file", "",
		"A file with the PostgreSQL DSN of the archive. Without it, runs are not archived.")
	flag.DurationVar(&archiveRetention, "archive-retention", 0,
		"Delete archived runs, finished tasks and step cache entries older than this, for example 2160h. 0 keeps them.")
	flag.StringVar(&executorImage, "executor-image", os.Getenv("CHRONICLE_EXECUTOR_IMAGE"),
		"The image with the chronicle-exec binary for workflow Pods. The default is $CHRONICLE_EXECUTOR_IMAGE.")
	flag.BoolVar(&executorImageVolume, "executor-image-volume", true,
		"Mount the executor image as an image volume, so that most Pods need no init container. "+
			"Turn it off for container runtimes without image volumes (containerd before 2.1, CRI-O before 1.31).")
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
		Port:    webhookPort,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "7cc4d9f8.thinnesen.com",
		LeaseDuration:          &leaseDuration,
		RenewDeadline:          &renewDeadline,
		RetryPeriod:            &retryPeriod,
		// Cache only the Pods of workflows, not all Pods of the cluster.
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {Label: workflowPodSelector()},
		}},
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	if executorImage == "" {
		setupLog.Error(nil, "Set --executor-image or CHRONICLE_EXECUTOR_IMAGE")
		os.Exit(1)
	}
	if podCreateQPS < 0 || (podCreateQPS > 0 && podCreateBurst < 1) {
		setupLog.Error(nil, "Set --pod-create-qps to 0 or more, and --pod-create-burst to 1 or more")
		os.Exit(1)
	}
	workflows := &controller.WorkflowReconciler{
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		ExecutorImage:       executorImage,
		ExecutorImageVolume: executorImageVolume,
		APIReader:           mgr.GetAPIReader(),
		Recorder:            mgr.GetEventRecorder("chronicle-controller"),
		Workers:             workflowWorkers,
	}
	if podCreateQPS > 0 {
		workflows.PodCreateLimiter = rate.NewLimiter(rate.Limit(podCreateQPS), podCreateBurst)
	}
	shutdownTraces, err := telemetry.Setup(context.Background(), "chronicle-controller")
	if err != nil {
		setupLog.Error(err, "Failed to set up the traces")
		os.Exit(1)
	}
	defer func() { _ = shutdownTraces(context.Background()) }()
	if telemetry.Enabled() {
		workflows.Tracer = otel.Tracer("chronicle-controller")
	}
	if archiveDSNFile != "" {
		store, err := archive.OpenFile(context.Background(), archiveDSNFile)
		if err != nil {
			setupLog.Error(err, "Failed to open the archive")
			os.Exit(1)
		}
		defer store.Close()
		workflows.Archive = store
		workflows.Tasks = store
		workflows.TaskEvents = store
		workflows.Cache = store
		ctrlmetrics.Registry.MustRegister(controller.NewQueueCollector(store))
		sweeper := &controller.TaskSweeper{Reader: mgr.GetClient(), Tasks: store, Every: 30 * time.Second}
		if err := mgr.Add(sweeper); err != nil {
			setupLog.Error(err, "Failed to add the task sweeper")
			os.Exit(1)
		}
		if archiveRetention > 0 {
			pruner := &controller.ArchivePruner{Store: store, Retention: archiveRetention, Every: time.Hour}
			if err := mgr.Add(pruner); err != nil {
				setupLog.Error(err, "Failed to add the archive pruner")
				os.Exit(1)
			}
		}
	}
	if err := workflows.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "workflow")
		os.Exit(1)
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1alpha1.SetupWorkflowWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "Workflow")
			os.Exit(1)
		}
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1alpha1.SetupWorkflowTemplateWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "WorkflowTemplate")
			os.Exit(1)
		}
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1alpha1.SetupClusterWorkflowTemplateWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "ClusterWorkflowTemplate")
			os.Exit(1)
		}
	}
	if err := (&controller.CronWorkflowReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Archive:  workflows.Archive != nil,
		Recorder: mgr.GetEventRecorder("chronicle-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "cronworkflow")
		os.Exit(1)
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1alpha1.SetupCronWorkflowWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "CronWorkflow")
			os.Exit(1)
		}
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}
	// The Pod is ready only when the webhook serves. Before, a new Pod got admission calls too early, and they failed
	// with "connection refused".
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
			setupLog.Error(err, "Failed to set up the webhook ready check")
			os.Exit(1)
		}
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

// workflowPodSelector selects the Pods that have the workflow UID label.
func workflowPodSelector() labels.Selector {
	req, err := labels.NewRequirement(controller.LabelWorkflowUID, selection.Exists, nil)
	if err != nil {
		panic(err)
	}
	return labels.NewSelector().Add(*req)
}
