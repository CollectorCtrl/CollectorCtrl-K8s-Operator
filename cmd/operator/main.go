// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (GKE, EKS, AKS, etc.)
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"github.com/collectorctrl/collectorctrl/pkg/opamp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/collectorctrl/collectorctrl/internal/registry"
	collectorctrlv1alpha1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
	"github.com/collectorctrl/collectorctrl/operator/controllers"
	"github.com/collectorctrl/collectorctrl/operator/webhook"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(collectorctrlv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	tlsConfig, err := opamp.TLSConfig(os.Getenv("OPAMP_CA_FILE"))
	if err != nil {
		setupLog.Error(err, "invalid OpAMP TLS configuration")
		os.Exit(1)
	}
	namespace := os.Getenv("WATCH_NAMESPACE")
	cacheOptions := cache.Options{}
	if namespace != "" {
		cacheOptions.DefaultNamespaces = map[string]cache.Config{namespace: {}}
	}
	// Java auto-instrumentation: pod webhook with a self-managed certificate.
	instrumentation := os.Getenv("INSTRUMENTATION") == "true"
	var caBundle []byte
	webhookServer := ctrlwebhook.NewServer(ctrlwebhook.Options{Port: -1})
	if instrumentation {
		certDir := envOr("WEBHOOK_CERT_DIR", "/tmp/k8s-webhook-server/serving-certs")
		names := webhook.ServiceDNSNames(envOr("WEBHOOK_SERVICE_NAME", "collectorctrl-operator-webhook"), os.Getenv("POD_NAMESPACE"))
		caBundle, err = webhook.GenerateCertificates(certDir, names, 365*24*time.Hour)
		if err != nil {
			setupLog.Error(err, "unable to generate webhook certificates")
			os.Exit(1)
		}
		webhookServer = ctrlwebhook.NewServer(ctrlwebhook.Options{Port: 9443, CertDir: certDir})
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Cache:                  cacheOptions,
		Metrics:                server.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "collectorctrl.io",
		WebhookServer:          webhookServer,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	clusterID := os.Getenv("CLUSTER_ID")
	if clusterID == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		ns := &corev1.Namespace{}
		err = mgr.GetAPIReader().Get(ctx, client.ObjectKey{Name: "kube-system"}, ns)
		cancel()
		if err == nil && ns.UID == "" {
			err = errors.New("namespace kube-system has no UID")
		}
		if err != nil {
			setupLog.Error(fmt.Errorf("set CLUSTER_ID or grant get access to namespace kube-system: %w", err), "cluster identity unavailable")
			os.Exit(1)
		}
		clusterID = string(ns.UID)
	}

	monitors := &controllers.CollectorMonitorReconciler{
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Reader:              mgr.GetAPIReader(),
		DefaultServer:       os.Getenv("OPAMP_SERVER"),
		TLSConfig:           tlsConfig,
		ClusterID:           clusterID,
		ClusterName:         os.Getenv("CLUSTER_NAME"),
		DefaultSecretKey:    os.Getenv("OPAMP_SECRET_KEY"),
		EnrollmentToken:     os.Getenv("OPAMP_ENROLL_TOKEN"),
		AuthMode:            os.Getenv("OPAMP_AUTH_MODE"),
		CredentialDirectory: os.Getenv("OPAMP_CREDENTIAL_DIRECTORY"),
	}
	if err = monitors.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "CollectorMonitor")
		os.Exit(1)
	}
	// Label opt-in discovery: workloads labelled collectorctrl.io/observe=true.
	for _, l := range controllers.NewLabelReconcilers(monitors) {
		if err = l.SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "label-discovery", "kind", l.Kind)
			os.Exit(1)
		}
	}

	// Cluster connection: one per cluster, for cluster-scoped data such as the
	// list of collector-like workloads that have not opted in. Metadata only.
	if os.Getenv("CLUSTER_OBSERVER") != "false" {
		observer := &controllers.ClusterObserver{
			Monitors: monitors, ClusterName: os.Getenv("CLUSTER_NAME"), Interval: time.Minute,
			APIReader:        mgr.GetAPIReader(),
			ReadinessEnabled: os.Getenv("READINESS") != "false",
		}
		if d, err := time.ParseDuration(os.Getenv("READINESS_INTERVAL")); err == nil {
			observer.ReadinessInterval = d
		}
		observer.OperatorNamespace = os.Getenv("POD_NAMESPACE")
		observer.ReadinessExclude = readinessExclusions(os.Getenv("READINESS_EXCLUDE_NAMESPACES"), os.Getenv("POD_NAMESPACE"))
		observer.InstrumentationEnabled = instrumentation
		observer.Version = version
		var rejected []string
		if observer.NamespaceLabels, rejected = controllers.NamespaceLabelKeys(os.Getenv("READINESS_NAMESPACE_LABELS")); len(rejected) > 0 {
			setupLog.Info("ignoring entries of READINESS_NAMESPACE_LABELS: not a label key, or more than 10", "entries", rejected)
		}
		if err := mgr.Add(observer); err != nil {
			setupLog.Error(err, "unable to add cluster observer")
			os.Exit(1)
		}
	}

	if instrumentation {
		webhookName := envOr("WEBHOOK_CONFIGURATION_NAME", "collectorctrl-operator-java")
		injector := &webhook.PodInjector{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), OperatorNamespace: os.Getenv("POD_NAMESPACE"),
			OwnWebhookName: webhookName, Registry: registry.NewReader(), Decoder: admission.NewDecoder(mgr.GetScheme()),
		}
		mgr.GetWebhookServer().Register(webhook.Path, &admission.Webhook{Handler: injector})
		if err := mgr.Add(&webhook.CABundlePublisher{Reader: mgr.GetAPIReader(), Client: mgr.GetClient(), Name: webhookName, CABundle: caBundle}); err != nil {
			setupLog.Error(err, "unable to add webhook CA publisher")
			os.Exit(1)
		}
		if err := (&controllers.InstrumentationReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Instrumentation")
			os.Exit(1)
		}
		if err := mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
			setupLog.Error(err, "unable to set up webhook ready check")
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager", "version", version, "namespace", os.Getenv("POD_NAMESPACE"), "watchNamespace", namespace, "clusterID", clusterID, "instrumentation", instrumentation)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// readinessExclusions returns the namespaces the readiness scan skips: the
// configured list (or the Kubernetes system namespaces) plus the operator's own.
func readinessExclusions(configured, own string) []string {
	var out []string
	if strings.TrimSpace(configured) == "" {
		out = append(out, controllers.DefaultReadinessExclusions...)
	} else {
		for _, ns := range strings.Split(configured, ",") {
			if ns = strings.TrimSpace(ns); ns != "" {
				out = append(out, ns)
			}
		}
	}
	if own != "" {
		out = append(out, own)
	}
	return out
}

func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}
