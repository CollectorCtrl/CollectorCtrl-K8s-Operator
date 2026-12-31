// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package opamp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sync"
	"time"

	"github.com/collectorctrl/collectorctrl/internal/readiness"
	"github.com/collectorctrl/collectorctrl/pkg/api"
	opampclient "github.com/open-telemetry/opamp-go/client"
	opampcltypes "github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
)

type ClientConfig struct {
	Endpoint            string
	EnrollmentToken     string
	LegacySecret        string // opt-in migration only; never used after a credential is issued
	CredentialDirectory string
	TLSConfig           *tls.Config
	AgentID             string
	AgentType           api.AgentType
	Labels              map[string]string
}

// Observation is a Kubernetes API snapshot, never a runtime effective config.
// Keep this versioned wire contract in sync with the server's K8sObservation.
type Observation struct {
	Source                string      `json:"source"`
	RuntimeVerified       bool        `json:"runtime_verified"`
	ObservedAt            time.Time   `json:"observed_at"`
	ReportIntervalSeconds int64       `json:"report_interval_seconds,omitempty"`
	Namespace             string      `json:"namespace"`
	WorkloadKind          string      `json:"workload_kind"`
	WorkloadName          string      `json:"workload_name"`
	WorkloadUID           string      `json:"workload_uid"`
	CollectorContainer    string      `json:"collector_container"`
	ConfigMapName         string      `json:"configmap_name"`
	ConfigMapKey          string      `json:"configmap_key"`
	ResourceVersion       string      `json:"resource_version"`
	ConfigHash            string      `json:"config_hash"`
	ConfigYAML            string      `json:"config_yaml,omitempty"`
	DesiredPods           int         `json:"desired_pods"`
	ReadyPods             int         `json:"ready_pods"`
	Pods                  []PodHealth `json:"pods"`

	// Fields below are additive and optional (operator v0.7+). They are
	// inferred from the mounted configuration, never from the running process.
	Discovery   string       `json:"discovery,omitempty"`    // "label" or "collectormonitor"
	Stack       string       `json:"stack,omitempty"`        // group of workloads deployed together
	StackSource string       `json:"stack_source,omitempty"` // annotation, otel-operator, helm-release, argocd-app, standalone
	Role        string       `json:"role,omitempty"`         // agent, gateway, cluster-receiver, all-in-one, unknown
	RoleSource  string       `json:"role_source,omitempty"`  // inferred or annotation
	RoleReasons []string     `json:"role_reasons,omitempty"`
	Receivers   []string     `json:"receivers,omitempty"` // component IDs used in pipelines
	Processors  []string     `json:"processors,omitempty"`
	Exporters   []string     `json:"exporters,omitempty"`
	Exports     []ExportEdge `json:"exports,omitempty"`
	ConfigError string       `json:"config_error,omitempty"` // set when the config could not be analysed
}

// ExportEdge is where one exporter sends data. Target is workload, service,
// external, local or unresolved.
type ExportEdge struct {
	Exporter  string `json:"exporter"`
	Endpoint  string `json:"endpoint"`
	Target    string `json:"target"`
	Namespace string `json:"namespace,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Name      string `json:"name,omitempty"`
	Service   string `json:"service,omitempty"`
}
type PodHealth struct {
	UID         string `json:"uid,omitempty"`
	Terminating bool   `json:"terminating,omitempty"`
	Name        string `json:"name"`
	Node        string `json:"node"`
	Ready       bool   `json:"ready"`
	Phase       string `json:"phase"`
	Image       string `json:"image"`
	Restarts    int32  `json:"restarts"`
	Reason      string `json:"reason,omitempty"`
}

type Client struct {
	config          ClientConfig
	client          opampclient.OpAMPClient
	mu              sync.RWMutex
	connected       bool
	credential      string
	authError       error
	connectionError error
	ackPending      bool
	sendMu          sync.Mutex
	stopOnce        sync.Once
	// last logged connection state, to log transitions only
	loggedConnected bool
	loggedError     string
	loggedOnce      bool
	connects        chan struct{}
}

// Errors of the cluster reports. The report was not delivered; send it again.
var (
	ErrNotConnected = errors.New("not connected to the CollectorCtrl server")
	ErrNotSent      = errors.New("report still waits for the connection to send it")
)

// sendTimeout bounds the wait for the transport to take a cluster report.
var sendTimeout = 10 * time.Second

func NewClient(cfg ClientConfig) *Client {
	return &Client{config: cfg, connects: make(chan struct{}, 1)}
}

// Connects receives a value after the connection was (re)established. The
// server may have missed or lost earlier reports by then.
func (c *Client) Connects() <-chan struct{} { return c.connects }

// TLSConfig trusts system CAs and optionally an additional PEM CA bundle.
// There is intentionally no skip-verification option.
func TLSConfig(caFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile == "" {
		return cfg, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read OpAMP CA bundle: %w", err)
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("OpAMP CA bundle contains no valid certificates")
	}
	cfg.RootCAs = roots
	return cfg, nil
}

func (c *Client) Start(ctx context.Context) error {
	endpoint, err := ApprovedEndpoint(c.config.Endpoint, "")
	if err != nil {
		return err
	}
	c.config.Endpoint = endpoint
	if err := c.prepareCredentials(); err != nil {
		return err
	}
	c.client = opampclient.NewWebSocket(nil)
	if err := c.client.SetCustomCapabilities(&protobufs.CustomCapabilities{Capabilities: []string{"collectorctrl", "credentials"}}); err != nil {
		return err
	}
	attrs := []*protobufs.KeyValue{}
	for k, v := range c.config.Labels {
		attrs = append(attrs, keyVal(k, v))
	}
	if err := c.client.SetAgentDescription(&protobufs.AgentDescription{
		IdentifyingAttributes:    []*protobufs.KeyValue{keyVal("service.name", string(c.config.AgentType)), keyVal("service.instance.id", c.config.AgentID)},
		NonIdentifyingAttributes: attrs,
	}); err != nil {
		return err
	}
	if err := c.client.SetHealth(&protobufs.ComponentHealth{Healthy: false, Status: "Collector readiness unknown; telemetry delivery unverified"}); err != nil {
		return err
	}
	return c.client.Start(ctx, opampcltypes.StartSettings{
		OpAMPServerURL: c.config.Endpoint, TLSConfig: c.config.TLSConfig,
		InstanceUid: opampcltypes.InstanceUid(c.instanceUID()), HeaderFunc: c.authHeaders,
		Capabilities: protobufs.AgentCapabilities_AgentCapabilities_ReportsHealth | protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus,
		Callbacks: opampcltypes.Callbacks{
			OnConnect: func(context.Context) {
				c.logState(true, nil)
				c.setConnected(true)
				c.mu.Lock()
				c.ackPending = c.credential != ""
				c.mu.Unlock()
				_, _ = c.sendCredentialAck()
				select {
				case c.connects <- struct{}{}:
				default:
				}
			},
			OnConnectFailed: func(_ context.Context, err error) {
				c.logState(false, err)
				c.mu.Lock()
				c.connected = false
				c.connectionError = err
				c.mu.Unlock()
			},
			OnError: func(_ context.Context, e *protobufs.ServerErrorResponse) {
				var err error
				if e != nil {
					err = fmt.Errorf("server error: %s", e.ErrorMessage)
				}
				c.logState(false, err)
				c.setConnected(false)
			},
			OnCommand: func(context.Context, *protobufs.ServerToAgentCommand) error {
				return fmt.Errorf("observation mode does not accept commands")
			},
			OnOpampConnectionSettings: func(context.Context, *protobufs.OpAMPConnectionSettings) error {
				return fmt.Errorf("endpoint and credentials are controlled by the operator administrator")
			},
			OnMessage: func(_ context.Context, msg *opampcltypes.MessageData) {
				if cm := msg.CustomMessage; cm != nil && cm.Capability == "credentials" && cm.Type == "agent_credential" {
					if err := c.saveCredential(string(cm.Data)); err != nil {
						c.mu.Lock()
						c.authError = fmt.Errorf("persist enrollment credential: %w", err)
						c.mu.Unlock()
						return
					}
					c.mu.Lock()
					c.ackPending = true
					c.mu.Unlock()
					_, _ = c.sendCredentialAck()
					return
				}
				if msg.CustomMessage != nil && msg.CustomMessage.Capability == "collectorctrl" && msg.CustomMessage.Type == "emergency" {
					_, _ = c.client.SendCustomMessage(&protobufs.CustomMessage{Capability: "collectorctrl", Type: "emergency_ack", Data: []byte("emergency_ack:false:operator is observation-only")})
				}
			},
		},
	})
}

// logState writes one line per connection state change: connected, or the
// first failure and every change of failure reason. opamp-go retries with
// backoff and would otherwise fail silently; the status conditions are the
// only other signal and label-discovered collectors have none.
func (c *Client) logState(connected bool, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	c.mu.Lock()
	changed := connected != c.loggedConnected || (!connected && msg != c.loggedError) || !c.loggedOnce
	c.loggedConnected, c.loggedError, c.loggedOnce = connected, msg, true
	c.mu.Unlock()
	if !changed {
		return
	}
	log := logf.Log.WithName("opamp").WithValues("endpoint", c.config.Endpoint, "agent", c.config.AgentID)
	if connected {
		log.Info("OpAMP connected")
		return
	}
	log.Info("OpAMP connection failed; retrying with backoff", "error", msg)
}

func (c *Client) setConnected(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.connected = v
	if v {
		c.connectionError = nil
	}
}
func (c *Client) Connected() bool { c.mu.RLock(); defer c.mu.RUnlock(); return c.connected }
func (c *Client) ConnectionError() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connectionError
}
func (c *Client) Stop() {
	c.stopOnce.Do(func() {
		c.setConnected(false)
		if c.client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = c.client.Stop(ctx)
		}
	})
}

// sendCredentialAck queues the acknowledgement if one is due. The channel
// closes when the transport has taken the message that is queued now.
func (c *Client) sendCredentialAck() (<-chan struct{}, error) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.mu.RLock()
	pending := c.ackPending
	c.mu.RUnlock()
	if !pending {
		return nil, nil
	}
	sent, err := c.client.SendCustomMessage(&protobufs.CustomMessage{Capability: "credentials", Type: "agent_credential_ack"})
	if err == nil {
		c.mu.Lock()
		c.ackPending = false
		c.mu.Unlock()
	}
	return sent, err
}

func readinessHealth(o Observation) *protobufs.ComponentHealth {
	healthy := o.DesiredPods > 0 && o.ReadyPods >= o.DesiredPods
	components := map[string]*protobufs.ComponentHealth{
		"fleet/total_pods":   {Healthy: true, Status: fmt.Sprint(len(o.Pods))},
		"fleet/ready_pods":   {Healthy: healthy, Status: fmt.Sprint(o.ReadyPods)},
		"fleet/desired_pods": {Healthy: true, Status: fmt.Sprint(o.DesiredPods)},
	}
	for _, p := range o.Pods {
		components["pod/"+p.Name] = &protobufs.ComponentHealth{Healthy: p.Ready, Status: fmt.Sprintf("node=%s phase=%s restarts=%d reason=%s", p.Node, p.Phase, p.Restarts, p.Reason)}
	}
	return &protobufs.ComponentHealth{Healthy: healthy, Status: "Collector container readiness only; telemetry delivery unverified", ComponentHealthMap: components}
}
func (c *Client) Report(o Observation) error {
	if c.client == nil {
		return fmt.Errorf("client not started")
	}
	c.mu.RLock()
	authError := c.authError
	c.mu.RUnlock()
	if authError != nil {
		return authError
	}
	if _, err := c.sendCredentialAck(); err != nil {
		if errors.Is(err, opampcltypes.ErrCustomMessagePending) {
			return nil
		}
		return err
	}
	if err := c.client.SetHealth(readinessHealth(o)); err != nil {
		return err
	}
	if !c.Connected() {
		return nil
	}
	payload, err := json.Marshal(cleanObservation(o))
	if err != nil {
		return err
	}
	_, err = c.client.SendCustomMessage(&protobufs.CustomMessage{Capability: "collectorctrl", Type: "k8s_observation_v1", Data: payload})
	if errors.Is(err, opampcltypes.ErrCustomMessagePending) {
		return nil
	}
	return err
}

// ClusterInventory is the cluster-scoped snapshot sent on the operator's
// cluster connection (collectorctrl/k8s_cluster_inventory_v1). It lists
// workloads that look like collectors from metadata only (image names); no
// configuration is read from workloads that have not opted in.
type ClusterInventory struct {
	Source                string               `json:"source"` // always "kubernetes-api"
	ObservedAt            time.Time            `json:"observed_at"`
	ReportIntervalSeconds int64                `json:"report_interval_seconds"`
	ClusterID             string               `json:"cluster_id"`
	ClusterName           string               `json:"cluster_name,omitempty"`
	Collectors            []CollectorCandidate `json:"collectors"`
	Truncated             bool                 `json:"truncated,omitempty"`
}

// CollectorCandidate is one collector-looking workload. OptedIn and Monitored
// say whether it is already observed (label or CollectorMonitor).
type CollectorCandidate struct {
	Namespace   string `json:"namespace"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	UID         string `json:"uid"`
	Container   string `json:"container"`
	Image       string `json:"image"`
	Stack       string `json:"stack,omitempty"`
	StackSource string `json:"stack_source,omitempty"`
	OptedIn     bool   `json:"opted_in,omitempty"`
	Monitored   bool   `json:"monitored,omitempty"`
}

// ReportInventory sends a cluster inventory snapshot. It returns nil only when
// the snapshot was handed to the transport.
func (c *Client) ReportInventory(inv ClusterInventory) error {
	return c.sendClusterMessage("k8s_cluster_inventory_v1", cleanInventory(inv),
		fmt.Sprintf("Cluster inventory: %d collector-like workloads", len(inv.Collectors)))
}

// ReportReadiness sends an instrumentation readiness report. It returns nil
// only when the report was handed to the transport. Health is left to the
// inventory, which reports every minute.
func (c *Client) ReportReadiness(rep InstrumentationReadiness) error {
	return c.sendClusterMessage("k8s_instrumentation_readiness_v1", CleanReadiness(rep), "")
}

func (c *Client) sendClusterMessage(msgType string, body any, health string) error {
	if c.client == nil {
		return fmt.Errorf("client not started")
	}
	c.mu.RLock()
	authError := c.authError
	c.mu.RUnlock()
	if authError != nil {
		return authError
	}
	if health != "" {
		if err := c.client.SetHealth(&protobufs.ComponentHealth{Healthy: true, Status: health}); err != nil {
			return err
		}
	}
	if !c.Connected() {
		return ErrNotConnected
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.handOver(&protobufs.CustomMessage{Capability: "collectorctrl", Type: msgType, Data: payload})
}

// handOver queues a message and waits until the transport takes it. The
// transport holds one custom message at a time, so an earlier one (the
// credential acknowledgement, the inventory) has to leave first.
func (c *Client) handOver(msg *protobufs.CustomMessage) error {
	timeout := time.NewTimer(sendTimeout)
	defer timeout.Stop()
	for {
		queued := false
		sent, err := c.sendCredentialAck()
		if err == nil {
			sent, err = c.client.SendCustomMessage(msg)
			queued = err == nil
		}
		if err != nil && !errors.Is(err, opampcltypes.ErrCustomMessagePending) {
			return err
		}
		select {
		case <-sent:
			if queued {
				return nil
			}
		case <-timeout.C:
			return ErrNotSent
		}
	}
}

// InstrumentationReadiness is the cluster-scoped readiness report
// (collectorctrl/k8s_instrumentation_readiness_v1). It is derived from
// Kubernetes objects only: RegistryChecked is always false, so variables baked
// into images are unknown, and values from Secrets are never read.
type InstrumentationReadiness struct {
	Source                string               `json:"source"` // always "kubernetes-api"
	ObservedAt            time.Time            `json:"observed_at"`
	ReportIntervalSeconds int64                `json:"report_interval_seconds"`
	ClusterID             string               `json:"cluster_id"`
	ClusterName           string               `json:"cluster_name,omitempty"`
	RegistryChecked       bool                 `json:"registry_checked"`
	InjectorsChecked      bool                 `json:"injectors_checked"`
	Injectors             []readiness.Injector `json:"injectors"`
	Workloads             []ReadinessWorkload  `json:"workloads"`
	Summary               map[string]int       `json:"summary"` // workloads per verdict, before truncation
	Truncated             bool                 `json:"truncated,omitempty"`
	// AutoInstrumentation says whether this operator can add agents, and the
	// state of its profiles. Operators before 0.10 leave it out.
	AutoInstrumentation *AutoInstrumentation `json:"auto_instrumentation,omitempty"`
	// NamespaceLabels holds, by namespace, the labels the administrator chose
	// to send (readiness.namespaceLabels), such as team. Only namespaces that
	// have a reported workload and one of the labels are listed (0.10).
	NamespaceLabels map[string]map[string]string `json:"namespace_labels,omitempty"`
}

// AutoInstrumentation describes the operator's own Java auto-instrumentation.
type AutoInstrumentation struct {
	Enabled bool `json:"enabled"` // instrumentation.enabled of the chart
	// ProfilesChecked is false when the profiles could not be read, so an empty
	// list then does not mean that there is none.
	ProfilesChecked bool                     `json:"profiles_checked"`
	ProfileCount    int                      `json:"profile_count"` // before truncation
	Profiles        []InstrumentationProfile `json:"profiles,omitempty"`
}

// InstrumentationProfile is the state of one Instrumentation resource.
type InstrumentationProfile struct {
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
	Default     bool   `json:"default,omitempty"` // used where a namespace has no profile of its own
	Endpoint    string `json:"endpoint"`          // scheme, host and port only
	Protocol    string `json:"protocol"`
	MaxRestarts int    `json:"max_restarts"` // of a canary, before it is reverted
	AutoRevert  bool   `json:"auto_revert"`  // of a canary; false: a revert leaves the pod running
	// RolloutAutoRevert says whether full rollouts are reverted when they fail.
	RolloutAutoRevert bool `json:"rollout_auto_revert"`
	Pods              int  `json:"pods"`
	// Conditions as in the resource's status: Ready and TakesOver. Empty until
	// the operator has looked at the profile.
	Conditions []ProfileCondition `json:"conditions,omitempty"`
}

// ProfileCondition is a condition of an Instrumentation resource.
type ProfileCondition struct {
	Type    string     `json:"type"`
	Status  string     `json:"status"` // True, False or Unknown
	Reason  string     `json:"reason"`
	Message string     `json:"message"`
	Since   *time.Time `json:"since,omitempty"`
}

// ReadinessWorkload is one application workload and its containers.
type ReadinessWorkload struct {
	Namespace   string                `json:"namespace"`
	Kind        string                `json:"kind"`
	Name        string                `json:"name"`
	UID         string                `json:"uid"`
	Stack       string                `json:"stack,omitempty"`
	StackSource string                `json:"stack_source,omitempty"`
	Pod         string                `json:"pod,omitempty"` // running pod inspected for injected agents
	Verdict     string                `json:"verdict"`
	Containers  []readiness.Container `json:"containers"`
	// Instrumentation is set when the workload opted in to CollectorCtrl's own
	// Java auto-instrumentation or carries its agent (0.9, optional).
	Instrumentation *InstrumentationState `json:"instrumentation,omitempty"`
}

// InstrumentationState is the rollout state of CollectorCtrl's Java
// auto-instrumentation for one workload.
type InstrumentationState struct {
	Requested string `json:"requested,omitempty"` // all or canary, from the pod template label
	Profile   string `json:"profile,omitempty"`   // namespace/name of the Instrumentation used
	State     string `json:"state"`               // pending, canary, rolled-out, reverted, skipped
	Pods      int    `json:"pods"`                // running pods carrying the agent
	// RunningPods is the total to compare Pods with (0.9.1; older servers
	// ignore it, so Reason also says it in words when the two differ).
	RunningPods int    `json:"running_pods"`
	Reason      string `json:"reason,omitempty"` // "<code>: <text>" or text: why skipped or reverted, or what is left to do

	// The evidence to judge a rollout by (0.10, optional).

	Revision string `json:"revision,omitempty"` // of the workload, that the state is about
	// Since is when a canary, rolled-out or reverted state began.
	Since     *time.Time `json:"since,omitempty"`
	ReadyPods int        `json:"ready_pods"` // of Pods
	Restarts  int        `json:"restarts"`   // of the containers with the agent, in the running pods
	// LastExit is how a container with the agent last ended. After a revert it
	// is the one of a failing pod, which may be gone.
	LastExit *ContainerExit `json:"last_exit,omitempty"`
}

// ContainerExit is how a container ended, without its termination message.
type ContainerExit struct {
	Container  string     `json:"container"`
	Reason     string     `json:"reason,omitempty"` // the kubelet's, e.g. Error or OOMKilled
	ExitCode   int32      `json:"exit_code"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

func keyVal(k, v string) *protobufs.KeyValue {
	return &protobufs.KeyValue{Key: k, Value: &protobufs.AnyValue{Value: &protobufs.AnyValue_StringValue{StringValue: v}}}
}
