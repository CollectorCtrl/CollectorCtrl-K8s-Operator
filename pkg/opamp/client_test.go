// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package opamp

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collectorctrl/collectorctrl/internal/readiness"
	opampclient "github.com/open-telemetry/opamp-go/client"
	opampcltypes "github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
)

type captureClient struct {
	opampclient.OpAMPClient
	message *protobufs.CustomMessage
	health  *protobufs.ComponentHealth
}

func (c *captureClient) SetHealth(h *protobufs.ComponentHealth) error { c.health = h; return nil }
func (c *captureClient) SendCustomMessage(m *protobufs.CustomMessage) (chan struct{}, error) {
	c.message = m
	taken := make(chan struct{})
	close(taken)
	return taken, nil
}

func TestTLSVerificationCannotBeDisabled(t *testing.T) {
	cfg, err := TLSConfig("")
	if err != nil || cfg.InsecureSkipVerify || cfg.MinVersion < tls.VersionTLS12 {
		t.Fatalf("unsafe TLS default: %+v %v", cfg, err)
	}
	file := filepath.Join(t.TempDir(), "invalid.pem")
	if err := os.WriteFile(file, []byte("not a certificate"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := TLSConfig(file); err == nil {
		t.Fatal("invalid CA bundle accepted")
	}
}
func TestReadinessIncludesDesiredInstances(t *testing.T) {
	o := Observation{DesiredPods: 3, ReadyPods: 1, Pods: []PodHealth{{Name: "a", Ready: true}}}
	if readinessHealth(o).Healthy {
		t.Fatal("one ready pod incorrectly marked a three-replica workload healthy")
	}
	o.DesiredPods = 0
	o.ReadyPods = 0
	o.Pods = nil
	if readinessHealth(o).Healthy {
		t.Fatal("scaled-to-zero workload marked healthy")
	}
}
func TestObservationUsesCustomSnapshotNotEffectiveConfig(t *testing.T) {
	capture := &captureClient{}
	c := &Client{client: capture, connected: true}
	o := Observation{Source: "kubernetes-api", DesiredPods: 2, ReadyPods: 1, Pods: []PodHealth{{Name: "a", Ready: true}}}
	if err := c.Report(o); err != nil {
		t.Fatal(err)
	}
	if capture.message == nil || capture.message.Type != "k8s_observation_v1" {
		t.Fatal("observation not sent through versioned custom contract")
	}
	var decoded Observation
	if err := json.Unmarshal(capture.message.Data, &decoded); err != nil || decoded.RuntimeVerified || decoded.ConfigYAML != "" {
		t.Fatalf("snapshot misrepresented runtime config: %v", err)
	}
	if capture.health.ComponentHealthMap["fleet/ready_pods"].Status != "1" {
		t.Fatal("server pod count contract mismatch")
	}
}

func TestClusterInventoryUsesItsOwnContract(t *testing.T) {
	capture := &captureClient{}
	c := &Client{client: capture, connected: true}
	inv := ClusterInventory{Source: "kubernetes-api", ClusterID: "c", Collectors: []CollectorCandidate{{Namespace: "obs", Kind: "DaemonSet", Name: "agent", Image: "otelcol:1"}}}
	if err := c.ReportInventory(inv); err != nil {
		t.Fatal(err)
	}
	if capture.message == nil || capture.message.Type != "k8s_cluster_inventory_v1" || capture.message.Capability != "collectorctrl" {
		t.Fatalf("inventory not sent through its versioned contract: %+v", capture.message)
	}
	var decoded ClusterInventory
	if err := json.Unmarshal(capture.message.Data, &decoded); err != nil || len(decoded.Collectors) != 1 || decoded.Collectors[0].Name != "agent" {
		t.Fatalf("inventory payload: %v %+v", err, decoded)
	}
	disconnected := &captureClient{}
	if err := (&Client{client: disconnected}).ReportInventory(inv); !errors.Is(err, ErrNotConnected) || disconnected.message != nil {
		t.Fatalf("inventory while disconnected must fail and send nothing: %v", err)
	}
}

// queueClient holds one custom message at a time, like the real transport.
type queueClient struct {
	opampclient.OpAMPClient
	queued *protobufs.CustomMessage
	taken  chan struct{}
	sent   []string
	stuck  bool
}

func (c *queueClient) SetHealth(*protobufs.ComponentHealth) error { return nil }
func (c *queueClient) SendCustomMessage(m *protobufs.CustomMessage) (chan struct{}, error) {
	if c.queued != nil {
		taken := c.taken
		c.take()
		return taken, opampcltypes.ErrCustomMessagePending
	}
	c.queued, c.taken = m, make(chan struct{})
	taken := c.taken
	if m.Type != "agent_credential_ack" {
		c.take()
	}
	return taken, nil
}
func (c *queueClient) take() {
	if !c.stuck {
		c.sent = append(c.sent, c.queued.Type)
		close(c.taken)
		c.queued = nil
	}
}

// RELI-6, SERV-12: nil means that the report was handed over.
func TestClusterReportIsSentOrFails(t *testing.T) {
	rep := InstrumentationReadiness{Source: "kubernetes-api", ClusterID: "c"}
	if err := (&Client{client: &captureClient{}}).ReportReadiness(rep); !errors.Is(err, ErrNotConnected) {
		t.Errorf("disconnected: %v", err)
	}
	// The queued acknowledgement goes first; the report follows it.
	q := &queueClient{}
	if err := (&Client{client: q, connected: true, ackPending: true}).ReportReadiness(rep); err != nil {
		t.Fatal(err)
	}
	if strings.Join(q.sent, ",") != "agent_credential_ack,k8s_instrumentation_readiness_v1" {
		t.Errorf("sent %v", q.sent)
	}
	defer func(d time.Duration) { sendTimeout = d }(sendTimeout)
	sendTimeout = 10 * time.Millisecond
	if err := (&Client{client: &queueClient{stuck: true}, connected: true}).ReportReadiness(rep); !errors.Is(err, ErrNotSent) {
		t.Errorf("a report nobody took: %v", err)
	}
}

// SERV-1: the client itself cleans what it sends. Limits of
// k8s_instrumentation_readiness.go on the server.
func TestReadinessIsCleanedBeforeSending(t *testing.T) {
	r := readiness.Container{Name: "app", Language: "java", Verdict: "ready"}
	for i := range 100 {
		r.OTelEnv = append(r.OTelEnv, readiness.OTelVar{Name: fmt.Sprintf("OTEL_V%d", i), Value: "team=pay,\r\nenv=prod" + strings.Repeat("x", 3000), Source: "literal", Resolved: true})
	}
	capture := &captureClient{}
	c := &Client{client: capture, connected: true}
	if err := c.ReportReadiness(InstrumentationReadiness{Source: "kubernetes-api", ClusterID: "c",
		Workloads: []ReadinessWorkload{{Namespace: "shop", Kind: "Deployment", Name: "app", Verdict: "ready", Containers: []readiness.Container{r}}}}); err != nil {
		t.Fatal(err)
	}
	var got InstrumentationReadiness
	if err := json.Unmarshal(capture.message.Data, &got); err != nil {
		t.Fatal(err)
	}
	sent := got.Workloads[0].Containers[0].OTelEnv
	if len(sent) == 0 || len(sent) > 64 {
		t.Errorf("%d variables sent", len(sent))
	}
	for _, v := range sent {
		if len(v.Value) > 2048 || strings.ContainsAny(v.Value, "\r\n") {
			t.Fatalf("%s: the server rejects this value (%d bytes): %.40q", v.Name, len(v.Value), v.Value)
		}
	}
}

func TestTruncatedFindingsKeepBlockers(t *testing.T) {
	c := readiness.Container{Name: "app", Language: "java", Verdict: "conflict"}
	for range 100 {
		c.Findings = append(c.Findings, readiness.Finding{Code: "launcher_set", Severity: "info", Message: "m"})
	}
	c.Findings = append(c.Findings, readiness.Finding{Code: "multiple_vendors", Severity: "blocker", Message: "two"})
	rep := CleanReadiness(InstrumentationReadiness{Workloads: []ReadinessWorkload{{Containers: []readiness.Container{c}}}})
	got := rep.Workloads[0].Containers[0]
	if len(got.Findings) != 64 || got.Findings[0].Code != "multiple_vendors" || got.Findings[63].Code != readiness.CodeEvidenceTruncated || len(got.Reasons) != 64 || got.Reasons[0] != "two" {
		t.Errorf("%d findings, first %+v, last %+v, %d reasons", len(got.Findings), got.Findings[0], got.Findings[len(got.Findings)-1], len(got.Reasons))
	}
}

// Limits of k8s_observation.go and k8s_cluster_inventory.go on the server.
func TestObservationAndInventoryRespectServerLimits(t *testing.T) {
	long := strings.Repeat("x", 3000)
	many := make([]string, 300)
	for i := range many {
		many[i] = long
	}
	o := Observation{Stack: long, ConfigError: long, RoleReasons: many, Receivers: many, Processors: many, Exporters: many,
		Exports: make([]ExportEdge, 300), ConfigYAML: strings.Repeat("\"", 1<<20)}
	o.Exports[0] = ExportEdge{Exporter: long, Endpoint: long, Name: long}
	capture := &captureClient{}
	c := &Client{client: capture, connected: true}
	if err := c.Report(o); err != nil {
		t.Fatal(err)
	}
	var got Observation
	if err := json.Unmarshal(capture.message.Data, &got); err != nil {
		t.Fatal(err)
	}
	if len(capture.message.Data) > 2<<20 || len(got.Stack) > 253 || len(got.ConfigError) > 512 || len(got.RoleReasons) > 16 || len(got.Receivers) > 200 ||
		len(got.Exports) > 200 || len(got.Exporters[0]) > 512 || len(got.Exports[0].Endpoint) > 512 || got.ConfigYAML != "" {
		t.Errorf("observation exceeds the server's limits (%d bytes)", len(capture.message.Data))
	}
	if len(many[0]) != 3000 || len(o.Exports[0].Name) != 3000 {
		t.Error("the caller's lists were changed")
	}
	inv := ClusterInventory{ClusterName: long}
	for range 2500 {
		inv.Collectors = append(inv.Collectors, CollectorCandidate{Namespace: long, Name: long, UID: long, Container: long, Image: long, Stack: long})
	}
	if err := c.ReportInventory(inv); err != nil {
		t.Fatal(err)
	}
	var sent ClusterInventory
	if err := json.Unmarshal(capture.message.Data, &sent); err != nil {
		t.Fatal(err)
	}
	if len(capture.message.Data) > 4<<20 || len(sent.ClusterName) > 253 || len(sent.Collectors) == 0 || len(sent.Collectors) > 2000 || !sent.Truncated ||
		len(sent.Collectors[0].Image) > 512 || len(sent.Collectors[0].Stack) > 253 {
		t.Errorf("inventory exceeds the server's limits (%d bytes, %d collectors)", len(capture.message.Data), len(sent.Collectors))
	}
}
