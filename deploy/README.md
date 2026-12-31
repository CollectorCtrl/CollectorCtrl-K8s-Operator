# Deploying the CollectorCtrl observer with kubectl

The **Helm chart** in `helm-charts/collectorctrl-operator` is the supported install
path; see the [main README](../README.md). These raw manifests mirror the chart's
defaults for clusters where Helm isn't available.

What gets installed in the `collectorctrl-operator` namespace:

| File | Contents |
|------|----------|
| `namespace.yaml` | The `collectorctrl-operator` namespace |
| `crd.yaml` | The `CollectorMonitor` CRD (same as the chart's `crds/crd.yaml`) |
| `rbac.yaml` | ServiceAccount plus read-only ClusterRole/Binding (includes `list` on namespaces and webhooks for the readiness report). No Secret access is needed |
| `credentials-pvc.yaml` | Retained 128Mi claim for per-workload credentials |
| `deployment.yaml` | The observer: one replica, `Recreate` strategy, enrollment auth. `INSTRUMENTATION` is `"false"` |
| `crd-instrumentation.yaml` | The `Instrumentation` CRD (same as the chart's `crds/instrumentation.yaml`) |
| `webhook.yaml` | Optional, for Java auto-instrumentation: the injector (two replicas) with its RBAC, Service, `PodDisruptionBudget` and `MutatingWebhookConfiguration`. Apply it and set `INSTRUMENTATION=true` (`INSTRUMENTATION=true ./deploy/deploy.sh`). Not together with `WATCH_NAMESPACE` |
| `example-instrumentation.yaml` | A `default` auto-instrumentation profile to edit and apply |

Image: `ghcr.io/collectorctrl/collectorctrl-k8s-operator/operator:0.9.2` (set in `deployment.yaml`).

## Prerequisites

- Kubernetes 1.30+ and `kubectl` access with permission to create CRDs and cluster RBAC.
- A CollectorCtrl server with Kubernetes role/topology support (server `main` from 2026-10-19 or later), reachable from the cluster over
  `wss://` (port 4320) with a certificate the observer trusts. Certificate
  verification cannot be turned off; supply your CA if it is private.
- An **Agent Enrollment** token (`cce_…`) from **Settings → API Tokens → Agent Enrollment**. The cluster
  connection uses one enrollment, and each observed collector workload uses one more.
- A storage class that can provision the credential claim.

## Install with the script

From the repository root:

```bash
OPAMP_SERVER=wss://collectorctrl.example.com:4320/v1/opamp ./deploy/deploy.sh
# Private CA:
OPAMP_SERVER=wss://collectorctrl.example.com:4320/v1/opamp \
OPAMP_CA_FILE=./ca.pem ./deploy/deploy.sh
```

The script prompts for the enrollment token (or reads `ENROLL_TOKEN`), creates the
`collectorctrl-auth` Secret, applies the manifests and sets `OPAMP_SERVER`.

## Install by hand

```bash
kubectl apply -f deploy/namespace.yaml
kubectl create secret generic collectorctrl-auth -n collectorctrl-operator \
  --from-literal=enrollment-token=cce_YOUR_TOKEN
kubectl apply -f deploy/crd.yaml
kubectl apply -f deploy/crd-instrumentation.yaml
kubectl apply -f deploy/rbac.yaml
kubectl apply -f deploy/credentials-pvc.yaml
# Edit OPAMP_SERVER in deployment.yaml first
kubectl apply -f deploy/deployment.yaml
```

For a private CA, create `kubectl create configmap collectorctrl-opamp-ca -n collectorctrl-operator --from-file=ca.crt=./ca.pem`
and uncomment the `OPAMP_CA_FILE` lines in `deployment.yaml`.

The memory limit in `deployment.yaml` (1 GiB) fits about 5,000 pods in the cluster; see
[sizing](../docs/installation.md#sizing).

## Turn Java auto-instrumentation off, uninstall

```bash
kubectl delete -f deploy/webhook.yaml
kubectl -n collectorctrl-operator set env deployment/collectorctrl-operator INSTRUMENTATION=false
kubectl get pods -A -l collectorctrl.io/instrumented=java   # keep the agent until you restart them
```

Restart those workloads before you remove the operator
([details](../docs/auto-instrumentation.md#turn-it-off)). To uninstall, delete `deployment.yaml` and `rbac.yaml`;
`credentials-pvc.yaml` holds the credentials, and deleting the two CRDs deletes every `CollectorMonitor` and
`Instrumentation`.

## Observe a collector

Add the opt-in label to the collector workload, normally through its Helm values, and deploy as usual:

```yaml
labels:
  collectorctrl.io/observe: "true"
```

Collectors that have not opted in are listed in CollectorCtrl under **Fleet → Kubernetes** as
"Likely collectors not yet opted in". See [docs/configuration.md](../docs/configuration.md) for the optional
annotations.

A `CollectorMonitor` resource is the alternative when you cannot change the workload's labels. Edit
`example-collectormonitor.yaml` (or `coralogix-collectormonitor.yaml`) so the selector matches **exactly one**
workload and `opampServer` equals the observer's endpoint, then:

```bash
kubectl apply -f deploy/example-collectormonitor.yaml
kubectl get collectormonitors -A
```

## Upgrading from the shared-secret prototype

Earlier manifests used `OPAMP_SECRET_KEY` and a `secret-key` Secret. To migrate
without re-enrolling by hand:

1. Keep server legacy mode on, apply `credentials-pvc.yaml`, and run the observer
   once with `OPAMP_AUTH_MODE=legacy` and `OPAMP_SECRET_KEY` so it saves per-workload
   credentials.
2. Switch to `deployment.yaml` from this folder (enrollment mode) and keep the claim.
3. Remove `auth.secretRef`/`secret-key` and the deprecated `driftDetection`,
   `emergencyMode`, `enrichWithNodeMetadata` and `healthCheck.metricsPort` fields
   from your monitors.
4. Turn server legacy mode off.

New installs should use enrollment directly.

## Troubleshooting

| Symptom | Check |
|---------|-------|
| Pod `CreateContainerConfigError` | Secret `collectorctrl-auth` with key `enrollment-token` exists in `collectorctrl-operator` |
| Pod `Pending` | The credential claim is bound (`kubectl get pvc -n collectorctrl-operator`) |
| TLS or `x509` errors in logs | Endpoint hostname matches the certificate; supply the CA |
| Monitor error "opampServer must match" | `spec.opampServer` equals the observer's `OPAMP_SERVER` exactly |
| Monitor reports ambiguous workload or ConfigMap | Narrow `matchLabels`, or set `configMapSelector.name`/`key` |
| Workload re-enrolment fails after revoke | Reset the identity under Agent Enrollment; see [docs/installation.md](../docs/installation.md#credentials-and-recovery) |

More in [docs/troubleshooting.md](../docs/troubleshooting.md).

```bash
kubectl logs -n collectorctrl-operator -l app.kubernetes.io/name=collectorctrl-operator
```

The observer exposes metrics on `:8080/metrics` and health on `:8081`.
