# Configuration

There are three ways to configure the operator:

- **Helm values** apply to the operator as a whole.
- **Labels and annotations** go on each collector workload.
- A **`CollectorMonitor`** resource is for collectors whose labels you cannot change.

## Helm values

| Value | Default | Description |
| --- | --- | --- |
| `opamp.server` | `wss://collectorctrl.corp.internal:4320/v1/opamp` | CollectorCtrl OpAMP endpoint. Must be `wss://`. Every connection uses it |
| `opamp.authMode` | `enroll` | `enroll` (recommended) or `legacy`, which is only for migrating from 0.6 and needs server legacy mode |
| `opamp.enrollmentSecret` | `""` | Existing Secret with key `enrollment-token` (`cce_…`). Required in `enroll` mode |
| `opamp.existingSecret` | `""` | Legacy mode only: existing Secret with key `secret-key` |
| `opamp.secretKey` | `""` | Legacy mode only: inline key (not for production) |
| `opampCAConfigMap` | `""` | ConfigMap with key `ca.crt`, added to the trusted roots |
| `clusterID` | `""` | Stable cluster identity. Empty uses the `kube-system` namespace UID. Required when `rbac.clusterScoped=false`. Never change it after install |
| `clusterName` | `""` | Display name in CollectorCtrl (defaults to the cluster ID) |
| `clusterObserver.enabled` | `true` | One extra connection that lists collector-like workloads by image name, so the UI can suggest what to opt in |
| `readiness.enabled` | `true` | Instrumentation readiness report on the cluster connection (needs `clusterObserver.enabled`). Adds `list` on namespaces and mutatingwebhookconfigurations to the ClusterRole |
| `readiness.interval` | `5m` | How long an unchanged report may go unsent (1 min to 1 h). A changed one is sent within a minute |
| `readiness.excludeNamespaces` | `kube-system`, `kube-public`, `kube-node-lease` | Namespaces never scanned. The operator's own namespace is always skipped |
| `readiness.namespaceLabels` | `[]` | Keys of namespace labels to send with the report, at most 10, e.g. `[team, cost-center]`, so that applications can be grouped by owner. Needs `rbac.clusterScoped` |
| `instrumentation.enabled` | `false` | Java auto-instrumentation: pod webhook (`failurePolicy: Ignore`), `Instrumentation` controller and extra RBAC ([auto-instrumentation.md](auto-instrumentation.md#permissions)). Needs `rbac.clusterScoped=true` |
| `instrumentation.defaultProfile.create` | `false` | Create the `default` `Instrumentation` in the release namespace |
| `instrumentation.defaultProfile.exporterEndpoint` | `""` | OTLP endpoint for the default profile, `http://` or `https://` also with protocol `grpc`. Required when it is created |
| `instrumentation.defaultProfile.exporterProtocol`, `propagators`, `sampler`, `resourceAttributes`, `javaImage`, `readImageConfig`, `registryCredentialsSecret`, `canary` | see `values.yaml` | The default profile's spec, field for field |
| `instrumentation.registryCredentialSecrets` | `[]` | `dockerconfigjson` Secret names profiles may use; the operator gets `get` on exactly these |
| `instrumentation.excludeNamespaces` | `kube-system`, `kube-public`, `kube-node-lease` | Namespaces the webhook never sees (the release namespace is always excluded) |
| `instrumentation.webhook.timeoutSeconds` | `5` | API server timeout for the webhook call (1 to 30) |
| `rbac.clusterScoped` | `true` | `true` watches all namespaces; `false` watches only the release namespace |
| `rbac.authSecretNames` | `[]` | Secret names the operator may `get`, for monitors that use `auth.secretRef`. Empty grants no Secret access |
| `credentialStorage.existingClaim` | `""` | Reuse an existing PVC for credentials |
| `credentialStorage.size` | `128Mi` | Size of the created PVC |
| `credentialStorage.storageClassName` | `null` | Storage class (`null` uses the cluster default) |
| `image.repository` | `ghcr.io/collectorctrl/collectorctrl-k8s-operator/operator` | Operator image |
| `image.tag` | `""` | Empty uses the chart `appVersion` |
| `image.pullPolicy` | `IfNotPresent` | Use `Always` with `main` or `latest` |
| `imagePullSecrets` | `[]` | Pull secrets for a private mirror |
| `replicaCount` | `1` | Pods of the observer. Must stay 1 (single credential writer) |
| `leaderElection.enabled` | `false` | For the observer. Leave disabled; only adds a Lease and its RBAC |
| `resources` | 100m / 256Mi requests, 500m / 1Gi limits | Container resources. Memory follows the number of pods, ReplicaSets and ConfigMaps in the cluster ([sizing](installation.md#sizing)) |
| `serviceMonitor.enabled` | `false` | Create a Prometheus Operator ServiceMonitor for `:8080/metrics` |
| `serviceMonitor.interval`, `scrapeTimeout`, `labels` | `30s`, `10s`, `{}` | ServiceMonitor settings |
| `podSecurityContext`, `securityContext` | non-root 65532, RuntimeDefault seccomp, no capabilities, read-only root | Hardened by default; see `values-openshift.yaml` for OpenShift |
| `nodeSelector`, `tolerations` | empty | Scheduling of all pods |
| `affinity`, `priorityClassName` | empty | Scheduling of the observer |
| `instrumentation.webhook.replicas` | `2` | Pods that serve the webhook ([availability](auto-instrumentation.md#availability)) |
| `instrumentation.webhook.resources` | 50m / 128Mi requests, 500m / 512Mi limits | Resources of each of them |
| `instrumentation.webhook.affinity`, `priorityClassName`, `serviceAccountName` | empty | Scheduling and service account of the injector |
| `serviceAccount.create`, `name`, `annotations` | `true`, generated, `{}` | Service account |

The chart checks the `instrumentation` section against `values.schema.json`: an unknown key (including a misspelled
`instrumentation`), a wrong type or an endpoint that is not an `http://` or `https://` URL stops the install with a
message. Other values are not checked this way.

## Environment variables

The chart sets these values. You only need them when you run the binary yourself, for example with `make run`.

| Variable | Description |
| --- | --- |
| `OPAMP_SERVER` | Required. `wss://` endpoint |
| `OPAMP_AUTH_MODE` | `enroll` (default) or `legacy` |
| `OPAMP_ENROLL_TOKEN` | Enrollment token, in `enroll` mode |
| `OPAMP_SECRET_KEY` | Shared key, in `legacy` mode |
| `OPAMP_CREDENTIAL_DIRECTORY` | Where per-identity credentials are stored. Must be persistent |
| `OPAMP_CA_FILE` | Optional PEM bundle added to the trusted roots |
| `CLUSTER_ID` | Cluster identity. Empty reads the `kube-system` UID |
| `CLUSTER_NAME` | Display name |
| `CLUSTER_OBSERVER` | `false` disables the cluster connection |
| `READINESS` | `false` disables the readiness report |
| `READINESS_INTERVAL` | Go duration, default `5m` (1 min to 1 h) |
| `READINESS_EXCLUDE_NAMESPACES` | Comma-separated; empty means the Kubernetes system namespaces |
| `READINESS_NAMESPACE_LABELS` | Comma-separated label keys; empty sends none |
| `INSTRUMENTATION` | `true` adds the state of auto-instrumentation to the readiness report. The webhook itself runs with `--mode=injector` |
| `LEASE_NAME` | Injector: Lease of the canary watch (default `collectorctrl-operator-injector`) |
| `WEBHOOK_SERVICE_NAME` | Injector: Service the API server calls (default `collectorctrl-operator-webhook`); the serving certificate is issued for it |
| `WEBHOOK_CONFIGURATION_NAME` | The operator's `MutatingWebhookConfiguration` (default `collectorctrl-operator-java`), which receives the CA bundle |
| `WEBHOOK_CERT_DIR` | Where the generated certificate is written (default `/tmp/k8s-webhook-server/serving-certs`) |
| `WATCH_NAMESPACE` | Restrict watches to one namespace. Not supported together with `INSTRUMENTATION=true` |
| `POD_NAMESPACE` | The operator's own namespace (set from the downward API) |

Flags: `--mode` (`observer`, the default, or `injector`), `--metrics-bind-address` (default `:8080`), `--health-probe-bind-address` (default `:8081`, which serves
`/healthz` and `/readyz`) and `--leader-elect` (observer; the injector always uses a Lease). The injector reads only
`POD_NAMESPACE`, `LEASE_NAME` and the `WEBHOOK_*` variables, and serves the webhook on `:9443`.

## Opting a collector in

Put the label on the **workload** (Deployment, DaemonSet or StatefulSet), not on the pod template:

```yaml
metadata:
  labels:
    collectorctrl.io/observe: "true"
```

To stop observing a collector, remove the label. The connection closes, and the entry goes offline in
CollectorCtrl.

### Annotations

All are optional, and all go on the workload.

| Annotation | Example | Effect |
| --- | --- | --- |
| `collectorctrl.io/container` | `otel-collector` | Collector container in a multi-container pod |
| `collectorctrl.io/config-map` | `otel-agent-config` | ConfigMap to read when several are mounted |
| `collectorctrl.io/config-key` | `relay.yaml` | Key to read when it cannot be chosen automatically |
| `collectorctrl.io/stack` | `payments-telemetry` | Group name in CollectorCtrl. Overrides the Helm release or Argo CD app |
| `collectorctrl.io/role` | `gateway` | Overrides the inferred role: `agent`, `gateway`, `cluster-receiver` or `all-in-one` |
| `collectorctrl.io/report-config` | `"true"` | Also upload the full collector YAML. Leave it off if the config contains inline credentials |
| `collectorctrl.io/language` | `java` or `app=java,worker=python` | States the language of an application workload for the readiness report when it cannot be inferred (`java`, `nodejs`, `python`, `dotnet`, `go`). Works on any workload, opted in or not |
| `collectorctrl.io/report-interval` | `60s` | How often to report (Go duration, 5 s to 1 h, default 30 s) |

[architecture.md](architecture.md#inference-rules) explains how the role, stack and topology are inferred when you
don't set them.

### Application workloads (auto-instrumentation)

These go on the **pod template** of an application Deployment, StatefulSet or DaemonSet. The webhook reads them from
the pod; see [auto-instrumentation.md](auto-instrumentation.md).

| Label or annotation | Values | Effect |
| --- | --- | --- |
| label `collectorctrl.io/instrument-java` | `canary`, `true` | Add the OpenTelemetry Java agent to one pod per revision, or to every new pod |
| annotation `collectorctrl.io/instrumentation` | `name` or `namespace/name` | Profile to use (default: the namespace's single profile, else `default` in the operator namespace) |
| annotation `collectorctrl.io/instrument-container` | container name | Which container, when several application containers exist |
| annotation `collectorctrl.io/instrument-force` | `"true"` | Proceed although `envFrom` names a Secret that could set `JAVA_TOOL_OPTIONS` |
| annotation `collectorctrl.io/language` | `java` | Settles the language for the webhook when it cannot be inferred (on the workload or on the pod template; the template wins) |

The webhook writes back `collectorctrl.io/instrumentation-status` (`injected` or `skipped`),
`collectorctrl.io/instrumentation-reason`, `collectorctrl.io/instrumentation-mode` and the label
`collectorctrl.io/instrumented: java` on the pods it changed.

### Through vendor Helm charts

Most collector charts accept extra workload labels and annotations. The exact value names differ by chart, so check
its `values.yaml`. With the upstream `opentelemetry-collector` chart, for example:

```yaml
additionalLabels:
  collectorctrl.io/observe: "true"
annotations:
  collectorctrl.io/stack: platform-telemetry
```

## CollectorMonitor resource

Use a `CollectorMonitor` when you cannot change the collector workload, for example when a vendor operator owns it. It
lives in the collector's namespace and takes precedence over the label for the workload it selects.

```yaml
apiVersion: collectorctrl.io/v1alpha1
kind: CollectorMonitor
metadata:
  name: splunk-agent
  namespace: observability
spec:
  workloadSelector:              # must match exactly one workload
    kind: DaemonSet              # DaemonSet | Deployment | StatefulSet (optional)
    name: splunk-otel-collector-agent   # optional
    matchLabels:
      app.kubernetes.io/name: splunk-otel-collector
  collectorContainer: otel-collector    # required for multi-container pods
  configMapSelector:             # optional; only when several ConfigMaps or keys are mounted
    name: splunk-otel-collector-otel-agent
    key: relay
  opampServer: wss://collectorctrl.example.com:4320/v1/opamp   # must equal the operator's opamp.server
  reportConfig: false
  healthCheck:
    interval: 30s                # report interval, 5 s to 1 h
```

| Field | Required | Description |
| --- | --- | --- |
| `workloadSelector.matchLabels` | yes | Labels of the collector workload |
| `workloadSelector.kind` | no | Restrict to one workload kind |
| `workloadSelector.name` | no | Exact workload name |
| `collectorContainer` | multi-container pods | Container to inspect |
| `configMapSelector.name`, `.matchLabels`, `.key` | no | Disambiguate the mounted config |
| `opampServer` | yes | Must match the operator's endpoint exactly; any other value is rejected |
| `auth.secretRef` | no | Per-monitor enrollment Secret in the same namespace (`name`, `key`). The operator can read it only if it is listed in `rbac.authSecretNames`. By default the operator's own token is used |
| `reportConfig` | no | Upload the full YAML (default `false`) |
| `healthCheck.interval` | no | Report interval (default `30s`) |
| `healthCheck.enabled`, `healthCheck.metricsPort` | no | Reserved |
| `driftDetection` | no | Reserved; runtime verification is always reported as unknown |
| `emergencyMode` | no | Deprecated; server commands are always rejected |
| `enrichWithNodeMetadata` | no | Reserved |

Status:

```bash
kubectl get collectormonitors -A
kubectl -n observability describe collectormonitor splunk-agent
```

| `status` field | Meaning |
| --- | --- |
| `phase` | `Pending`, `Active`, `Error` or `Disconnected` |
| `agentCount`, `healthyAgents` | Pods owned by the workload, and how many are ready |
| `configMapRef` | The ConfigMap and key being read |
| `lastHeartbeat` | Last observation sent while connected |
| `conditions` | Reason and message for the current phase |

More examples are in [`deploy/example-collectormonitor.yaml`](../deploy/example-collectormonitor.yaml) and
[`deploy/coralogix-collectormonitor.yaml`](../deploy/coralogix-collectormonitor.yaml).

## Instrumentation resource

An `Instrumentation` is a namespaced profile for [Java auto-instrumentation](auto-instrumentation.md). Only
`spec.exporter.endpoint` is required.

```yaml
apiVersion: collectorctrl.io/v1alpha1
kind: Instrumentation
metadata:
  name: default                   # "default" in the operator namespace is the cluster-wide fallback
  namespace: collectorctrl-operator
spec:
  exporter:
    endpoint: http://otel-agent.observability:4318   # OTLP endpoint; http:// or https://, also for grpc
    protocol: http/protobuf                           # http/protobuf (default) or grpc
  propagators: [tracecontext, baggage]                # OTEL_PROPAGATORS
  sampler:                                            # OTEL_TRACES_SAMPLER / _ARG
    type: parentbased_traceidratio
    argument: "0.25"
  resourceAttributes:                                 # appended to OTEL_RESOURCE_ATTRIBUTES after the k8s.* attributes
    deployment.environment: production
  env:                                                # extra variables; a variable the container sets is never overwritten
    - name: OTEL_LOGS_EXPORTER
      value: none
  java:
    image: ""                                         # OpenTelemetry Java agent image with /javaagent.jar; empty = pinned upstream image
    extraOptions: ""                                  # JVM flags appended after -javaagent
    resources: {}                                     # init container resources if the application container sets none (default: none)
  registry:
    readImageConfig: false                            # read image ENV from the registry to keep baked-in JAVA_TOOL_OPTIONS; unreadable images are skipped
    credentialsSecret: ""                             # kubernetes.io/dockerconfigjson Secret in this namespace
  canary:
    maxRestarts: 3                                    # restarts before a canary revision is reverted
    autoRevert: true                                  # evict the failing canary pod so its replacement starts clean
status:                                               # written by the operator
  podsInstrumented: 3
  workloads:
    - {namespace: shop, kind: Deployment, name: orders, revision: 7d9f8, mode: canary, state: canary, pods: 1}
    - {namespace: shop, kind: Deployment, name: legacy, revision: 5c1a2, mode: canary, state: reverted, pods: 0,
       reason: "canary pod legacy-5c1a2-x restarted 3 times with the agent",
       lastExit: {container: app, reason: OOMKilled, exitCode: 137, finishedAt: "2026-12-31T10:04:00Z"}}
  conditions:
    - {type: Ready, status: "True", reason: Active}  # "False" with PodsFailing or PodsNotCreated
```

`kubectl get instrumentations -A` (short name `inst`) shows the endpoint and the number of instrumented pods.
