// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package controllers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/open-telemetry/opamp-go/protobufs"
	opampserver "github.com/open-telemetry/opamp-go/server"
	servertypes "github.com/open-telemetry/opamp-go/server/types"
)

func TestLooksLikeCollector(t *testing.T) {
	yes := []string{
		"otel/opentelemetry-collector-contrib:0.112.0",
		"ghcr.io/open-telemetry/opentelemetry-collector-releases/opentelemetry-collector-k8s:0.140.0",
		"quay.io/signalfx/splunk-otel-collector:0.162.0",
		"public.ecr.aws/aws-observability/aws-otel-collector:v0.40.0",
		"registry.corp/platform/otelcol-custom@sha256:abc",
		"docker.io/grafana/alloy:v1.5.0",
	}
	no := []string{"nginx:1.27", "ghcr.io/acme/payments-api:otel-collector", "localhost:5000/payments:otelcol"}
	for _, img := range yes {
		if !looksLikeCollector(img) {
			t.Errorf("missed collector image %s", img)
		}
	}
	for _, img := range no {
		if looksLikeCollector(img) {
			t.Errorf("false positive %s", img)
		}
	}
	// Tags never count: an app tagged "otel-collector" is not a collector.
	if looksLikeCollector("ghcr.io/acme/payments-api:otel-collector") {
		t.Error("tag matched as repository")
	}
}

func deploymentWith(name string, labels map[string]string, images ...string) *appsv1.Deployment {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "obs", UID: types.UID("uid-" + name), Labels: labels}}
	for i, img := range images {
		d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: []string{"app", "collector"}[i%2], Image: img})
	}
	return d
}

func TestClusterInventoryMarksObservedWorkloads(t *testing.T) {
	agent := labelledAgent()
	agent.Spec.Template.Spec.Containers[0].Image = "otel/opentelemetry-collector-contrib:0.112.0"
	monitored := deploymentWith("gateway", map[string]string{"app.kubernetes.io/instance": "platform"}, "otel/opentelemetry-collector-k8s:0.140.0")
	candidate := deploymentWith("legacy", nil, "busybox:1", "quay.io/signalfx/splunk-otel-collector:0.162.0")
	app := deploymentWith("payments", nil, "ghcr.io/acme/payments-api:1.0")
	cr := &v1.CollectorMonitor{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "obs"},
		Spec: v1.CollectorMonitorSpec{WorkloadSelector: v1.WorkloadSelector{Kind: "Deployment", Name: "gateway"}}}
	r := fixture(t, agent, monitored, candidate, app, cr)
	r.ClusterID = "cluster-1"
	inv, err := (&ClusterObserver{Monitors: r, ClusterName: "prod-eu"}).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if inv.ClusterID != "cluster-1" || inv.ClusterName != "prod-eu" || inv.Source != "kubernetes-api" {
		t.Fatalf("header: %+v", inv)
	}
	got := map[string]string{}
	for _, c := range inv.Collectors {
		state := "candidate"
		if c.OptedIn {
			state = "opted-in"
		} else if c.Monitored {
			state = "monitored"
		}
		got[c.Kind+"/"+c.Name] = state + "|" + c.Container + "|" + c.Stack
	}
	want := map[string]string{
		"DaemonSet/agent":    "opted-in|otel|coralogix-otel",
		"Deployment/gateway": "monitored|app|platform",
		"Deployment/legacy":  "candidate|collector|legacy",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q want %q", k, got[k], v)
		}
	}
}

func TestClusterInventoryOnVendorCharts(t *testing.T) {
	objects := decodeManifests(t, "testdata/vendorcharts/splunk.yaml")
	objects = append(objects, decodeManifests(t, "testdata/vendorcharts/coralogix.yaml")...)
	r := fixture(t, objects...)
	r.ClusterID = "c"
	inv, err := (&ClusterObserver{Monitors: r}).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, c := range inv.Collectors {
		names[c.Name] = true
	}
	for _, n := range []string{"splunk-splunk-otel-collector-agent", "splunk-splunk-otel-collector-k8s-cluster-receiver", "splunk-splunk-otel-collector", "coralogix-opentelemetry-agent", "coralogix-opentelemetry-collector"} {
		if !names[n] {
			t.Errorf("vendor collector %s not listed as a candidate (have %v)", n, names)
		}
	}
}

// RELI-6, SERV-12: the first readiness report reaches the server right after
// the operator started, and again after every reconnect, although its content
// did not change and the interval is far from over.
func TestReadinessIsSentAfterEveryConnect(t *testing.T) {
	defer func(d time.Duration) { reconnectPause = d }(reconnectPause)
	reconnectPause = 10 * time.Millisecond
	reports := make(chan servertypes.Connection, 100)
	versions := make(chan string, 100)
	callbacks := servertypes.ConnectionCallbacks{
		OnMessage: func(_ context.Context, c servertypes.Connection, m *protobufs.AgentToServer) *protobufs.ServerToAgent {
			for _, a := range m.GetAgentDescription().GetNonIdentifyingAttributes() {
				if a.Key == "collectorctrl.operator.version" {
					versions <- a.Value.GetStringValue()
				}
			}
			if cm := m.CustomMessage; cm != nil && cm.Type == "k8s_instrumentation_readiness_v1" {
				reports <- c
			}
			return &protobufs.ServerToAgent{InstanceUid: m.InstanceUid}
		},
	}
	callbacks.SetDefaults()
	handler, connContext, err := opampserver.New(nil).Attach(opampserver.Settings{Callbacks: servertypes.Callbacks{
		OnConnecting: func(*http.Request) servertypes.ConnectionResponse {
			return servertypes.ConnectionResponse{Accept: true, ConnectionCallbacks: callbacks}
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(handler))
	srv.Config.ConnContext = connContext
	srv.StartTLS()
	defer srv.Close()

	app := appDeployment("shop", "orders", corev1.Container{Name: "app", Image: "acme/orders:1", Command: []string{"java"}})
	o := readinessFixture(t, false, app)
	o.ReadinessEnabled, o.Interval, o.Version = true, time.Hour, "0.10.0"
	r := o.Monitors
	r.DefaultServer, r.CredentialDirectory, r.EnrollmentToken = "wss"+strings.TrimPrefix(srv.URL, "https"), t.TempDir(), "cce_dummy"
	r.TLSConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = o.Start(ctx) }()
	defer func() { cancel(); <-done }()

	next := func(when string) servertypes.Connection {
		t.Helper()
		select {
		case c := <-reports:
			return c
		case <-time.After(15 * time.Second):
			t.Fatalf("no readiness report after %s", when)
			return nil
		}
	}
	first := next("the start")
	if len(versions) == 0 || <-versions != "0.10.0" {
		t.Error("the connection does not name the operator's version")
	}
	if err := first.Disconnect(); err != nil {
		t.Fatal(err)
	}
	for next("the reconnect") == first { // a report that was already under way
	}
}

// CRIT-3: a credential in any part of an exporter URL stays in the cluster,
// and the destination is still resolved.
func TestObservedExporterEndpointsCarryNoCredentials(t *testing.T) {
	_, base := labelFixture(t)
	in := base.analyse(context.Background(), &v1.CollectorMonitor{ObjectMeta: metav1.ObjectMeta{Namespace: "obs"}}, labelledAgent(), "DaemonSet", `
exporters:
  otlphttp/user: {endpoint: "https://svc:SECRET@gateway-svc.obs:4318/v1"}
  otlphttp/path: {endpoint: "https://collectors.example.com/receiver/v1/http/SECRET"}
  otlphttp/query: {endpoint: "https://ingest.example.com:443?api_key=SECRET"}
  otlphttp/default: {endpoint: "${env:URL:-https://u:SECRET@h}"}
  loadbalancing: {resolver: {static: {hostnames: ["u:SECRET@gateway-svc:4317"]}}}
service:
  pipelines:
    traces: {receivers: [otlp], exporters: [otlphttp/user, otlphttp/path, otlphttp/query, otlphttp/default, loadbalancing]}
`)
	got := map[string]string{}
	for _, e := range in.exports {
		got[e.Exporter] = e.Endpoint + " " + e.Target + " " + e.Name
	}
	want := map[string]string{
		"otlphttp/user":    "https://gateway-svc.obs:4318 workload gateway",
		"otlphttp/path":    "https://collectors.example.com external collectors.example.com",
		"otlphttp/query":   "https://ingest.example.com:443 external ingest.example.com",
		"otlphttp/default": "${env:URL} unresolved ",
		"loadbalancing":    "gateway-svc:4317 workload gateway",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q want %q", k, got[k], v)
		}
	}
}
