# Troubleshooting

Start with the operator's logs and, for `CollectorMonitor` resources, their status:

```bash
kubectl -n collectorctrl-operator get pods
kubectl -n collectorctrl-operator logs deploy/collectorctrl-operator --tail=200
# auto-instrumentation: webhook decisions and reverts
kubectl -n collectorctrl-operator logs -l app.kubernetes.io/name=collectorctrl-operator-injector --prefix --tail=200
kubectl get collectormonitors -A
kubectl -n <namespace> describe collectormonitor <name>
```

Label-discovered collectors have no status object. Their errors appear in the log as
`label-discovered collector could not be observed`, together with the workload and the failing `step`.

If the pod restarted, look at the newest pod and the previous container:

```bash
kubectl -n collectorctrl-operator logs <pod> --previous
```

## The operator does not start

| Symptom | Cause | Fix |
| --- | --- | --- |
| `ImagePullBackOff` | The image tag does not exist yet (for example `0.8.0` before the release tag was pushed), or the registry needs credentials | Use `--set image.tag=main --set image.pullPolicy=Always` for testing, or mirror the image and set `imagePullSecrets` |
| `OOMKilled` within seconds of the start, again and again | The cluster has more objects than the memory limit allows | Raise `resources.limits.memory` ([sizing](installation.md#sizing)); up to 0.9.0 the default was 256 MiB |
| `helm upgrade` fails with `nil pointer evaluating interface {}.enabled` or `chart defaults for instrumentation are missing` | `--reuse-values` ignores the defaults of the newer chart | Use `--reset-then-reuse-values` or your values file ([upgrading](installation.md#upgrading)) |
| No operator pod after an upgrade; the ReplicaSet shows `FailedCreate` with `exceeded quota` | The old pod is stopped first, and the new one asks for more memory than the namespace's `ResourceQuota` leaves | `helm rollback collectorctrl-operator -n collectorctrl-operator`, then raise the quota or set `resources` ([sizing](installation.md#sizing)) |
| `helm` fails with `values don't meet the specifications of the schema(s)` | A misspelled or invalid value under `instrumentation` | Fix the value named in the message |
| `CreateContainerConfigError`: secret not found | The enrollment Secret is missing, or the key is not `enrollment-token` | Create it in the operator's namespace (see [installation.md](installation.md#install-with-helm)) |
| Pod stays `Pending` | The credential PVC cannot be bound | Check `kubectl -n collectorctrl-operator get pvc`; set `credentialStorage.storageClassName` or `existingClaim` |
| `invalid OpAMP TLS configuration` | The CA file is unreadable or not PEM | Check that the `opampCAConfigMap` key is `ca.crt` and holds PEM certificates |
| `OpAMP endpoint must be an administrator-configured wss URL…` | `opamp.server` is not `wss://`, or has credentials, a query or a fragment | Use a plain `wss://host:port/v1/opamp` URL |
| `dial tcp 10.100.0.1:443: i/o timeout` | The pod cannot reach the Kubernetes API. On EKS this is usually a cluster security group without self-referencing ingress on 443 | Allow pod-to-API traffic (on EKS: ingress on TCP 443 from the cluster security group to itself) |
| `cluster identity is unavailable; set CLUSTER_ID` | Namespace-scoped install without `clusterID` | Set `clusterID` |
| `forbidden` listing resources | Namespace-scoped install, or RBAC changed by hand | Reinstall with the chart's RBAC; set `rbac.clusterScoped` to match what you need |

## The cluster does not appear in CollectorCtrl

- **TLS errors (`x509: certificate signed by unknown authority`).** Provide the CA with `opampCAConfigMap`.
  Verification cannot be disabled.
- **`401` or `403` on connect.** The token is not an Agent Enrollment token, has expired, or has no uses left. Each
  identity uses one enrollment, so a cluster with ten observed collectors needs at least eleven uses.
- **Connection refused or timeout.** Check egress from the operator namespace to the server host and port
  (NetworkPolicies, proxies, firewalls). The connection is a long-lived WebSocket; proxies must allow upgrades.
- **Cluster connection disabled.** `clusterObserver.enabled=false` hides the cluster entry and the candidate list.
  Opted-in collectors still appear.

## A collector does not appear, or shows an error

| Error or symptom | Cause | Fix |
| --- | --- | --- |
| Not listed at all | The label is on the pod template instead of the workload, or its value is not exactly `"true"` | Label the Deployment, DaemonSet or StatefulSet itself |
| Label disappears after a deploy | The label was added by hand, and Helm or GitOps restored the source | Add it to the collector's chart values or Git source |
| `multi-container workload requires collectorContainer…` | The pod has sidecars | Set `collectorctrl.io/container` (or `collectorContainer`) |
| `collectorContainer "x" does not exist` | Wrong container name | Use a name from `kubectl get <kind> <name> -o jsonpath='{.spec.template.spec.containers[*].name}'` |
| `collector container mounts 0 matching ConfigMaps…` | The config comes from a Secret, CLI flags or another source | Not supported in 0.7: the config must be mounted from a ConfigMap |
| `collector container mounts N matching ConfigMaps…` (N > 1) | Several candidate ConfigMaps | Set `collectorctrl.io/config-map` (or `configMapSelector.name`) |
| `ConfigMap x has N candidate config keys…` | Several keys and none is uniquely the YAML file | Set `collectorctrl.io/config-key` (or `configMapSelector.key`) |
| `ConfigMap key x/y is excluded from the collector's mounted volume` | The key is filtered out by volume `items` | Point at the key that is actually mounted |
| `ConfigMap x has no non-empty key "y"` | Typo in the key, or the key is empty | Check `kubectl get configmap x -o yaml` |
| `selector matched N workloads…` | The `CollectorMonitor` selector is ambiguous | Add `workloadSelector.kind` or `name`, or narrow `matchLabels` |
| `monitor opampServer must match the operator's configured OPAMP_SERVER` | The monitor points at another endpoint | Set it to exactly the operator's `opamp.server` |
| Listed under "Likely collectors not yet opted in" after labelling | The label was added in a namespace the operator does not watch | Check `rbac.clusterScoped`; a namespace-scoped operator only sees its own namespace |
| Role shown as `unknown` | No role evidence and no OTLP receiver, or the config could not be parsed (`config_error`) | Fix the config, or set `collectorctrl.io/role` |
| `workload/container is already observed by …` | Two `CollectorMonitor`s select the same workload | Keep one monitor per workload |
| Two collectors merged into one entry | Should not happen: identities use the workload UID and container. Collectors from before 0.6 used truncated IDs | Upgrade, then remove the stale entry in CollectorCtrl |
| Entry offline after recreating a workload | A deleted and recreated workload has a new UID, so it is a new identity | Remove the old entry; the new one enrolls automatically (one enrollment use) |

## Credentials

- **`enrollment token is required for a new workload`.** A new identity has no stored credential and no token is
  configured. Set `opamp.enrollmentSecret`.
- **`enrollment-token must contain a cce_ enrollment token`.** The Secret holds another kind of token.
- **`credential storage must be writable`.** The credential volume is read-only or not mounted.
- **`invalid persisted credential…`, or identities rejected after reinstalling.** The credential volume was deleted,
  replaced or corrupted. Follow [Credentials and recovery](installation.md#credentials-and-recovery).
- **Two observer pods running.** Only one replica of `collectorctrl-operator` is supported (the pods of
  `collectorctrl-operator-injector` do not count). Keep `replicaCount: 1`; the `Recreate` strategy stops
  the old pod first.

## Topology looks wrong

- **Endpoints shown as `unresolved`.** The endpoint uses `${env:…}`, or it names a Service that does not exist in the
  namespace. Environment values are not expanded, because the operator does not read pod environment or Secrets.
- **Target is a `service`, not a workload.** The Service's selector matches no workload, or more than one.
- **A gateway reached through an Ingress or external load balancer** is shown as `external`. This is expected: only
  in-cluster Services are resolved.

## Instrumentation readiness

| Symptom | Cause | What to do |
| --- | --- | --- |
| No readiness panel in CollectorCtrl | Server older than the readiness feature, `readiness.enabled=false`, the cluster connection is off, or your role lacks `zerotouch:view` | Upgrade the server; check the Helm values and your role |
| "Injectors: not checked" | Namespace-scoped install, or the ClusterRole lacks `list` on namespaces or mutatingwebhookconfigurations | Install cluster-scoped, or accept that injector conflicts are not detected |
| Many workloads show **Language unknown** | Application images rarely name their runtime, and image `ENV` is not read in 0.8 | Expected. Set `collectorctrl.io/language` on the workload (the drawer in CollectorCtrl gives the exact `kubectl annotate` command) |
| **Ready** although the image sets `JAVA_TOOL_OPTIONS` | Variables baked into the image are invisible without registry access | Every verdict carries this caveat; check the Dockerfile before instrumenting |
| An agent you know is running is missing | Baked into the image with no trace in the manifest, or the workload has no running pod (webhook-injected agents are found only in pods) | Check the reasons: "No running pod" is stated when it applies |
| A webhook you rely on is not listed | It does not mutate pods on CREATE, or its name, webhook name and service name do not identify an APM vendor | Open an issue with the webhook's name and service so the classifier can learn it |
| Workloads in a namespace are missing | The namespace is in `readiness.excludeNamespaces`, or it is the operator's own namespace | Adjust `readiness.excludeNamespaces` |

## Java auto-instrumentation

Start with the pod: `kubectl get pod <name> -o jsonpath='{.metadata.annotations}'` shows
`collectorctrl.io/instrumentation-status` and `-reason` for every pod the webhook saw.

| Symptom | Cause | What to do |
| --- | --- | --- |
| No `instrumentation-status` annotation at all | The webhook was not called: `instrumentation.enabled=false`, the label is not on the pod template (or not `true`/`canary`), the namespace is excluded, no injector pod answered in time (`failurePolicy: Ignore`), or the CA bundle is not published yet | `kubectl get mutatingwebhookconfiguration collectorctrl-operator-java -o jsonpath='{.webhooks[0].clientConfig.caBundle}'` must be non-empty; `kubectl -n collectorctrl-operator get pods -l app.kubernetes.io/name=collectorctrl-operator-injector`; check their logs for `webhook CA bundle published`; recreate the pod |
| `skipped` with `no_profile` | No `Instrumentation` in the namespace, none named, and no `default` in the operator namespace | Create one (`instrumentation.defaultProfile.create=true`) or annotate `collectorctrl.io/instrumentation` |
| `skipped` with `profile_invalid` | The profile has a value that would keep the pod or the agent from starting, for example a `grpc://` endpoint or an unknown sampler. The reason names the field | Correct the profile (`http://` or `https://`, also with protocol `grpc`), then recreate the pod |
| `skipped` with `agent_present` or `injector_present` | Another APM agent or injector already acts on this pod | Intended: remove the other agent first. The readiness report shows the same finding |
| `skipped` with `injectors_unknown` | The pod asks another injector for an agent, and the operator could not read the injector webhooks | Remove the other request, or restore `list` on `mutatingwebhookconfigurations` and `get` on namespaces; recreate the pod |
| `skipped` with `launcher_unreadable` | `JAVA_TOOL_OPTIONS` comes from a Secret, a field reference or a ConfigMap that cannot be read, `envFrom` names a Secret, or a private image sets it | Move the flags to a literal value or ConfigMap. For `envFrom`, you can set `collectorctrl.io/instrument-force: "true"` after confirming the source does not set `JAVA_TOOL_OPTIONS`. For a private image, set the same flags in the pod template |
| `skipped` with `image_env_unreadable` | `registry.readImageConfig` is on and the registry did not answer within 3 seconds, refused the read, or does not have the image | Recreate the pod: a slow read finishes in the background. If it stays, check the operator's log (`image configuration not read`), its egress to the registry and `credentialsSecret`, or set the flags in the pod template |
| `skipped` with `name_collision` | The pod already uses the name `collectorctrl-java-agent`, a mount at or around `/collectorctrl/java`, or a `COLLECTORCTRL_*` helper variable | Rename it in the pod template |
| `skipped` with `unsupported_os` | The pod is for Windows nodes; the agent image is a Linux image | Not supported. Remove the label |
| `skipped` with `container_ambiguous`, `container_not_found` or `not_java` | Several candidate containers, the annotated one does not exist, or no container looks like Java | Annotate `collectorctrl.io/instrument-container` and, if needed, `collectorctrl.io/language: java` on the pod template |
| `skipped` with `reverted` | A canary pod of this revision failed: crash loop, agent image not pulled, or never Ready ([rules](auto-instrumentation.md#canary-and-revert)) | Read `status.workloads[]` of the profile for the reason; fix and roll out a new revision |
| Both canary pods got the agent | Two pods were admitted in the same instant and the pod cache lagged | Known limit; use `replicas: 1` for the canary step or accept two |
| Pod stuck in `Init:ImagePullBackOff` | The agent image (`ghcr.io/open-telemetry/opentelemetry-operator/autoinstrumentation-java`) is not reachable. A canary, or a fifth or more of the pods labelled `"true"`, is reverted after about 3 minutes; fewer pods stay stuck | Mirror it and set `spec.java.image` on the profile, or set the label to `"false"` to get the application running ([Turn it off](auto-instrumentation.md#turn-it-off)) |
| No new pods; the ReplicaSet shows `FailedCreate` naming `collectorctrl-java-agent` | An admission rule rejects the added init container | Allow it in the policy, or set the label to `"false"` ([what can still stop a pod](auto-instrumentation.md#what-can-still-stop-a-pod)) |
| The profile is `Ready=False` with `AgentCannotStart` | The agent image cannot be pulled, or its init container may not run | Correct `spec.java.image` or the cluster's access to the registry. A reverted revision is tried again after any change to its pod template |
| A profile shows `TakesOver` | Running workloads would change to this profile at their next restart | Intended after you add a profile for a namespace. Otherwise name the wanted profile in the pod template with `collectorctrl.io/instrumentation`, or delete this one |
| The profile is `Ready=False` with `PodsFailing` or `PodsNotCreated` | A pod with the agent is failing, or the API server refuses new pods of a Deployment | Read the condition's message: `kubectl -n <namespace> describe instrumentation <name>`. A full rollout is reverted when a fifth of its pods or more fail ([rules](auto-instrumentation.md#full-rollouts)). To take the agent out yourself, set the label to `"false"` |
| CollectorCtrl shows `pending` with `missed: ...` | Pods were created while no webhook pod answered | Restart them. Check that the pods of `collectorctrl-operator-injector` are Ready |
| CollectorCtrl shows `skipped` with `namespace_excluded` or `webhook_missing` | The namespace is in `instrumentation.excludeNamespaces`, or the webhook configuration was deleted | Remove it from the list, or upgrade the chart with the feature enabled |
| A reverted canary keeps running; the log says `protected by a PodDisruptionBudget` | The pod is Ready and its budget allows no eviction | The operator tries again every 30 seconds. Let the budget allow one pod, or delete the pod yourself |
| `remove reverted canary pod ... is forbidden` in the log | RBAC from 0.9.0 lacks `create` on `pods/eviction` | Upgrade the chart, or apply `deploy/webhook.yaml` again |
| JVM flags from the Dockerfile disappeared | `env` shadows image `ENV`, and `registry.readImageConfig` is off (`image_env_not_checked` in the reason) | Set `readImageConfig: true` (and `credentialsSecret` for private images), or put the flags into the pod spec |
| `webhook configuration not updated yet` repeats in the logs | The `MutatingWebhookConfiguration` does not exist or RBAC lacks `get`/`update` on it | Check `WEBHOOK_CONFIGURATION_NAME` matches the object; with raw manifests apply `deploy/webhook.yaml` |

## Getting help

Open an issue with the operator version (`starting manager` log line), Kubernetes version, the collector chart and
version, and the relevant log lines. Remove tokens and hostnames you don't want to share. Report security problems
privately as described in [SECURITY.md](../SECURITY.md).
