# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses [Semantic Versioning](https://semver.org/).

## [Unreleased]

A webhook that is always there, and what CollectorCtrl needs to show a rollout properly. Apply the CRDs when upgrading:
with the old one, a reverted workload lacks how its pod ended. Servers that do not know the new report fields ignore them.

### Added
- **Full rollouts are guarded, not only canaries.** When a fifth or more of the pods labelled `"true"` fail with the
  agent, the revision is reverted and the failing pods are replaced. If the application crashes without the agent too, the
  operator stops after one pod and says so. `rollout.autoRevert: false` in a profile switches it off.
- **The report tells why pods have no agent** when the webhook left no note: it did not answer when they were created
  (`missed`), leaves out their namespace (`namespace_excluded`), or is not registered (`webhook_missing`). Before, all
  of them read as "pending".
- **The auto-instrumentation webhook is highly available.** It runs with the canary watch in its own Deployment,
  `collectorctrl-operator-injector`, with two pods, a disruption budget and rolling upgrades. Before, new pods missed the
  agent and failing canaries were not reverted whenever the single operator pod was away. See "From 0.9.2" in
  `docs/installation.md`.
- `priorityClassName`, and `instrumentation.webhook.replicas`, `resources`, `affinity`, `priorityClassName` and
  `serviceAccountName`.
- **The report says how a rollout goes.** For each opted-in workload: since when it is in its state, how many pods with
  the agent are Ready, their restarts, and how a container with the agent last ended (reason and exit code).
- **A revert keeps how the failing pod ended.** The pod is replaced, and with it goes the exit reason; the profile's
  status now has it as `lastExit`. The termination message is not copied, because it can hold log lines.
- **The report says whether auto-instrumentation is on**, and lists the profiles with their conditions, such as
  `AgentCannotStart`. Before, only `kubectl` showed them.
- **`readiness.namespaceLabels`** sends the namespace labels you name, such as `team`, to group applications by owner.
  None is sent by default.
- The cluster connection names the operator's version.

### Security
- **The pod that connects to CollectorCtrl can no longer change anything in the cluster** except the status of its own
  `CollectorMonitor`s. Evicting canaries and updating the webhook configuration need the injector's service account,
  and the injector has no CollectorCtrl credentials.
- `leaderElection.enabled` no longer grants write access to every Lease in the cluster.

### Fixed
- A failing canary pod without a controller is no longer evicted: nothing would have created it again.
- The webhook certificate is renewed before it expires. Before, it lasted one year and injection would have stopped
  without a word in an operator that ran longer.
- A canary admitted a moment ago is now always seen, so two canaries are possible only for pods created at the same
  instant.
- README and `docs/architecture.md` said the readiness report is sent every 5 minutes. Since 0.9.1 it is sent when it
  changes, and at least every `readiness.interval`.

## [0.9.2] - 2026-12-31

Clearer status for Java auto-instrumentation. Apply the CRDs when upgrading; see "From 0.9.1" in `docs/installation.md`.

### Added
- **A profile says which running workloads it takes over.** Creating the first profile in a namespace, or deleting
  one, changes what workloads there get at their next restart. The profile now has the condition `TakesOver` with
  their names, and the readiness report carries a note for each.
- `kubectl get instrumentations` shows `Ready` and its reason.

### Fixed
- **A profile is no longer `Ready` while its agent cannot start.** It becomes `Ready=False` with the reason
  `AgentCannotStart` 30 seconds after a pod gets stuck, and stays so after the canary is reverted, until the profile is
  changed, the agent starts in another pod, or the reverted revision is gone. Before, it stayed `True`.
- A canary reverted because the application failed is named in the message of `Ready`.

## [0.9.1] - 2026-12-29

Safety release for Java auto-instrumentation. Read "From 0.9.0" in `docs/installation.md` before upgrading.

### Security
- **The webhook no longer returns values it looked up.** In 0.9.0, anyone who could reach the webhook could read a
  ConfigMap value in any namespace by name and key. The answer now contains references that the kubelet resolves, and
  it does not confirm guesses. Literal values in a profile's `env` are not secret: use `valueFrom`.
- **Exporter endpoints leave the cluster as scheme, host and port only.** Operators 0.7 to 0.9.0 sent the exporter URL
  as written, including user info, path and query. If such a URL holds a password or token, rotate it.
- Built with Go 1.26.12 and golang.org/x/net 0.65.0, which fix GO-2026-6859, GO-2026-7037, GO-2026-7039,
  GO-2026-7049, GO-2026-7051 and GO-2026-7052. Base images updated.
- `SECURITY.md` describes the permissions, changes and data of both modes.

### Changed
- **Pods with several Java containers are instrumented without an annotation.** Every container recognised as Java
  gets the agent and reports as its own service (`<workload>-<container>`); before, such a pod was skipped as
  `container_ambiguous`. `collectorctrl.io/instrument-container` narrows it down and now accepts several names
  separated by commas. Several containers of unknown language are still skipped until one is named.
- **The readiness report is sent when it changes.** It is built at every observer tick (one minute by default) and
  sent when its content differs from the last one sent, and at least every `READINESS_INTERVAL` (5 minutes) as a
  heartbeat, on the existing cluster connection. Status changes reach CollectorCtrl within about a minute.
- Default memory limit 1 GiB (was 256 MiB) and request 256 MiB (was 128 MiB); sizing table in `docs/installation.md`.
- The chart refuses `instrumentation.enabled=true` with `rbac.clusterScoped=false`: that combination instrumented every
  namespace except the operator's own, without canary limit or revert.
- The chart and the `Instrumentation` CRD check instrumentation values. Endpoints must start with `http://` or
  `https://`, also with protocol `grpc`; the Java agent does not start with `grpc://`.
- Only the label values `true` and `canary` count.
- A canary is judged by the containers that carry the agent and by the agent init container, and by restarts in its
  first 30 minutes. Sidecar restarts and healthy long-running canaries no longer cause a revert.
- A reverted canary is evicted instead of deleted, so a PodDisruptionBudget is respected; a pod that is not Ready is
  deleted when its budget refuses. The operator needs `create` on `pods/eviction`.
- Releases are published only after the tests for the tag passed and its signed image exists.

### Fixed
- Injection no longer makes the API server reject pods in namespaces with a LimitRange or quota, and no longer lowers a
  Guaranteed pod to Burstable: the init container takes the application container's resources. It is never privileged
  and runs as a non-root user where root is not allowed.
- Name and mount path clashes, Windows pods and invalid profiles are skipped with a reason, and an invalid profile
  shows `Ready=False`. One unreadable `Instrumentation` no longer stops the operator from starting.
- A canary whose agent image cannot be pulled or started is reverted after 3 minutes. Every failing canary of a
  revision is reverted, and a failed removal is tried again.
- A profile is no longer `Ready=True` while its pods crash-loop, cannot start or cannot be created.
- JVM flags from several `envFrom` ConfigMaps, with a prefix, or from optional ConfigMaps are kept exactly.
- `OTEL_*` settings from `envFrom` ConfigMaps win over the profile, and `OTEL_RESOURCE_ATTRIBUTES` is merged.
- A slow registry no longer costs the next pods their image's JVM flags. When injector webhooks cannot be listed, pods
  that ask another injector are left alone.
- One workload with unusual settings no longer makes the server reject the readiness report of the whole cluster; its
  evidence is shortened and marked `evidence_truncated`.
- The readiness report counts as sent only when it was handed over, and is sent again after every reconnect.
- "Rolled out" is reported only when all running pods carry the agent. A running canary, an opt-out and a switch to
  another vendor are described correctly, and the operator's own webhook is no longer a conflicting injector.
- `instrumentation.defaultProfile.sampler.argument=0` was dropped, so all traces were sampled instead of none.
- The documented upgrade and enable commands failed on installs from 0.8.

## [0.9.0] - 2026-11-03

### Added
- **Java auto-instrumentation** (off by default, `instrumentation.enabled=true`). A pod-mutating admission webhook
  (`failurePolicy: Ignore`, 5 s timeout, always *allowed*) adds the OpenTelemetry Java agent to new pods whose
  template carries `collectorctrl.io/instrument-java: "true"` (every pod) or `"canary"` (one pod per workload
  revision). The webhook runs the readiness analysis on each pod and skips it, with a stated reason, when any
  vendor's agent is loaded or another injector webhook selects it. `JAVA_TOOL_OPTIONS` from the pod spec, a
  ConfigMap key or `envFrom` ConfigMap is extended, never replaced; values from Secrets make the pod skip
  (`launcher_unreadable`) unless `collectorctrl.io/instrument-force` is set.
- **`Instrumentation` CRD** (`instrumentations.collectorctrl.io`, short name `inst`): a central profile with the
  OTLP exporter, propagators, sampler, resource attributes, extra `OTEL_*` variables, the agent image, registry
  settings and canary thresholds. Profile selection: `collectorctrl.io/instrumentation` annotation, else the
  namespace's single profile, else `default` in the operator namespace (`instrumentation.defaultProfile.create`).
- **Image `ENV` preserved.** With `spec.registry.readImageConfig: true` the operator reads the image configuration
  from the registry (OCI distribution API, anonymous or a `dockerconfigjson` Secret you name, no layers) and merges
  a baked-in `JAVA_TOOL_OPTIONS`; otherwise the pod is noted `image_env_not_checked`.
- **Canary and revert.** The `Instrumentation` controller tracks instrumented pods per workload revision in
  `status.workloads[]`. A canary pod that restarts `canary.maxRestarts` times (default 3) or crash-loops reverts
  its revision: the webhook stops injecting into it, and with `canary.autoRevert` (default) the pod is deleted so
  its replacement starts without the agent. A new revision is tried again.
- Every pod the webhook saw carries `collectorctrl.io/instrumentation-status` (`injected`/`skipped`) and
  `-reason` with a stable code (`no_profile`, `reverted`, `canary_present`, `agent_present`, `injector_present`,
  `container_ambiguous`, `container_not_found`, `not_java`, `launcher_unreadable`); injected pods also get
  `-mode`, `-revision`, the profile reference and the label `collectorctrl.io/instrumented: java`.
- The readiness report's `workloads[]` gains an optional `instrumentation` object (`requested`, `profile`,
  `state`: `pending`/`canary`/`rolled-out`/`reverted`/`skipped`, `pods`, `reason`); the operator's own webhook is
  classified as an OpenTelemetry-family injector (`vendor: collectorctrl`, request mode) and its opt-in label as a
  request, so an injected agent is *instrumented*, never a conflict.
- Self-managed webhook certificate: generated at every start into an in-memory volume, CA bundle published into
  the operator's `MutatingWebhookConfiguration` (no cert-manager). Helm values `instrumentation.*`; raw manifests
  `deploy/crd-instrumentation.yaml`, `deploy/webhook.yaml`, `deploy/example-instrumentation.yaml`
  (`INSTRUMENTATION=true ./deploy/deploy.sh`). Environment variables `INSTRUMENTATION`, `WEBHOOK_SERVICE_NAME`,
  `WEBHOOK_CONFIGURATION_NAME`, `WEBHOOK_CERT_DIR`.
- Documentation: [docs/auto-instrumentation.md](docs/auto-instrumentation.md); the kind end-to-end test covers
  injection, canary, foreign-agent skip, status roll-up, and a canary revert with a broken agent image.
- The operator logs OpAMP connection state changes (`OpAMP connected`, `OpAMP connection failed; retrying`), once
  per transition, so an unreachable server or a rejected certificate is visible in the logs.
- The readiness report lists every container's `OTEL_*` variables (`otel_env`: name, value, source, resolved,
  in_pod, redacted) so the configured exporter, sampler, service name, resource attributes and propagators are
  readable in one place. Values whose name suggests a credential (`OTEL_EXPORTER_OTLP_HEADERS`, ...) are
  redacted; Secret-sourced values are never read.

### Fixed
- The webhook is idempotent: when the API server re-invokes it on a pod it already changed
  (`reinvocationPolicy: IfNeeded`), the pod is left untouched (`already_injected`) instead of its markers being
  rewritten to `skipped: agent_present`. Found on a kind cluster with Spring Petclinic and Zipkin.
- The `Instrumentation` CRD no longer declares `format: int32/int64`, which Kubernetes 1.34 warns about.
- Canary revert is written to the profile's status (merge patch) before the failing pod is deleted, the webhook
  reads profiles from the API server rather than the cache, and a replacement pod that still received the agent
  in that window is replaced too. Previously the revert could take several cycles and the record could be lost
  when the status update failed. A failing agent init container now counts as a failing canary. Revert records are
  tied to the workload revision (its ReplicaSet, StatefulSet or DaemonSet) with a 15-minute grace period, instead of
  to pods, which briefly disappear between the deletion and the replacement. A reverted canary that is still
  visible in the cache after its deletion is no longer reverted a second time.
- Label-discovered collectors now carry the operator's `CLUSTER_NAME` as `k8s.cluster.name` (previously the
  cluster ID), so CollectorCtrl shows the cluster name on fleet rows and the honeycomb.

### Changed
- RBAC, only with `instrumentation.enabled=true`: `get`/`list`/`watch` on `instrumentations`, `update`/`patch` on
  their status, `get` on namespaces, `delete` on pods (auto revert), `list` on all and `get`/`update`/`patch` on
  the operator's own `mutatingwebhookconfigurations`, and `get` on the Secrets listed in
  `instrumentation.registryCredentialSecrets`. Observation stays read-only.
- The raw-manifest bundle attached to the GitHub Release includes `crd-instrumentation.yaml`.

### Requires
- CollectorCtrl server 0.7.1-beta or later to show the rollout state and the OpenTelemetry settings; it also
  accepts the operator's own injector vendor (`collectorctrl`). Servers before 0.7.1-beta reject the 0.9 readiness
  report entirely, so upgrade the server first.

## [0.8.0] - 2026-10-28

### Added
- **Instrumentation readiness** (`k8s_instrumentation_readiness_v1`, every 5 minutes on the cluster connection).
  For every application Deployment, StatefulSet and DaemonSet: inferred language, APM agents of any vendor
  (OpenTelemetry, Splunk, Datadog, New Relic, AppDynamics, Dynatrace, Elastic, Instana, unrecognised jars and
  profilers), injection requests, which APM injector webhooks select the pod, launcher variables an injector would
  have to merge with, and a verdict (`conflict`, `review`, `ready`, `unknown`, `unsupported`, `instrumented`) with
  reasons. Agents added by admission webhooks are found in the newest running pod and marked as injected.
- Findings with stable codes and severities (`multiple_vendors`, `injector_adds_vendor`, `injector_selects`,
  `launcher_unreadable`, `language_unknown`, ...) on every container, so UIs and AI agents act on codes rather than
  text. `reasons[]` mirrors the finding messages.
- `collectorctrl.io/language` workload annotation to state the language when it cannot be inferred.
- Helm values `readiness.enabled`, `readiness.interval`, `readiness.excludeNamespaces`; environment variables
  `READINESS`, `READINESS_INTERVAL`, `READINESS_EXCLUDE_NAMESPACES`.

- **Signed releases.** Images are signed with Sigstore cosign (keyless) and carry SPDX SBOM and SLSA provenance
  attestations; the Helm chart is published as a signed OCI artifact at `oci://ghcr.io/collectorctrl/charts`.
  Pushing a `vX.Y.Z` tag creates the GitHub Release with notes, the chart, raw manifests and checksums
  ([docs/verifying.md](docs/verifying.md)).
- End-to-end tests on kind (Kubernetes 1.33 and 1.37) for every change, including a least-privilege RBAC check.
- CodeQL, OpenSSF Scorecard, dependency review, golangci-lint and govulncheck in CI; SPDX licence headers;
  `CODE_OF_CONDUCT.md`, `SUPPORT.md`, `MAINTAINERS.md`.

### Changed
- Dependencies: Kubernetes client libraries 0.37, controller-runtime 0.25, opamp-go 0.25, Go 1.26 (toolchain
  1.26.10). Minimum supported Kubernetes is now 1.30.
- Base images and GitHub Actions are pinned by digest; Dependabot groups updates weekly.
- RBAC adds `list` on namespaces and `admissionregistration.k8s.io/mutatingwebhookconfigurations` while readiness is
  enabled. Without them (namespace-scoped installs) the report says injectors were not checked.

- The image build follows the Go version in `go.mod` (`GOTOOLCHAIN=auto`), so dependency updates that raise it no
  longer break the build.

### Fixed
- The `CollectorMonitor` CRD schema had a mis-indented `enum` under condition `status`, which made the API server
  reject the CRD on install (found by the new kind end-to-end test). A unit test now decodes both CRD copies
  strictly and checks they are identical.

### Security
- Fixes reachable vulnerabilities in `golang.org/x/net` (HTTP/2: GO-2026-6603, -6610, -6611, -6612, -6617) and in the
  Go standard library by moving to `golang.org/x/net` 0.62 and Go 1.26.10.
- No registry access: variables baked into images are not read, and every verdict says so. Secrets are never read.
  Launcher values are reduced to agent paths, module names and profiler IDs before they leave the cluster.

### Requires
- CollectorCtrl server with Kubernetes readiness support (`GET /api/k8s/instrumentation-readiness`). Older servers
  ignore the new message.

## [0.7.0] - 2026-10-20

### Added
- **Label opt-in.** Any Deployment, DaemonSet or StatefulSet labelled `collectorctrl.io/observe: "true"` is observed
  without a `CollectorMonitor`. Optional annotations: `container`, `config-map`, `config-key`, `stack`, `role`,
  `report-config`, `report-interval`. An explicit `CollectorMonitor` for the same workload takes precedence.
- **Role inference** from the configuration's pipelines (agent, gateway, cluster-receiver, all-in-one, unknown),
  with the evidence reported. Snake_case component names are recognised; connectors are listed separately.
- **Stacks**: workloads deployed together are grouped by annotation, owning OpenTelemetryCollector, Helm release or
  Argo CD application.
- **Topology**: exporter endpoints are resolved to Services and the workload behind them, or marked external,
  local or unresolved.
- **Cluster connection** (`k8s://<cluster-id>/cluster-observer`) sending `k8s_cluster_inventory_v1` every minute:
  collector-like workloads found by image name, marked opted in, monitored or not yet observed.
  Configure with `clusterObserver.enabled` and `clusterName`.
- Golden tests against rendered upstream, Splunk, Coralogix and AWS ADOT charts (`hack/render-vendor-charts.sh`).
- `LICENSE` (Apache-2.0), `SECURITY.md`, `CONTRIBUTING.md`, issue and PR templates, Dependabot.

### Changed
- Default namespace is now `collectorctrl-operator` (was `collectorctrl`). Existing installs can keep their
  namespace; the credential volume lives there.
- Config key discovery falls back to the key mounted to a `*.yaml` path, then to a single-key ConfigMap. Vendor
  charts store their config as `relay` and previously needed `config-key`.
- `groupbytrace` no longer marks a collector as a gateway.
- RBAC adds `get/list/watch` on Services (topology).
- CI runs format, vet, race tests and Helm lint before building images; images carry their version.
- The Makefile and Dockerfile build from a clean checkout; the Dockerfile builds reproducibly from `go.sum`.

### Fixed
- `serviceMonitor.enabled=true` now also creates the metrics Service the ServiceMonitor selects; before, nothing
  was scraped.

### Removed
- Unused prototype packages `pkg/git` and `internal/validator`.
- The superseded installation guide; replaced by `docs/installation.md`, `docs/configuration.md`,
  `docs/architecture.md`, `docs/troubleshooting.md` and `docs/development.md`.

## [0.6.0-beta]

- First observation release: `CollectorMonitor` resources, mounted ConfigMap discovery, pod readiness reporting
  over `k8s_observation_v1`, enrollment-token authentication with persisted per-agent credentials.

[Unreleased]: https://github.com/CollectorCtrl/CollectorCtrl-K8s-Operator/compare/v0.9.2...HEAD
[0.9.2]: https://github.com/CollectorCtrl/CollectorCtrl-K8s-Operator/compare/v0.9.1...v0.9.2
[0.9.1]: https://github.com/CollectorCtrl/CollectorCtrl-K8s-Operator/compare/v0.9.0...v0.9.1
[0.7.0]: https://github.com/CollectorCtrl/CollectorCtrl-K8s-Operator/releases/tag/v0.7.0
