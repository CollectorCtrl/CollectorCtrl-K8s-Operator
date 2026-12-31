# Installation

The Helm chart in [`helm-charts/collectorctrl-operator`](../helm-charts/collectorctrl-operator) is the supported way
to install the operator. Raw manifests for clusters without Helm are in [`deploy/`](../deploy/README.md).

## Prerequisites

| Requirement | Details |
| --- | --- |
| Kubernetes | 1.30 or later (CI tests 1.33 and 1.37); permission to create a CRD, a ClusterRole and a ClusterRoleBinding (or a namespace-scoped install, see below) |
| CollectorCtrl server | One with Kubernetes role and topology support (server `main` from 2026-10-19 or later) |
| Network | Pods can reach the server over `wss://` (default port 4320) and the Kubernetes API |
| TLS | The server certificate is trusted by the image's system roots or by a CA you provide. Verification cannot be turned off |
| Enrollment token | An **Agent Enrollment** token (`cce_…`) from **Settings → API Tokens → Agent Enrollment**. The cluster connection uses one enrollment and each observed collector one more; size its use limit accordingly |
| Helm | 3.8 or later to install; 3.14 or later for the [upgrade](#upgrading) commands (`--reset-then-reuse-values`) |
| Storage | A storage class that can provision a 128 Mi ReadWriteOnce volume for credentials |

## Install with Helm

```bash
kubectl create namespace collectorctrl-operator
kubectl -n collectorctrl-operator create secret generic collectorctrl-auth \
  --from-literal=enrollment-token=cce_YOUR_TOKEN

helm upgrade --install collectorctrl-operator oci://ghcr.io/collectorctrl/charts/collectorctrl-operator \
  --version 0.5.2 --namespace collectorctrl-operator \
  --set opamp.server=wss://collectorctrl.example.com:4320/v1/opamp \
  --set opamp.enrollmentSecret=collectorctrl-auth \
  --set clusterName=prod-eu
```

The chart is published as a signed OCI artifact from release 0.8.0 (chart 0.4.0) on; verify it as described in
[verifying.md](verifying.md). From a checkout, use `./helm-charts/collectorctrl-operator` instead. Air-gapped
clusters can mirror both the chart and the image to an internal registry.

Check it started and connected:

```bash
kubectl -n collectorctrl-operator rollout status deploy/collectorctrl-operator
kubectl -n collectorctrl-operator logs deploy/collectorctrl-operator | grep -i "starting manager"
```

The cluster appears in CollectorCtrl under **Fleet → Kubernetes** within a minute, with a list of collector
workloads that have not opted in yet. Opt one in:

```bash
kubectl -n observability label daemonset/otel-agent collectorctrl.io/observe=true
```

Prefer setting the label through the collector's own Helm values or GitOps source, so the next deploy does not remove
it.

### Image tags

The chart uses the image tag that matches its `appVersion` (for example `0.9.2`). Release tags are immutable.
`main` and `latest` follow the main branch and are for testing only:

```bash
--set image.tag=main --set image.pullPolicy=Always
```

If your cluster cannot pull from GHCR directly, mirror the image and set `image.repository`, plus
`imagePullSecrets` if your registry needs credentials. With Java auto-instrumentation, also mirror the agent image
(`ghcr.io/open-telemetry/opentelemetry-operator/autoinstrumentation-java`) and set
`instrumentation.defaultProfile.javaImage`, or `spec.java.image` on each profile. The application's nodes pull that
image with the application pod's own pull secrets.

## Sizing

The operator keeps every Pod, ReplicaSet, Deployment, StatefulSet, DaemonSet, ConfigMap and Service of the cluster in
memory, observed or not. Memory therefore follows the size of the cluster, and is needed at once at start. The default
limit is 1 GiB with a request of 256 MiB (up to 0.9.0: 256 MiB and 128 MiB).

Peak memory measured with operator 0.9.0 against a real API server filled with generated objects (7.5 KB per pod;
for every five pods one Deployment, three ReplicaSets and one 10 KB ConfigMap):

| Pods in the cluster | Peak memory | With the former 256 MiB limit | `resources.limits.memory` |
| --- | --- | --- | --- |
| 1,000 | 143 MB | fits | default (1 GiB) |
| 2,000 | 240 to 276 MB | at the limit | default (1 GiB) |
| 5,000 | 465 to 566 MB | killed (`OOMKilled`) one second after start | default (1 GiB); ran at 454 MB |
| more than 5,000 | not measured | | raise the limit before installing and watch the peak |

Large ConfigMaps and many old ReplicaSets raise these numbers. Setting `GOMEMLIMIT` did not help: with 230 MiB the peak
at 5,000 pods was still 457 MB. When the limit is too low, the pod shows `OOMKilled` and restarts in a loop;
applications are not affected, but nothing is reported.

The pods of the injector (auto-instrumentation) keep no ConfigMaps and only opted-in pods. With 10,000 generated
ReplicaSets of 2 KB each, one used 150 MB. Their limit is `instrumentation.webhook.resources` (512 MiB).

## Private CA

```bash
kubectl -n collectorctrl-operator create configmap collectorctrl-opamp-ca --from-file=ca.crt=./ca.pem
helm upgrade --install ... --set opampCAConfigMap=collectorctrl-opamp-ca
```

The bundle is added to the system roots; the key must be `ca.crt`.

## Namespace-scoped install

When you cannot grant cluster-wide read access, the operator can watch only its own namespace. The `kube-system`
UID is not readable then, so set a stable, unique cluster ID yourself:

```bash
helm upgrade --install collectorctrl-operator ./helm-charts/collectorctrl-operator \
  --namespace observability \
  --set rbac.clusterScoped=false \
  --set clusterID=prod-eu-1 \
  ...
```

Only collectors in that namespace are observed and listed. Java auto-instrumentation is not available in this mode: its
webhook is cluster-wide, and an operator that sees one namespace could neither limit canaries nor revert failing pods
elsewhere. The chart refuses `instrumentation.enabled=true` with `rbac.clusterScoped=false`. Never change `clusterID` afterwards: it is part of every
identity, so changing it creates new entries and consumes new enrollments.

## OpenShift

```bash
helm upgrade --install ... -f helm-charts/collectorctrl-operator/values-openshift.yaml
```

The overlay lets OpenShift assign the UID from the project's SCC range and keeps non-root, RuntimeDefault seccomp,
dropped capabilities and a read-only root filesystem. Validate it against `restricted-v2` in your cluster before
production use.

## Install without Helm

See [`deploy/README.md`](../deploy/README.md) for `deploy/deploy.sh` and the plain manifests. They mirror the chart
defaults.

## Credentials and recovery

On first connect each identity (the cluster connection and each observed collector) exchanges one use of the
enrollment token for its own credential. Credentials are stored on the volume mounted at
`/var/lib/collectorctrl/credentials` and reused after restarts and upgrades. Things to know:

- **Keep the volume.** The claim carries `helm.sh/resource-policy: keep`, so `helm uninstall` does not delete it.
  To reuse an existing claim, set `credentialStorage.existingClaim`.
- **One replica.** The volume has one writer; the observer's Deployment uses the `Recreate` strategy and `replicaCount`
  must stay 1. The webhook for auto-instrumentation runs in its own pods and has
  [several replicas](auto-instrumentation.md#availability).
- **Lost the volume?** Stored credentials cannot be recreated. In CollectorCtrl, reset (or delete) the affected
  Kubernetes entries so they can enroll again, make sure the enrollment token has uses left, then restart the
  operator.
- **Rotating the enrollment token** affects only new identities. Update the Secret and restart the operator:

  ```bash
  kubectl -n collectorctrl-operator create secret generic collectorctrl-auth \
    --from-literal=enrollment-token=cce_NEW_TOKEN --dry-run=client -o yaml | kubectl apply -f -
  kubectl -n collectorctrl-operator rollout restart deploy/collectorctrl-operator
  ```

- **Revoking** an identity in CollectorCtrl disconnects it for good; the operator never falls back to enrollment for
  a revoked credential.

## Upgrading

Helm does not upgrade CRDs, so apply them first, then upgrade the release:

```bash
CHART=oci://ghcr.io/collectorctrl/charts/collectorctrl-operator
VERSION=0.5.2   # the chart version to upgrade to
helm show crds $CHART --version $VERSION | kubectl apply -f -
helm upgrade collectorctrl-operator $CHART --version $VERSION \
  --namespace collectorctrl-operator --reset-then-reuse-values
```

`--reset-then-reuse-values` (Helm 3.14 or later) takes the new chart's defaults and puts the values you set on top.
**Do not use `--reuse-values`:** it ignores the new chart's defaults. From 0.8 the upgrade fails, and from 0.9.0 it
keeps the old 256 MiB memory limit. With an older Helm, or with GitOps, pass your complete values file instead
(`-f values.yaml`).

An upgrade that stops with a message about the chart or its values changes nothing: the running release stays as it is.
After any other error, or when the new pod does not start (add `--wait` to be told), **the operator may be down**: the
part that reports to CollectorCtrl runs as a single pod that is stopped before the new one starts, so a refused or
failing new pod leaves none. Your applications and collectors keep running, but nothing is reported. The webhook for
auto-instrumentation keeps its old pods until new ones are ready. Look at `kubectl -n collectorctrl-operator get pods,events`, then go back with
`helm rollback collectorctrl-operator -n collectorctrl-operator`. Credentials stay on their volume.

### From 0.9.2

- Apply the CRDs as shown above. With the old one the operator works, but a reverted workload lacks `lastExit`, how
  its failing pod ended.
- With `instrumentation.enabled=true`, a second Deployment `collectorctrl-operator-injector` with two pods takes over
  the webhook and the canary watch. Check that a `ResourceQuota` on the operator's namespace leaves room for them
  (requests 100m CPU and 256 MiB in total, limits 1 CPU and 1 GiB, and one more pod during upgrades).
- During this one upgrade the webhook moves to the new pods. Pods created in these seconds can miss the agent, so do
  not upgrade during a rollout of your applications. Later upgrades have no such gap.
- A NetworkPolicy, log query or alert for the webhook or for reverts must now select
  `app.kubernetes.io/name: collectorctrl-operator-injector`.
- If you create service accounts yourself (`serviceAccount.create=false`), name one in
  `instrumentation.webhook.serviceAccountName`; otherwise the observer's account gets the injector's permissions too.
- **Workloads with the label `"true"` are now guarded like canaries.** Pods whose agent cannot start are replaced by ones
  without it, also those that hang at the moment of the upgrade ([rules](auto-instrumentation.md#full-rollouts)). To keep
  the former behaviour, set `rollout.autoRevert: false` in your profiles
  (`instrumentation.defaultProfile.rollout.autoRevert`) and apply the CRDs first.
- With raw manifests, apply `deploy/rbac.yaml`, `deploy/webhook.yaml` and `deploy/deployment.yaml` together.

### From 0.9.1

- Apply the CRDs as shown above. With the old one the operator works, but `kubectl get instrumentations` lacks the new
  columns, and changing a profile does not clear `AgentCannotStart` after a revert.
- A profile whose agent cannot start is now `Ready=False`. Before, it stayed `True` until and after the revert. Alerts
  on that condition may fire for a problem that was there already.

### From 0.9.0

- The default memory limit is 1 GiB instead of 256 MiB and the request 256 MiB instead of 128 MiB ([sizing](#sizing)).
  Check that a `ResourceQuota` on the operator's namespace leaves room, otherwise the old pod stops and the new one is
  refused. Values you set yourself are kept.
- The chart refuses `instrumentation.enabled=true` with `rbac.clusterScoped=false`. If you run that combination, it
  instruments every namespace except the operator's own, without a canary limit or revert. Set one of the two before
  upgrading.
- The chart checks the `instrumentation` values: a misspelled key or a wrong type now stops the upgrade with a
  message, where it was ignored or failed later before.
- Exporter endpoints must start with `http://` or `https://`, also with protocol `grpc`; the Java agent does not start
  with `grpc://`. The chart and the CRD refuse such an endpoint, and pods that use a stored profile with one are skipped
  (`profile_invalid`). Correct your profiles first.
- With `registry.readImageConfig: true`, a pod whose image cannot be read, or whose image is private and sets
  `JAVA_TOOL_OPTIONS`, is now skipped instead of losing flags or exposing them ([Image ENV](auto-instrumentation.md#image-env)).
- Canary pods are evicted instead of deleted, which needs `create` on `pods/eviction`. The chart grants it; with raw
  manifests, apply `deploy/webhook.yaml` again.

### From 0.8

- A second CRD, `instrumentations.collectorctrl.io`, is added (apply `crds/instrumentation.yaml`, or
  `deploy/crd-instrumentation.yaml`). It is only used when `instrumentation.enabled=true`.
- Nothing else changes for existing installs: auto-instrumentation is off by default and adds RBAC, a Service and a
  `MutatingWebhookConfiguration` only when enabled ([auto-instrumentation.md](auto-instrumentation.md#enable-it)).

### From 0.6

- The default namespace changed from `collectorctrl` to `collectorctrl-operator`. Upgrade in the namespace you already
  use: the credential volume lives there, and moving it means re-enrolling every identity.
- Existing `CollectorMonitor` resources keep working. The label is now the recommended way to opt in.
- Installs that used `authMode: legacy` keep working until each identity has its own credential. Switch to
  `authMode: enroll` with an enrollment Secret afterwards.
- RBAC gains read access to Services (for topology). `helm upgrade` applies it.
- Check [CHANGELOG.md](../CHANGELOG.md) for the full list.

## Uninstall

If you use Java auto-instrumentation, [turn it off](auto-instrumentation.md#turn-it-off) and restart the instrumented
workloads first. Uninstalling does not restart anything: pods that carry the agent keep it, and nothing watches them
any more. This must print nothing before you go on:

```bash
kubectl get pods -A -l collectorctrl.io/instrumented=java
```

Then:

```bash
helm uninstall collectorctrl-operator -n collectorctrl-operator
# Optional, permanent: delete the credentials and the CRDs (this also deletes every CollectorMonitor and
# every Instrumentation profile, in all namespaces)
kubectl -n collectorctrl-operator delete pvc collectorctrl-operator-credentials
kubectl delete crd collectormonitors.collectorctrl.io instrumentations.collectorctrl.io
```

The opt-in labels stay on your workloads. Remove them as well, or a later install with instrumentation enabled adds the
agent again.

Uninstalling changes nothing in your collectors. Their entries in CollectorCtrl go offline and can be removed there.
