# CollectorCtrl Kubernetes Operator

[![CI](https://github.com/CollectorCtrl/CollectorCtrl-K8s-Operator/actions/workflows/build-operator.yml/badge.svg)](https://github.com/CollectorCtrl/CollectorCtrl-K8s-Operator/actions/workflows/build-operator.yml)
[![CodeQL](https://github.com/CollectorCtrl/CollectorCtrl-K8s-Operator/actions/workflows/codeql.yml/badge.svg)](https://github.com/CollectorCtrl/CollectorCtrl-K8s-Operator/actions/workflows/codeql.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/CollectorCtrl/CollectorCtrl-K8s-Operator/badge)](https://scorecard.dev/viewer/?uri=github.com/CollectorCtrl/CollectorCtrl-K8s-Operator)
[![Release](https://img.shields.io/github/v/release/CollectorCtrl/CollectorCtrl-K8s-Operator?include_prereleases&sort=semver)](https://github.com/CollectorCtrl/CollectorCtrl-K8s-Operator/releases)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
![Helm chart](https://img.shields.io/badge/helm%20chart-0.5.2-0f1689)
![Kubernetes](https://img.shields.io/badge/tested%20on-kubernetes%201.33%20%7C%201.37-326ce5)

**See every OpenTelemetry Collector in your clusters, whatever vendor chart deployed it, without handing over control.**

The operator runs in your cluster, observes the collector workloads you opt in, and reports them to
[CollectorCtrl](https://collectorctrl.com) over [OpAMP](https://opentelemetry.io/docs/specs/opamp/): health per pod,
the configuration they run, the **role** each collector plays, how collectors are grouped into **stacks**, and
**where each one sends data**. For your applications it reports **instrumentation readiness**: which APM agents
(any vendor) already run where, which injectors would act on each pod, and which workloads could take an
OpenTelemetry agent. Your Helm charts, vendor operators and CI/CD keep deploying and owning those workloads. The
operator never changes them. When you are ready, it can **add the OpenTelemetry Java agent** to the application
workloads you opt in, one canary pod first, with your JVM flags preserved and an automatic revert.

> **Status: 0.9.** Observation is read-only: the operator never writes to collector workloads or ConfigMaps.
> Java auto-instrumentation is off by default and opt-in per workload; it changes new pods only. It is designed not to
> block pods, but an opted-in pod does depend on the agent image being pullable
> ([what can still stop a pod](docs/auto-instrumentation.md#what-can-still-stop-a-pod)). See the
> [roadmap](#roadmap) for what comes next.

---

## Contents

- [Why](#why)
- [How it works](#how-it-works)
- [The opt-in journey](#the-opt-in-journey)
- [What you see in CollectorCtrl](#what-you-see-in-collectorctrl)
- [Instrumentation readiness](#instrumentation-readiness)
- [Java auto-instrumentation](#java-auto-instrumentation)
- [Quick start](#quick-start)
- [Opt in a collector](#opt-in-a-collector)
- [Tested collector charts](#tested-collector-charts)
- [Security](#security)
- [Configuration](#configuration)
- [Compatibility and limits](#compatibility-and-limits)
- [Roadmap](#roadmap)
- [Documentation](#documentation)
- [Contributing](#contributing) · [License](#license)

## Why

Most organisations run collectors in Kubernetes through a vendor chart (Splunk, Coralogix, Datadog, Elastic, AWS,
Grafana or upstream OpenTelemetry), deployed by mature CI/CD. That usually means three or more collector
workloads per cluster (node agents, a gateway, a cluster receiver) multiplied by many clusters, each with its own
configuration. Nobody has one place that answers:

- *Which collectors run where, and are they healthy?*
- *What is each one doing (agent, gateway, cluster receiver), and how do they connect?*
- *Which collectors are not managed at all yet?*
- *Which applications already run an APM agent, from which vendor, and which could move to OpenTelemetry?*

Vendor operators answer this only for their own collectors, and only by taking over deployment. This operator
answers it for **any** collector and **leaves deployment where it is**.

## How it works

```mermaid
flowchart TB
    cicd["Your Helm / GitOps / CI/CD"]
    subgraph cluster["Your Kubernetes cluster"]
        direction LR
        subgraph colns["Your collector namespaces"]
            direction TB
            agent["Agent DaemonSet<br/><i>collectorctrl.io/observe: 'true'</i>"]
            gw["Gateway Deployment"]
            crcv["Cluster receiver"]
            cm[("ConfigMaps")]
        end
        api["Kubernetes API"]
        subgraph opns["Namespace: collectorctrl-operator"]
            direction TB
            op["CollectorCtrl operator<br/>discover · analyse · report"]
            pvc[("Credential<br/>volume")]
        end
    end
    srv["CollectorCtrl<br/>server and UI"]
    backend[("Your observability<br/>backend")]

    cicd -- "deploys and owns (unchanged)" --> colns
    colns -. "objects" .-> api
    api -- "watch, read-only" --> op
    op --- pvc
    op == "wss:// OpAMP<br/>one connection per collector<br/>+ one per cluster" ==> srv
    agent -. "OTLP" .-> gw
    gw -. "OTLP / vendor protocol" .-> backend
```

1. **Watch.** The operator watches Deployments, DaemonSets and StatefulSets through the Kubernetes API. Observation is
   read-only: the only object it writes is the `status` of its own `CollectorMonitor` resources. What it may change
   once you enable [Java auto-instrumentation](#java-auto-instrumentation) is listed in [SECURITY.md](SECURITY.md).
2. **Discover.** Every minute it lists workloads whose container **image** names a collector distribution and
   reports them as *candidates*. Nothing else is read from a workload until it opts in.
3. **Analyse.** For opted-in collectors it finds the collector container, the mounted ConfigMap and key, and the
   pods. It then parses the configuration's pipelines to infer the role, the stack and the export topology.
4. **Report.** Each observed collector gets its own OpAMP identity (`k8s://<cluster-id>/<workload-uid>/<container>`)
   and sends a snapshot every 30 seconds. One extra cluster connection carries the candidate list.
5. **Assess applications.** When something changes, and at least every 5 minutes, the cluster connection also sends an
   [instrumentation readiness](#instrumentation-readiness) report for every application workload.

The details (identities, wire contracts, inference rules, freshness) are in [docs/architecture.md](docs/architecture.md).

## The opt-in journey

```mermaid
sequenceDiagram
    autonumber
    actor team as Platform team
    participant k8s as Kubernetes API
    participant op as Operator
    participant cc as CollectorCtrl

    op->>k8s: list workloads (metadata and image names only)
    op->>cc: k8s_cluster_inventory_v1, every 60 s
    cc-->>team: "Likely collectors not yet opted in"
    team->>k8s: add label collectorctrl.io/observe via Helm values (normal CI/CD)
    k8s-->>op: workload changed
    op->>k8s: read pod template, mounted ConfigMap, pods
    op->>op: infer role, stack and export topology
    op->>cc: connect as k8s://cluster/workload-uid/container
    loop every report interval (default 30 s)
        op->>cc: k8s_observation_v1 (pods, config hash, role, exports)
    end
    team->>k8s: remove the label
    op->>cc: close the connection
```

## What you see in CollectorCtrl

| | What the operator reports | How it knows |
| --- | --- | --- |
| **Health** | Desired vs ready pods; per pod: node, phase, image, restarts, waiting/termination reason | Pods owned by the workload (by owner UID, including Deployment → ReplicaSet) |
| **Configuration** | ConfigMap, key, resource version, SHA-256 hash; the YAML itself only if you opt in | The ConfigMap mounted into the collector container |
| **Role** | `agent`, `gateway`, `cluster-receiver`, `all-in-one` or `unknown`, **with the evidence** (e.g. "uses kubeletstats, filelog") | Components used in `service.pipelines` ([rules](#how-roles-are-inferred)) |
| **Stack** | Which workloads belong together, e.g. one Helm release's agent, gateway and cluster receiver | Annotation, owning OpenTelemetryCollector, Helm release, Argo CD app |
| **Topology** | Where each exporter sends data: another collector workload, a Service, an external host, or unresolved | Exporter endpoints matched to Services and the workload behind them |
| **Candidates** | Collector workloads in the cluster that are not observed yet | Image names of Deployments, DaemonSets and StatefulSets |
| **Readiness** | Per application workload: language, APM agents of any vendor, injectors that select it, launcher variables to merge, and a verdict with reasons | Pod templates, the newest running pod, namespaces and APM injector webhooks |

Every inferred value is labelled as inferred, and the UI keeps "observed" separate from "verified": a mounted
ConfigMap does not prove the collector loaded it, and a ready pod does not prove telemetry is delivered.

### How roles are inferred

```mermaid
flowchart TD
    start(["Collector configuration"]) --> parse{"Parses, with<br/>service.pipelines?"}
    parse -- no --> unknown1["unknown<br/><i>config unreadable</i>"]
    parse -- yes --> sig["Look only at components<br/>used in pipelines<br/>(snake_case names count too)"]
    sig --> a{"kubeletstats, hostmetrics,<br/>journald, or filelog on<br/>/var/log/pods?"}
    sig --> c{"k8s_cluster, k8sobjects,<br/>k8s_events?"}
    sig --> g{"tail_sampling processor or<br/>loadbalancing exporter?"}
    a -- yes --> count
    c -- yes --> count
    g -- yes --> count
    count{"How many kinds<br/>of evidence?"}
    count -- "one" --> one["agent · cluster-receiver · gateway"]
    count -- "two or more" --> aio["all-in-one"]
    count -- "none" --> otlp{"OTLP receiver?"}
    otlp -- "yes, DaemonSet" --> ag2["agent"]
    otlp -- "yes, other kind" --> gw2["gateway"]
    otlp -- no --> ds{"DaemonSet?"}
    ds -- yes --> ag3["agent"]
    ds -- no --> unknown2["unknown"]
```

Workload names never decide a role, and workload kind only breaks a tie when the configuration has no
role-specific components. Override a wrong guess with the `collectorctrl.io/role` annotation.

## Instrumentation readiness

Before CollectorCtrl injects an OpenTelemetry agent, you need to know what is already there. Every application Deployment, StatefulSet and DaemonSet (collectors, service-mesh proxies and log shippers
are left out) gets a verdict:

| Verdict | Meaning |
| --- | --- |
| **Conflict** | Two APM vendors would run in one process: two agents are loaded, or another vendor's injector also selects the pod |
| **Review** | Could be instrumented, but something must be settled first: a launcher variable to merge with, a value from a Secret, a vendor injector that selects the namespace, a pending injection request, or vendor variables without a visible agent |
| **Ready** | Java, Node.js, Python or .NET with nothing visible in Kubernetes in the way |
| **Already instrumented** | Exactly one APM agent is loaded, with the vendor and how (e.g. "added by an admission webhook") |
| **Language unknown** / **Not supported** | The language is not recognisable from the manifest, or has no auto-instrumentation path (Go) |

```mermaid
flowchart LR
    t["Pod template"] --> e["Evidence<br/>command · env · envFrom ConfigMaps<br/>init containers · annotations"]
    p["Newest running pod"] --> e
    e --> a["Agents loaded<br/>-javaagent · --require · profiler GUID<br/>LD_PRELOAD · wrapper commands"]
    e --> l["Language<br/>agent › command › env › base image"]
    e --> v["Launcher variables<br/>JAVA_TOOL_OPTIONS · NODE_OPTIONS · …"]
    w["APM injector webhooks<br/>+ namespace labels"] --> s["Which injectors<br/>select this pod"]
    a & l & v & s --> d{"Verdict + reasons"}
```

**Detected vendors:** OpenTelemetry (including the upstream OTel Operator's injection), Splunk, Datadog, New Relic,
AppDynamics, Dynatrace, Elastic and Instana, plus unrecognised `-javaagent` jars and CLR profilers. Agents that an
admission webhook added are found in the running pod and marked *injected*.

**Built for people and AI agents.** Each verdict comes with findings that carry stable codes (`multiple_vendors`,
`injector_selects`, `language_unknown`, ...). CollectorCtrl turns them into a guided path (*resolve conflicts → review
→ identify language → ready*) and a next step per workload, with a copyable command where one applies. The same
data is in the API and in the `k8s_instrumentation_readiness` MCP tool. When the language can't be inferred, set
it with the `collectorctrl.io/language` annotation.

**What it deliberately does not see.** The readiness report never contacts an image registry, so variables baked
into an image (`ENV JAVA_TOOL_OPTIONS=...` in a Dockerfile) are invisible; every verdict says so. Values from
Secrets are never read and are reported as unknown. Launcher values are reduced to agent paths, module names and
profiler IDs; other flags are counted, never copied.

## Java auto-instrumentation

When a workload is *ready*, one label on its pod template adds the OpenTelemetry Java agent to its next pods:

```yaml
spec:
  template:
    metadata:
      labels:
        collectorctrl.io/instrument-java: "canary"   # one pod first; "true" for all
```

An `Instrumentation` profile (per namespace, or one `default` for the cluster) says where telemetry goes:

```yaml
apiVersion: collectorctrl.io/v1alpha1
kind: Instrumentation
metadata: {name: default, namespace: collectorctrl-operator}
spec:
  exporter: {endpoint: http://otel-agent.observability:4318}
  canary: {maxRestarts: 3, autoRevert: true}
```

- **OpenTelemetry only, never twice.** The webhook runs the readiness analysis on every pod it sees and leaves the
  pod alone, with a stated reason, when any vendor's agent is loaded or another injector webhook selects it.
- **Your JVM flags stay.** `JAVA_TOOL_OPTIONS` from the pod spec or a ConfigMap is extended, not replaced. Allow the
  registry read (`registry.readImageConfig: true`) and flags baked into a public image are kept too; where flags would
  be lost, the pod is left alone.
- **Canary and revert.** One pod per workload revision first. If it crash-loops, the revision is reverted, the pod
  replaced by one without the agent, and the reason recorded. Nothing running is ever modified in place.
- **Designed not to block pods.** The webhook is `failurePolicy: Ignore` with a 5 s timeout and always answers
  *allowed*, so pods start without the agent when no webhook pod answers. A pod that did get the agent has one more
  init container: if the **agent image cannot be pulled**, that pod does not start. A canary in this state is
  reverted; with `"true"` it stays until you fix the image or remove the label. Try a canary first, and mirror the
  image if nodes cannot reach `ghcr.io`.
- **Off by default.** `instrumentation.enabled=true` turns it on (cluster-wide installs only), and
  [Turn it off](docs/auto-instrumentation.md#turn-it-off) describes the way back.

Every decision is on the pod (`collectorctrl.io/instrumentation-status`, `-reason`) and in the readiness report.
Read [docs/auto-instrumentation.md](docs/auto-instrumentation.md) for the rules, codes and permissions.

## Quick start

**You need:** Kubernetes 1.30+ (1.33 and 1.37 tested), Helm 3.8+ (3.14+ for the upgrade commands), a CollectorCtrl server reachable from the cluster over `wss://` with a
certificate the operator trusts, and an **Agent Enrollment** token (`cce_…`) from
*Settings → API Tokens → Agent Enrollment*.

```sh
# 1. Namespace and enrollment token
kubectl create namespace collectorctrl-operator
kubectl -n collectorctrl-operator create secret generic collectorctrl-auth \
  --from-literal=enrollment-token=cce_YOUR_TOKEN

# 2. Install the operator (signed OCI chart; see docs/verifying.md)
helm upgrade --install collectorctrl-operator oci://ghcr.io/collectorctrl/charts/collectorctrl-operator \
  --version 0.5.2 --namespace collectorctrl-operator \
  --set opamp.server=wss://collectorctrl.example.com:4320/v1/opamp \
  --set opamp.enrollmentSecret=collectorctrl-auth \
  --set clusterName=prod-eu

# 3. Check it is running and connected
kubectl -n collectorctrl-operator logs deploy/collectorctrl-operator | grep -i "starting manager"
```

Within a minute, CollectorCtrl's Kubernetes inventory lists the cluster's collectors under
**"Likely collectors not yet opted in"**. The token needs one enrollment use for the cluster connection plus one per
collector you opt in.

To install from a checkout instead, use `./helm-charts/collectorctrl-operator` as the chart. Private CA,
namespace-scoped installs, OpenShift, raw manifests, upgrades and credential recovery are covered in
[docs/installation.md](docs/installation.md). The default memory limit fits about 5,000 pods in the cluster; see
[sizing](docs/installation.md#sizing) for larger ones.

## Opt in a collector

Add one label to the collector workload, usually through your chart's values (most collector charts expose
workload `labels`), and let your CI/CD deploy it:

```yaml
labels:
  collectorctrl.io/observe: "true"
```

That is all most collectors need. The operator picks the collector container and its config key automatically.
Vendor charts that store the config as `relay` and mount it as `relay.yaml` work without extra settings.
Optional annotations cover the rest:

| Annotation | When to use it |
| --- | --- |
| `collectorctrl.io/container` | Pods with several containers (e.g. sidecars) |
| `collectorctrl.io/config-map`, `collectorctrl.io/config-key` | Several ConfigMaps or keys are mounted |
| `collectorctrl.io/stack` | Name the group this workload belongs to |
| `collectorctrl.io/role` | Override the inferred role |
| `collectorctrl.io/report-config` | `"true"` uploads the config YAML (off by default; review secrets first) |
| `collectorctrl.io/report-interval` | e.g. `60s` (default `30s`, limited to 5 s–1 h) |

Remove the label to stop observing. If you cannot change a workload's labels, create a
[`CollectorMonitor`](docs/configuration.md#collectormonitor-resource) instead; it takes precedence over the label.

## Tested collector charts

Each release runs golden tests against manifests rendered from these charts
([`vendorcharts_test.go`](operator/controllers/vendorcharts_test.go)):

| Chart (version) | Workloads detected | Roles | Topology |
| --- | --- | --- | --- |
| OpenTelemetry `opentelemetry-collector` (0.176.0) | DaemonSet / Deployment modes | agent, gateway, cluster-receiver (by preset) | debug exporter |
| Splunk `splunk-otel-collector` (0.162.1, gateway on) | agent, gateway, cluster receiver | agent, gateway, cluster-receiver | agent → gateway → Splunk Observability Cloud |
| Coralogix `otel-integration` (0.0.360) | agent, cluster collector | agent, cluster-receiver | both → Coralogix domain |
| AWS `adot-exporter-for-eks-on-ec2` (0.22.0) | DaemonSet | agent | remote write (unset by default) |

Other collectors work if they mount an OpenTelemetry Collector YAML config from a ConfigMap. Grafana Alloy is listed
as a candidate, but its configuration is not collector YAML, so its role shows as `unknown`. Charts that create
`OpenTelemetryCollector` resources (opentelemetry-kube-stack, Elastic EDOT) are observed once the upstream operator
has created their workloads.

## Security

- **Read-only observation.** By default RBAC grants `get/list/watch` on workloads, pods, ConfigMaps and Services, `get` on the `kube-system`
  namespace (for a stable cluster ID), and write access only to `CollectorMonitor` status. No Secrets unless you
  name them.
- **Opt-in data flow.** Configuration content leaves the cluster only for collectors that set `report-config`.
  Unobserved workloads contribute only metadata and image names.
- **Readiness without secrets.** The readiness report adds `list` on namespaces and mutating webhook
  configurations. It never reads Secrets or contacts registries, and sends launcher variables reduced to agent
  paths and module names. `OTEL_*` variables are sent with their values, except those whose name suggests a
  credential; endpoints are reduced to scheme, host and port. Turn it off with `readiness.enabled=false`.
- **Auto-instrumentation is opt-in and bounded.** Off by default. When on, the operator gains `instrumentations`
  and their status, `get` on namespaces, `delete` and eviction of pods (auto revert only), and `get`/`update` on its own webhook
  configuration; registry credentials only for Secrets you name. It mutates new pods that carry the opt-in label,
  never anything running.
- **Outbound only, verified TLS.** `wss://` only, certificate verification cannot be disabled, and the endpoint is
  pinned by the administrator. Server commands and connection changes are refused.
- **Per-identity credentials** exchanged from the enrollment token and persisted on a dedicated volume.
- **Hardened pod.** Distroless, non-root, read-only root filesystem, all capabilities dropped, `RuntimeDefault` seccomp.
- **Verifiable supply chain.** Images and the Helm chart are signed with Sigstore cosign, images carry SBOM and SLSA
  provenance attestations, and base images and CI actions are pinned by digest. Every change runs CodeQL,
  golangci-lint, govulncheck and end-to-end tests on kind. See [docs/verifying.md](docs/verifying.md).

Read [SECURITY.md](SECURITY.md) for the full model and how to report a vulnerability.

## Configuration

The most used Helm values (full reference in [docs/configuration.md](docs/configuration.md)):

| Value | Default | Purpose |
| --- | --- | --- |
| `opamp.server` | example URL | `wss://` OpAMP endpoint of CollectorCtrl. **Required** |
| `opamp.enrollmentSecret` | `""` | Secret holding `enrollment-token`. **Required** for new installs |
| `clusterName` | `""` (cluster ID) | Name shown for this cluster in CollectorCtrl |
| `clusterID` | `""` (kube-system UID) | Stable unique ID; required when `rbac.clusterScoped=false` |
| `clusterObserver.enabled` | `true` | Cluster connection and candidate list |
| `readiness.enabled` | `true` | Instrumentation readiness report (needs the cluster connection) |
| `instrumentation.enabled` | `false` | Java auto-instrumentation webhook and `Instrumentation` profiles |
| `instrumentation.defaultProfile.*` | not created | A `default` profile with your OTLP `exporterEndpoint` |
| `opampCAConfigMap` | `""` | ConfigMap with `ca.crt` for a private CA |
| `rbac.clusterScoped` | `true` | `false` limits the operator to its own namespace; not possible with `instrumentation.enabled=true` |
| `resources.limits.memory` | `1Gi` | Raise it for more than about 5,000 pods ([sizing](docs/installation.md#sizing)) |
| `credentialStorage.existingClaim` | `""` | Reuse a credential volume across reinstalls |
| `image.tag` | chart `appVersion` | Pin a release; `main` tracks the main branch (testing only) |

## Compatibility and limits

- **Kubernetes.** CI runs the end-to-end test on Kubernetes 1.33 and 1.37 (kind) for every change. Versions down to
  1.30 are expected to work but are not tested. EKS, AKS, GKE (Standard and Autopilot), OpenShift (with
  `values-openshift.yaml`) and self-managed clusters are validation targets, not certified platforms.
- **One install per cluster**, with a unique, stable cluster ID. The part that reports runs
  as a single replica because the credential volume has one writer; the auto-instrumentation webhook has two.
- **Not resolved:** `${env:...}` expansion, secret providers, `--config` merges and remote config providers. The UI
  shows values that depend on them as unresolved.
- **Not verified:** that the running collector loaded the mounted config, or that telemetry reaches its destination.
- **Deleted workloads** remain in CollectorCtrl as offline entries until removed there.
- **Injected sidecars** that have no ConfigMap mount in the workload template are not discovered.
- **Readiness is inference from Kubernetes objects.** Image `ENV` is not checked, Secrets are not read, and agents
  baked into an image without any trace in the manifest are not seen. Workloads without a running pod cannot show
  webhook-injected agents. A *Ready* verdict means nothing visible in Kubernetes is in the way.
- **Auto-instrumentation is Java only** in 0.9, needs a cluster-wide install (`rbac.clusterScoped=true`) and acts on
  new pods. Two pods created in the same instant can both
  become canaries. `JAVA_TOOL_OPTIONS` from a Secret cannot be merged, so such pods are skipped with a reason.

## Roadmap

| Version | Scope | State |
| --- | --- | --- |
| 0.7 | Label opt-in, role/stack/topology inference, cluster candidate list | Released |
| 0.8 | Read-only instrumentation readiness: language, APM agents across vendors, injector webhooks, launcher variables to merge | Released |
| **0.9** | OTel auto-instrumentation for Java through CollectorCtrl's own CRD and webhook (`failurePolicy: Ignore`), central `Instrumentation` profile, JVM flags preserved (including image `ENV`, read from the registry when you allow it), canary and revert | **Current** |
| 1.0 | Node.js, Python and .NET; PRs to migrate vendor annotations | Planned |

Auto-instrumentation will be **OpenTelemetry only** (upstream and OTel-based distributions), opt-in per workload,
and never injected where another agent or injector is already present.

## Documentation

| Document | Contents |
| --- | --- |
| [docs/architecture.md](docs/architecture.md) | Components, reconcile loops, identities, wire contracts, inference rules |
| [docs/installation.md](docs/installation.md) | Prerequisites, Helm and raw-manifest installs, private CA, OpenShift, upgrades, credentials |
| [docs/configuration.md](docs/configuration.md) | Helm values, environment variables, labels and annotations, `CollectorMonitor` and `Instrumentation` reference |
| [docs/auto-instrumentation.md](docs/auto-instrumentation.md) | Java auto-instrumentation: profiles, opt-in, webhook rules, image `ENV`, canary and revert, what can stop a pod, turning it off, permissions |
| [docs/troubleshooting.md](docs/troubleshooting.md) | Symptoms, causes and fixes |
| [docs/development.md](docs/development.md) | Building, testing, vendor-chart fixtures, releasing |
| [docs/verifying.md](docs/verifying.md) | Verifying image and chart signatures, SBOM and provenance |
| [deploy/](deploy/README.md) | Raw manifests for clusters without Helm |
| [CHANGELOG.md](CHANGELOG.md) | Release notes |

## Contributing

Issues and pull requests are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) first; `make verify` runs everything
CI checks. Participation is governed by our [Code of Conduct](CODE_OF_CONDUCT.md). For questions, support and
response times see [SUPPORT.md](SUPPORT.md); report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).

## License

[Apache License 2.0](LICENSE). Copyright 2026 CollectorCtrl.
