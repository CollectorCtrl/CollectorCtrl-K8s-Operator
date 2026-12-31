# Security policy

## Reporting a vulnerability

Please **do not open a public issue** for security problems.

- Use GitHub's private reporting: **Security → Report a vulnerability** on this repository
  ([direct link](https://github.com/CollectorCtrl/CollectorCtrl-K8s-Operator/security/advisories/new)), or
- email **connect@collectorctrl.com** with "SECURITY" in the subject.

Include the operator version, Kubernetes platform, what an attacker could do, and steps to reproduce.
We acknowledge reports within 3 business days and agree a disclosure date with you once a fix is ready.

## Supported versions

| Version | Supported |
| --- | --- |
| 0.9.x | Yes |
| 0.8.x | Security fixes until 1.0 |
| < 0.8 | No: upgrade to 0.9 |

Fixes are made in the latest patch release of a supported version.

## Security model, in short

The operator has two modes. The default install **observes only**. Java auto-instrumentation is a separate switch
(`instrumentation.enabled`, off by default) that lets the operator change new pods, so review it separately.

| | Observe only (default) | With `instrumentation.enabled=true`, in addition |
| --- | --- | --- |
| **Changes in the cluster** | `status` of its own `CollectorMonitor` resources. Nothing else | Adds the OpenTelemetry Java agent to **new** pods labelled `collectorctrl.io/instrument-java`. **Evicts** a failing canary pod, or **deletes** it when it is not Ready and eviction fails (`canary.autoRevert`, on by default). Does the same with failing pods of a full rollout (`rollout.autoRevert`, on by default). Writes the `status` of `Instrumentation` profiles and the CA bundle in its own `MutatingWebhookConfiguration` |
| **Never changes** | Collector workloads, application workloads, pods, ConfigMaps, Secrets | Deployments, StatefulSets, DaemonSets, ConfigMaps, Secrets, running pods (other than removing failing pods that carry the agent) |
| **Kubernetes permissions** | `get/list/watch` on Deployments, DaemonSets, StatefulSets, ReplicaSets, Pods, ConfigMaps, Services and `CollectorMonitor`s in all namespaces; `get` on the `kube-system` namespace; with readiness, `list` on namespaces and mutating webhook configurations | The observer: `get/list/watch` on `Instrumentation` profiles. The injector, with its own service account: `get/list/watch` on workloads, pods and profiles; `get` on namespaces and ConfigMaps; `patch` on the status of profiles; `delete` on pods and `create` on `pods/eviction`; `list` on all and `get/update` on its own mutating webhook configuration; its Lease and events in its own namespace |
| **Secrets** | None through the API, unless you name them in `rbac.authSecretNames`. The enrollment token reaches the pod as an environment variable | `get` on the registry credential Secrets you name in `instrumentation.registryCredentialSecrets`, in any namespace. None by default |
| **Inbound network** | Metrics on `:8080` and health on `:8081`, without authentication | The admission webhook on `:9443` (TLS) |
| **Outbound network** | Kubernetes API and the CollectorCtrl server | Image registries, only when a profile sets `registry.readImageConfig: true` |

### What is sent to CollectorCtrl

- **Observed collectors** (labelled `collectorctrl.io/observe: "true"` or selected by a `CollectorMonitor`): pod
  health, a hash of the configuration and facts derived from it (component names, role, exporter endpoints; from
  0.9.1 only their scheme, host and port). The
  collector YAML itself is sent only with `collectorctrl.io/report-config: "true"` (or `reportConfig: true`).
- **Collectors that have not opted in:** workload metadata and image names.
- **Application workloads (readiness report, on by default)** in every namespace except the excluded ones: container
  names, images, language, detected APM agents with the path, module or profiler ID that loads them, and the names of
  injector webhooks. Launcher variables such as `JAVA_TOOL_OPTIONS` are reduced to agent-loading entries; other
  flags are counted, never copied, because they can carry credentials. For vendor variables such as `DD_*` only their number is sent.
- **`OTEL_*` variables are the exception: their names and values are sent** (up to 1,024 characters each), whether
  they are literals or come from a ConfigMap. The value is withheld when the variable *name* contains `HEADERS`,
  `TOKEN`, `KEY`, `SECRET`, `PASSWORD`, `CREDENTIAL` or `AUTH`. Do not put a credential into any other `OTEL_*`
  variable, for example into `OTEL_RESOURCE_ATTRIBUTES`. From 0.9.1, variables with `ENDPOINT` in their name are sent
  as scheme, host and port only, and `user:password@` is removed from URLs in the others.
- **Auto-instrumentation state** (from 0.10): whether it is on, the profiles with their exporter's scheme, host and
  port, and the conditions of their status. A condition can quote the API server's reason for refusing a pod, which may
  come from another admission webhook. Of a container that ended, only its name, the reason, the exit code and the time
  are sent and kept, never its termination message.
- **Namespace labels** only when you name them in `readiness.namespaceLabels` (from 0.10; none by default).
- **Values from Secrets are never read** for any of these reports.

Turn the readiness report off with `readiness.enabled=false`.

### Auto-instrumentation: what to review before you enable it

- **Who can use it.** Anyone who can set labels on a pod template can opt that workload in. A pod can name a profile in
  another namespace, and the profile's settings are then copied into that pod. Everything in a profile, `spec.env`
  included, is therefore readable by every workload that may use it: **do not put tokens into a profile as literal
  values.**
- **The agent image runs inside your application.** Its jar is loaded into the JVM with the application's own
  permissions, so whoever can edit a profile's `java.image` or `java.extraOptions` can run code in the workloads that
  use it. Restrict write access to `Instrumentation` resources accordingly, and mirror and pin the image by digest if
  your policy asks for it. The operator does not verify a signature on the agent image.
- **The webhook does not authenticate its caller.** Any client that can reach the Service can send it a made-up pod
  and read the answer. The answer holds the submitted pod, the settings of the profile it names and the decision
  with its reason. From 0.9.1 it never holds a value the operator looked up in a ConfigMap: the pod gets a reference
  that the kubelet resolves (0.9.0 returned the value, so upgrade). What the decision still tells is whether a
  ConfigMap or key exists, whether its value loads an APM agent, and whether it sets `OTEL_*` variables. With
  `registry.readImageConfig: true`, `JAVA_TOOL_OPTIONS` from an image that anyone can read is returned as a value;
  from an image that needs credentials it is not, and the pod is skipped. Limit access to port 9443 with a NetworkPolicy where your network plugin can
  still let the API server through; the chart does not ship one.
- **Registry access.** With `registry.readImageConfig: true` the operator fetches the image configuration over HTTPS
  from the registry named in the pod's image, so a pod author chooses the host. Credentials are sent only for the
  registry they are configured for.
- **What a compromised operator could do.** The pod that talks to CollectorCtrl and holds its credentials can only read the
  cluster. The injector pods hold no credentials and connect to nothing but the Kubernetes API and, if you allow it,
  image registries; but Kubernetes cannot limit their `delete` and eviction of pods to canaries, nor `update` on the
  webhook configuration to the CA bundle. An attacker with the injector's service account token could delete or evict pods in
  any namespace and point its webhook at another address. Protect the operator namespace like other cluster-wide
  controllers. Without the feature, none of these permissions is granted.
- **The added init container** copies one file. It runs with the application's user, or 65532 when the pod must not
  run as root and names no user, and gets none of the application's other rights: no privileges, no capabilities, a
  read-only root filesystem.
- **Webhook certificates.** Each injector pod makes its own CA and certificate. The private keys stay in its memory
  and are never written to a Secret.
- **Failure behaviour.** An operator that is down does not stop pods from starting (`failurePolicy: Ignore`). Other
  causes remain, such as an agent image that cannot be pulled:
  [what can still stop a pod](docs/auto-instrumentation.md#what-can-still-stop-a-pod).

### In both modes

- **Outbound only to CollectorCtrl, verified TLS.** One `wss://` connection per observed collector plus one per
  cluster. TLS verification cannot be disabled; a private CA can be added with `opampCAConfigMap`. The endpoint is
  pinned by the administrator (`OPAMP_SERVER`); a `CollectorMonitor` cannot redirect credentials elsewhere.
- **Server commands rejected.** The operator refuses OpAMP commands, connection-setting changes and emergency
  overrides from the server. The server cannot switch instrumentation on.
- **Per-identity credentials.** An enrollment token is exchanged for a per-agent credential, stored on a
  dedicated volume and reused on restart. Revoked identities never fall back to enrollment.
- **Hardened pod.** Distroless non-root image (UID 65532), read-only root filesystem, all capabilities dropped,
  no privilege escalation, `RuntimeDefault` seccomp profile.
- **Verifiable builds.** Images and the Helm chart are built by GitHub Actions from tagged commits, signed with
  Sigstore cosign (keyless), and images carry SBOM and SLSA provenance attestations
  ([docs/verifying.md](docs/verifying.md)). Base images and CI actions are pinned by digest. CodeQL, govulncheck,
  dependency review and OpenSSF Scorecard run on changes; govulncheck also checks `main` and the last release daily.
