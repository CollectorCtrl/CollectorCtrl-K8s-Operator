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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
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
	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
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
	utilruntime.Must(v1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// The operator runs as two Deployments from one image. The observer reports to
// CollectorCtrl; it holds credentials on a volume with one writer, so there is
// exactly one. The injector adds agents to pods and watches canaries; it has no
// credentials and runs in several replicas.
const (
	modeObserver = "observer"
	modeInjector = "injector"
)

// drainDelay is how long an injector keeps answering after it was told to
// stop: the API server may call it until every node knows that it is leaving.
const drainDelay = 10 * time.Second

func main() {
	var o options
	flag.StringVar(&o.mode, "mode", modeObserver, "What to run: "+modeObserver+" or "+modeInjector+" (the Java auto-instrumentation webhook and canary watch).")
	flag.StringVar(&o.metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&o.probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&o.leaderElect, "leader-elect", false, "Take a Lease before observing. The injector always does so for its canary watch.")
	zapOptions := zap.Options{Development: true}
	zapOptions.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOptions)))

	ctx := ctrl.SetupSignalHandler()
	var mgr ctrl.Manager
	var err error
	switch o.mode {
	case modeObserver:
		mgr, err = newObserver(o)
	case modeInjector:
		mgr, err = newInjector(ctx, o)
		ctx = delayed(ctx, drainDelay)
	default:
		err = fmt.Errorf("unknown mode %q", o.mode)
	}
	if err != nil {
		setupLog.Error(err, "unable to set up", "mode", o.mode)
		os.Exit(1)
	}
	setupLog.Info("starting manager", "version", version, "mode", o.mode, "namespace", os.Getenv("POD_NAMESPACE"))
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

type options struct {
	mode, metricsAddr, probeAddr string
	leaderElect                  bool
}

// delayed returns a context that ends some time after parent.
func delayed(parent context.Context, d time.Duration) context.Context {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	context.AfterFunc(parent, func() { time.AfterFunc(d, cancel) })
	return ctx
}

// newInjector serves the pod webhook on every replica and watches canaries on
// the one that holds the Lease.
func newInjector(ctx context.Context, o options) (ctrl.Manager, error) {
	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		return nil, errors.New("POD_NAMESPACE is not set")
	}
	certDir := envOr("WEBHOOK_CERT_DIR", "/tmp/k8s-webhook-server/serving-certs")
	names := webhook.ServiceDNSNames(envOr("WEBHOOK_SERVICE_NAME", "collectorctrl-operator-webhook"), namespace)
	ca, renewAt, err := webhook.Certificates(certDir, names, webhook.CertificateValidity)
	if err != nil {
		return nil, fmt.Errorf("webhook certificate: %w", err)
	}
	optedIn, err := labels.Parse(v1.LabelInstrumentJava)
	if err != nil {
		return nil, err
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		// Only pods that ask for an agent, and ConfigMaps not at all: both would
		// take most of the memory in a large cluster.
		Cache: cache.Options{
			DefaultTransform: cache.TransformStripManagedFields(),
			ByObject:         map[client.Object]cache.ByObject{&corev1.Pod{}: {Label: optedIn}},
		},
		Client:                        client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.ConfigMap{}}}},
		Metrics:                       server.Options{BindAddress: o.metricsAddr},
		HealthProbeBindAddress:        o.probeAddr,
		LeaderElection:                true,
		LeaderElectionID:              envOr("LEASE_NAME", "collectorctrl-operator-injector"),
		LeaderElectionNamespace:       namespace,
		LeaderElectionReleaseOnCancel: true,
		WebhookServer:                 ctrlwebhook.NewServer(ctrlwebhook.Options{Port: 9443, CertDir: certDir}),
	})
	if err != nil {
		return nil, err
	}
	// A replica that is not the leader starts no controller. Without this its
	// first answer would wait for the caches to fill.
	for _, obj := range []client.Object{&corev1.Pod{}, &appsv1.Deployment{}, &appsv1.ReplicaSet{}, &appsv1.StatefulSet{}, &appsv1.DaemonSet{}, &v1.Instrumentation{}} {
		if _, err := mgr.GetCache().GetInformer(ctx, obj, cache.BlockUntilSynced(false)); err != nil {
			return nil, err
		}
	}

	webhookName := envOr("WEBHOOK_CONFIGURATION_NAME", "collectorctrl-operator-java")
	mgr.GetWebhookServer().Register(webhook.Path, &admission.Webhook{Handler: &webhook.PodInjector{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), OperatorNamespace: namespace,
		OwnWebhookName: webhookName, Registry: registry.NewReader(), Decoder: admission.NewDecoder(mgr.GetScheme()),
	}})
	publisher := &webhook.CABundlePublisher{Reader: mgr.GetAPIReader(), Client: mgr.GetClient(), Name: webhookName, CABundle: ca,
		Dir: certDir, DNSNames: names, RenewAt: renewAt, Validity: webhook.CertificateValidity}
	return mgr, errors.Join(
		mgr.Add(publisher),
		(&controllers.InstrumentationReconciler{Client: mgr.GetClient(), OperatorNamespace: namespace}).SetupWithManager(mgr),
		mgr.AddHealthzCheck("healthz", healthz.Ping),
		mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()),
		mgr.AddReadyzCheck("ca", publisher.Ready),
	)
}

// newObserver observes collectors and reports them, the inventory and the
// readiness of applications to CollectorCtrl.
func newObserver(o options) (ctrl.Manager, error) {
	tlsConfig, err := opamp.TLSConfig(os.Getenv("OPAMP_CA_FILE"))
	if err != nil {
		return nil, fmt.Errorf("invalid OpAMP TLS configuration: %w", err)
	}
	namespace := os.Getenv("WATCH_NAMESPACE")
	cacheOptions := cache.Options{}
	if namespace != "" {
		cacheOptions.DefaultNamespaces = map[string]cache.Config{namespace: {}}
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Cache:                  cacheOptions,
		Metrics:                server.Options{BindAddress: o.metricsAddr},
		HealthProbeBindAddress: o.probeAddr,
		LeaderElection:         o.leaderElect,
		LeaderElectionID:       "collectorctrl.io",
	})
	if err != nil {
		return nil, err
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
			return nil, fmt.Errorf("set CLUSTER_ID or grant get access to namespace kube-system: %w", err)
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
		return nil, err
	}
	// Label opt-in discovery: workloads labelled collectorctrl.io/observe=true.
	for _, l := range controllers.NewLabelReconcilers(monitors) {
		if err = l.SetupWithManager(mgr); err != nil {
			return nil, fmt.Errorf("label discovery of %s: %w", l.Kind, err)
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
		observer.InstrumentationEnabled = os.Getenv("INSTRUMENTATION") == "true"
		observer.Version = version
		var rejected []string
		if observer.NamespaceLabels, rejected = controllers.NamespaceLabelKeys(os.Getenv("READINESS_NAMESPACE_LABELS")); len(rejected) > 0 {
			setupLog.Info("ignoring entries of READINESS_NAMESPACE_LABELS: not a label key, or more than 10", "entries", rejected)
		}
		if err := mgr.Add(observer); err != nil {
			return nil, err
		}
	}

	setupLog.Info("observing", "watchNamespace", namespace, "clusterID", clusterID)
	return mgr, errors.Join(
		mgr.AddHealthzCheck("healthz", healthz.Ping),
		mgr.AddReadyzCheck("readyz", healthz.Ping),
	)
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
