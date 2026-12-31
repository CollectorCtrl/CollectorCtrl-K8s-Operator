# Java auto-instrumentation

From 0.9 the operator can add the **OpenTelemetry Java agent** to application pods you opt in. It is the first
feature where the operator changes anything in your cluster, so it is off by default, opt-in per workload, limited
to new pods (nothing running is touched), and designed to fail towards "pod starts without the agent" rather than
"pod does not start". [What can still stop a pod](#what-can-still-stop-a-pod) lists the cases that remain.

- **OpenTelemetry only.** The agent image must carry an OpenTelemetry Java agent (upstream or an OTel-based
  distribution). Other vendors' agents are never injected.
- **Never next to another agent.** A pod that already loads an APM agent of any vendor, or that another injector
  webhook would act on, is left alone and says why.
- **JVM flags are preserved.** `JAVA_TOOL_OPTIONS` from the pod spec or a ConfigMap is extended, not replaced. With
  `registry.readImageConfig: true` the operator also keeps flags baked into the image. Where it cannot tell which flags
  would be lost, it leaves the pod alone.
- **Canary and revert.** Start with one pod per workload revision. If it crash-loops or its agent image cannot be
  pulled, the revision is reverted and the pod replaced by one without the agent ([rules](#canary-and-revert)).

## Enable it

```bash
helm upgrade --install collectorctrl-operator oci://ghcr.io/collectorctrl/charts/collectorctrl-operator \
  --version 0.5.2 --namespace collectorctrl-operator --reset-then-reuse-values \
  --set instrumentation.enabled=true \
  --set instrumentation.defaultProfile.create=true \
  --set instrumentation.defaultProfile.exporterEndpoint=http://otel-agent.observability:4318
```

`--reset-then-reuse-values` needs Helm 3.14 or later; `--reuse-values` fails on an install that came from 0.8. When you
upgrade from 0.8, apply the CRDs first ([upgrading](installation.md#upgrading)). The operator must be installed
cluster-wide: the chart refuses this with `rbac.clusterScoped=false`.

This installs the `Instrumentation` CRD (with the chart's other CRD), a `MutatingWebhookConfiguration` with
`failurePolicy: Ignore`, a Service for the webhook, a `default` profile in the release namespace, and a second
Deployment, the **injector** ([availability](#availability)). No cert-manager is needed. Without Helm, apply `deploy/crd-instrumentation.yaml` and `deploy/webhook.yaml` and set
`INSTRUMENTATION=true` in the deployment (`INSTRUMENTATION=true ./deploy/deploy.sh` does both).

## Profiles

An `Instrumentation` says where telemetry goes and how the rollout behaves. Which profile a pod uses:

1. the one named in the pod template annotation `collectorctrl.io/instrumentation: <name>` or `<namespace>/<name>`;
2. otherwise the single `Instrumentation` in the pod's namespace;
3. otherwise `default` in the operator namespace;
4. otherwise the pod is skipped with `no_profile`.

```yaml
apiVersion: collectorctrl.io/v1alpha1
kind: Instrumentation
metadata:
  name: default
  namespace: collectorctrl-operator
spec:
  exporter:
    endpoint: http://otel-agent.observability:4318   # OTLP; http:// or https://, also for grpc
    protocol: http/protobuf                           # or grpc
  propagators: [tracecontext, baggage]
  sampler: {type: parentbased_traceidratio, argument: "0.25"}
  resourceAttributes: {deployment.environment: production}
  env:                                                # extra OTEL_* variables; never overwrite the container's own
    - {name: OTEL_LOGS_EXPORTER, value: none}
  java:
    image: ""                                         # empty: upstream autoinstrumentation-java pinned in the operator
    extraOptions: ""                                  # JVM flags appended after -javaagent
  registry:
    readImageConfig: false                            # see "Image ENV"
    credentialsSecret: ""                             # kubernetes.io/dockerconfigjson in this namespace
  canary:
    maxRestarts: 3
    autoRevert: true
```

The full field list is in [configuration.md](configuration.md#instrumentation-resource).

## Opt a workload in

Add a label to the **pod template** of a Deployment, StatefulSet or DaemonSet (your Helm values or manifests, as
usual), and roll it out:

```yaml
spec:
  template:
    metadata:
      labels:
        collectorctrl.io/instrument-java: "canary"   # one pod per revision; "true" for every pod
```

| Label value | Effect |
| --- | --- |
| `canary` | The first new pod of each workload revision gets the agent; the others start unchanged |
| `true` | Every new pod gets the agent |
| anything else, or absent | Nothing happens; pods already carrying the agent keep it until they are replaced |

Optional pod template annotations:

| Annotation | Purpose |
| --- | --- |
| `collectorctrl.io/instrumentation` | Profile to use (`name` or `namespace/name`) |
| `collectorctrl.io/instrument-container` | Which container or containers (comma-separated). Not needed for Java containers the operator recognises: all of them are instrumented |
| `collectorctrl.io/language: java` | Settles the language when the operator cannot infer it (also read by readiness) |
| `collectorctrl.io/instrument-force: "true"` | Proceed although JVM flags could be lost: an `envFrom` Secret or an unreadable ConfigMap might set `JAVA_TOOL_OPTIONS`, or the image configuration could not be read. The reason then notes `envfrom_secret_forced`, `configmap_unread_forced` or `image_env_unreadable` |

The journey in CollectorCtrl: the readiness report shows the workload as *review* with `injection_requested` until
the first pod restarts, then *instrumented*, with the rollout state (`canary`, `rolled-out`, `reverted`, `skipped`,
`pending`) under `instrumentation`.

## What the webhook does

For a new pod with the label, in this order:

1. **Already done.** The pod carries the operator's label or agent init container because the API server re-invoked
   the webhook after another mutation: no change (`already_injected`).
2. **Profile.** None found: skip (`no_profile`). It has a value that would keep the pod or the agent from starting,
   such as a `grpc://` endpoint: skip (`profile_invalid`). The `Instrumentation` CRD refuses such values when a profile
   is saved; profiles stored before 0.9.1 can still have them.
3. **Revert record.** The profile's status says this workload revision was reverted: skip (`reverted`).
4. **Canary.** Mode `canary` and another instrumented pod of this revision exists: skip (`canary_present`).
5. **Other agents.** The same analysis as the readiness report runs on the pod. Any APM agent (javaagent flag,
   init container, preload library, profiler, ...) of any vendor: skip (`agent_present`). Any other injector webhook
   whose selectors match the pod: skip (`injector_present`). The pod asks another injector for an agent and the
   webhooks cannot be read: skip (`injectors_unknown`).
6. **Container.** The annotated containers (one name, or several separated by commas), else every Java container,
   else the single application container (noted as `language_assumed`). Several containers of unknown language:
   skip (`container_ambiguous`). A Node.js, Python, .NET or Go container only: skip (`not_java`). When several
   containers of a pod are instrumented, each reports as its own service, `<workload>-<container>`. A container named
   in the annotation that does not exist: skip (`container_not_found`). A pod for Windows nodes: skip
   (`unsupported_os`). A volume, mount path, container or variable name the injection needs is in use: skip
   (`name_collision`).
7. **Launcher.** The `JAVA_TOOL_OPTIONS` the process would have had is found: a literal value, a ConfigMap key
   or an `envFrom` ConfigMap, else the image configuration when the registry read is allowed. A value from a
   ConfigMap is not copied into the pod: the pod gets a reference to it that the kubelet resolves. A value
   from a Secret, a field or resource reference, or, without `instrument-force`, a ConfigMap that cannot be read or an
   `envFrom` Secret: skip (`launcher_unreadable`). The operator never reads Secrets that pods use. See
   [Image ENV](#image-env) for images that cannot be read.
8. **Mutation.** An `emptyDir` volume, an init container that copies `/javaagent.jar` from the agent image into
   it, a read-only mount in the application container, `JAVA_TOOL_OPTIONS=<existing> -javaagent:/collectorctrl/java/opentelemetry-javaagent.jar [extraOptions]`,
   and the OTel SDK variables the container does not already set, directly or through a ConfigMap: `OTEL_EXPORTER_OTLP_ENDPOINT`,
   `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_SERVICE_NAME` (the workload name), `OTEL_RESOURCE_ATTRIBUTES`
   (`k8s.namespace.name`, `k8s.pod.name`, `k8s.container.name`, `k8s.deployment.name`, then the profile's, then the
   application's own, which win), and the profile's propagators, sampler and `env`. An application with its own
   exporter endpoint or sampler keeps all settings that belong to it. Values that Kubernetes must look up are passed
   through helper variables named `COLLECTORCTRL_*`.

The init container takes the application container's user, group, `runAsNonRoot` and seccomp profile, so that Pod
Security accepts it where it accepts the application. When the pod must not run as root and names no user, it runs as
65532 (on OpenShift the platform assigns the user). It gets none of the application's other rights: no privileges, no
capabilities, a read-only root filesystem. Its CPU, memory and ephemeral storage requests and limits are the
application container's, which satisfies a `LimitRange` and keeps the pod's quality of service class. Init containers
run before the application, so this reserves nothing extra. If the application sets none, `spec.java.resources` of the
profile applies, which is empty by default.

Every pod the webhook looked at carries the outcome:

```
collectorctrl.io/instrumentation-status: injected | skipped
collectorctrl.io/instrumentation-reason: <code>: <explanation>      (skipped) or notes (injected)
collectorctrl.io/instrumentation:        <namespace>/<profile>      (injected)
collectorctrl.io/instrumentation-mode:   canary | all               (injected)
collectorctrl.io/instrumented:           java                       (label, injected)
```

```bash
kubectl -n shop get pods -L collectorctrl.io/instrumented \
  -o custom-columns='NAME:.metadata.name,STATUS:.metadata.annotations.collectorctrl\.io/instrumentation-status,REASON:.metadata.annotations.collectorctrl\.io/instrumentation-reason'
```

The webhook always answers *allowed*. If no injector answers within 5 seconds, the API server skips the webhook
(`failurePolicy: Ignore`) and the pod starts without the agent.

## Availability

The webhook and the canary watch run in the Deployment `collectorctrl-operator-injector`, apart from the observer that
reports to CollectorCtrl. An observer that is down or being upgraded does not affect them.

- **Two pods by default** (`instrumentation.webhook.replicas`), spread over nodes and zones where possible. Upgrades
  start a new pod before an old one stops, and a `PodDisruptionBudget` lets node drains take one pod at a time. A
  stopping pod answers for another 10 seconds, until no node sends requests to it.
- **One pod watches canaries**, chosen with a Lease. When it stops, another takes over at once; when it is lost
  without warning, after about 15 seconds.
- **Certificates.** Each pod makes its own CA and certificate, valid for 90 days, and replaces them after 60. Private
  keys stay in the pod's memory. The webhook configuration trusts the CAs of all running pods, and a pod counts as
  ready only after its CA is in there.
- **What remains.** When a node fails without warning, requests may still go to its pod until Kubernetes notices, and
  pods created in that time can miss the agent. They get it at their next restart. The same is true when all injector
  pods are down.

## What can still stop a pod

`failurePolicy: Ignore` covers a webhook that does not answer. Once the agent has been added, the pod has one more
init container, and these cases remain:

| Case | What happens | What to do |
| --- | --- | --- |
| **The agent image cannot be pulled** (registry blocked or rate-limited, wrong name, missing pull secret) | The pod waits in `Init:ImagePullBackOff` and the application does not start. A `canary` is reverted and replaced after about 3 minutes, and so are the pods of a [full rollout](#full-rollouts) when a fifth or more are affected. A smaller number of pods, on one node for example, keeps waiting | Mirror the image and set `spec.java.image`. Run a canary on the same node pools before `"true"`. A canary proves the pull on its own node only |
| **An admission rule rejects the changed pod** (a policy on allowed registries or init containers, for example) | The API server refuses the pod. The controller of the workload shows `FailedCreate` events, and there is no pod to revert, not even for a canary. For a Deployment the profile shows `Ready=False` with reason `PodsNotCreated` and the message | Allow the agent image and the `collectorctrl-java-agent` init container in the policy, or remove the label |
| **The application fails with the agent** (too little memory, an incompatible library) | The container restarts. A `canary` is reverted, and a [full rollout](#full-rollouts) when a fifth of its pods or more fail. Otherwise the profile shows `Ready=False` with reason `PodsFailing` | Leave room for the agent in the memory limit; start with a canary |

A rolling update keeps the old pods while new ones do not become ready, so a failed rollout normally does not take the
application down. A `Recreate` strategy, a node drain or a single replica does not have that protection.

To get an affected workload running again, set the label to `"false"`; see [Turn it off](#turn-it-off).

## Image ENV

Kubernetes `env` shadows a variable of the same name baked into the image. A `JAVA_TOOL_OPTIONS` set with
`ENV` in the Dockerfile is therefore invisible to the webhook unless it reads the image configuration. With
`registry.readImageConfig: true` the operator fetches the manifest and config (two or three small GETs per image,
cached, no layers) from the registry, anonymously or with the `kubernetes.io/dockerconfigjson` Secret named in
`registry.credentialsSecret` (grant it with the Helm value `instrumentation.registryCredentialSecrets`).

| Result of the read | What happens |
| --- | --- |
| The image does not set `JAVA_TOOL_OPTIONS` | The agent is added |
| It does, and anyone can read the image | The flags are kept, noted `image_env_merged` |
| It does, and the image needs credentials | Skipped (`launcher_unreadable`): the value would become readable for anyone who can call the webhook. Set the same flags in the pod template |
| The registry cannot be read, or not within 3 seconds | Skipped (`image_env_unreadable`), because flags could be lost. The read goes on in the background, so the next new pod usually gets the agent. With `instrument-force` the agent flag is set on its own |

A container that sets `JAVA_TOOL_OPTIONS` itself needs no read. With the read disabled, every other injected pod is
noted `image_env_not_checked`.

## Canary and revert

With `canary`, the first new pod of a workload revision (pod template hash for Deployments, controller revision for
StatefulSets and DaemonSets) gets the agent and the rest start unchanged. The `Instrumentation` controller watches
instrumented pods. The revision is **reverted** when its canary pod shows one of these:

| Sign | Counted |
| --- | --- |
| The agent init container cannot start: image pull or container configuration error | after 3 minutes, so that a registry hiccup does not count |
| The agent init container has not finished, without an error (a hanging pull) | after 10 minutes |
| The agent init container crash-loops, or failed and restarted `canary.maxRestarts` times | at once |
| A container with the agent restarts `canary.maxRestarts` times (default 3), is in `CrashLoopBackOff` or restarts after `OOMKilled` | only in the first 30 minutes after it could start; later restarts are not blamed on the agent. A container that fails only after running for 10 minutes or more gets 30 minutes per allowed restart (90 by default) |
| A container with the agent cannot be created (configuration error, not an image pull) | after 3 minutes, only when at least two pods of the same revision without the agent are Ready and none is unready |
| A container with the agent runs for 15 minutes without the pod ever being Ready | only when at least two pods of the same revision without the agent are Ready and none is unready |

Restarts of sidecars without the agent do not count. When the agent init container fails a Job's canary pod for good
(`restartPolicy: Never`), the revert is recorded, the failed pod stays for its logs, and the Job's next pod starts
without the agent. A revert does this:

- the profile's `status.workloads[]` entry becomes `state: reverted` with the reason and `lastExit`, how a container of
  the canary last ended (the pod is removed next), and the webhook skips every further pod of that revision
  (`reverted`);
- with `canary.autoRevert: true` (default) the failing pod is evicted; its replacement starts without the agent. A
  `PodDisruptionBudget` is respected while the pod is Ready: the operator then tries again every 30 seconds. A pod that
  is not Ready is deleted when eviction fails, because it serves nobody;
- a new revision (any change to the pod template) is tried again. The record is kept for at least 15 minutes and
  for as long as the reverted revision still exists and asks for the agent (its ReplicaSet with that pod template
  hash, or the StatefulSet or DaemonSet); it is dropped once the revision is gone.

### Full rollouts

With `"true"`, every new pod gets the agent, and there is usually none without it to compare with. The operator
therefore looks at the pods of a revision together, by the same signs as for a canary:

- When **a fifth of them or more** fail, the revision is reverted: its further pods start without the agent. Pods that
  work keep it until they restart.
- Pods in which **the agent cannot start** are replaced at once.
- When **the application crashes**, one failing pod is replaced first. If the new one becomes Ready without the agent,
  the others follow; those that are Ready between crashes one at a time, and a `PodDisruptionBudget` is respected. If
  it fails too, the operator stops there and adds "the agent is probably not the cause" to the reason.
- Crashes are **not** blamed on the agent when a pod of the same revision has been Ready with it for 30 minutes, or when
  pods without it crash as well. Failing pods then show in the workload's `reason` and in `Ready`.

A new revision gets the agent again. Set `rollout.autoRevert: false` in the profile to have failures reported only.
Pods without a controller are never removed, because nothing would create them again; that is also true for a canary.

### What the profile's status says

`kubectl get instrumentations -A` shows `Ready` and its reason; `describe` shows the message with the workload.

| `Ready` | Reason | Meaning |
| --- | --- | --- |
| `False` | `InvalidProfile` | The profile has a value that would keep the pod or the agent from starting. No pod gets it |
| `False` | `PodsNotCreated` | The API server refuses the pods of a Deployment |
| `False` | `AgentCannotStart` | The agent's init container cannot start (reported after 30 seconds), or a canary was reverted because of it. This is up to the agent image or the cluster, so other workloads would meet it too. After a revert it stays until the profile is changed, the agent starts in another pod, or the reverted revision is gone |
| `False` | `PodsFailing` | A pod that runs with the agent is failing. Of a reverted rollout: also without it |
| `True` | `Active` | None of these. A canary or rollout that was reverted because the application failed is named in the message |

A second condition, `TakesOver=True`, is there while running workloads would get this profile at their next restart
instead of the one they run with. That happens when you create the first profile in a namespace whose workloads use
`default`, or delete one. The message names them. To keep a workload on its profile, name it in the pod template with
`collectorctrl.io/instrumentation`. The readiness report carries the same note for each workload. Jobs and pods
without a controller are not checked.

Two pods created in the same instant can both become canaries. Set `"true"` when the canary looks good; set the label to `"false"` (or remove it) and restart the
rollout to take the agent out again. Pods already carrying the agent are never modified in place.

```bash
kubectl -n collectorctrl-operator get instrumentation default -o yaml   # status.workloads[], podsInstrumented
```

## Turn it off

The agent is added when a pod is created, so it is also removed only when a pod is replaced. Turning the feature off
never touches running pods: they keep the agent, and keep sending telemetry, until they restart.

**One workload.** Set the label to `"false"` (or remove it) in the pod template, in your Helm values or Git source.
Changing the template starts a normal rollout, and the new pods have no agent:

```bash
kubectl -n shop patch deployment orders --type merge \
  -p '{"spec":{"template":{"metadata":{"labels":{"collectorctrl.io/instrument-java":"false"}}}}}'
```

**One profile.** Delete the `Instrumentation`, then restart the workloads that used it. A workload without a profile is
skipped (`no_profile`), but one whose namespace profile is gone falls back to `default` in the operator namespace if
that exists. Use the label when you want to be certain.

**The whole cluster.** Disable the feature, then restart what still carries the agent:

```bash
helm upgrade collectorctrl-operator oci://ghcr.io/collectorctrl/charts/collectorctrl-operator \
  --version 0.5.2 --namespace collectorctrl-operator --reset-then-reuse-values \
  --set instrumentation.enabled=false

# Pods that still carry the agent, and the workload each belongs to
kubectl get pods -A -l collectorctrl.io/instrumented=java \
  -o custom-columns='NAMESPACE:.metadata.namespace,POD:.metadata.name,OWNER:.metadata.ownerReferences[0].name'
kubectl -n shop rollout restart deployment/orders
```

Helm removes the webhook, its RBAC and the default profile it created, including the record of reverted revisions in
the profile's status. Profiles you created yourself stay. From this moment new pods start without the agent, and
failing canaries are no longer reverted, so restart the remaining pods soon.

**In an emergency**, stop injection at once without Helm. The operator cannot recreate the object; the next
`helm upgrade` with the feature enabled does:

```bash
kubectl delete mutatingwebhookconfiguration collectorctrl-operator-java
```

The opt-in labels stay on your workloads. If you enable the feature again, their next new pods get the agent again.
To remove the operator altogether, continue with [Uninstall](installation.md#uninstall).

## Permissions

With `instrumentation.enabled=true` the observer only gains `get`/`list`/`watch` on `instrumentations`. The injector has
a service account of its own with:

- `get`/`list`/`watch` on Deployments, StatefulSets, DaemonSets, ReplicaSets, pods and `instrumentations`, and `get` on
  namespaces and ConfigMaps;
- `patch` on the status of `instrumentations`;
- `create` on `pods/eviction` and `delete` on pods (auto revert only);
- `list` on all `mutatingwebhookconfigurations` and `get`/`update` on the operator's own;
- `get` on the Secrets you list in `instrumentation.registryCredentialSecrets`;
- in the operator's namespace: its Lease and events.

Neither can write workloads, ConfigMaps or Secrets. The kind end-to-end test checks this.

## Limits

- Java only in 0.9; Node.js, Python and .NET follow in 1.0.
- `JDK_JAVA_OPTIONS` and `_JAVA_OPTIONS` are left as they are (the JVM reads them in addition).
- Image configuration is read for the `linux/amd64` manifest (or the first Linux one) of a multi-architecture image.
- The webhook decides from the pod and its namespace, plus the `collectorctrl.io/language` annotation of the owning
  Deployment, StatefulSet or DaemonSet. Other workload-level annotations
  must be on the pod template to be seen by the webhook.
- Not available in namespace-scoped installs. The chart refuses `rbac.clusterScoped=false` with
  `instrumentation.enabled=true`, because the webhook is cluster-wide while such an operator sees one namespace: it
  could neither limit canaries nor revert failing pods elsewhere. With raw manifests, do not combine
  `deploy/webhook.yaml` with `WATCH_NAMESPACE`.
