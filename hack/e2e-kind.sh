#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright 2026 CollectorCtrl
#
# End-to-end smoke test on a kind cluster (used by CI, runnable locally):
# upgrades a published 0.8 release to the chart with a locally built image, adds
# sample workloads, and checks that the operator starts, holds only the
# permissions it documents, reconciles without RBAC errors, injects the Java
# agent into opted-in pods (one pod for a canary), and keeps its credential
# volume on uninstall. One application is a real JVM with the real agent image:
# its spans must arrive at a collector. Canaries whose agent image fails or
# cannot be pulled must be reverted. Needs access to Docker Hub and ghcr.io.
# No CollectorCtrl server is needed: the OpAMP endpoint is unreachable on
# purpose, so connection errors are expected and ignored.
#
# Usage: hack/e2e-kind.sh <image:tag>
set -euo pipefail

IMAGE="${1:?usage: hack/e2e-kind.sh <image:tag>}"
NS=collectorctrl-operator
RELEASE=collectorctrl-operator
SA="system:serviceaccount:${NS}:${RELEASE}"
INJECTOR="${RELEASE}-injector"
CHART="$(cd "$(dirname "$0")/.." && pwd)/helm-charts/collectorctrl-operator"
# Chart 0.4.0 is release 0.8.0, the last one without instrumentation values.
PREVIOUS_CHART="${PREVIOUS_CHART:-0.4.0}"

fail() {
  echo "FAIL: $*" >&2
  kubectl get pods -A -o wide >&2 || true
  kubectl get events -A --field-selector type=Warning --sort-by=.lastTimestamp 2>/dev/null | tail -30 >&2 || true
  kubectl -n "$NS" logs "deploy/${RELEASE}" --tail=200 >&2 || true
  injector_logs 200 >&2 || true
  exit 1
}
step() { echo; echo "==> $*"; }
# injector_logs [LINES] prints the logs of all injector pods.
injector_logs() { kubectl -n "$NS" logs -l "app.kubernetes.io/name=${INJECTOR}" --prefix --tail="${1:--1}"; }
# condition NAMESPACE PROFILE TYPE FIELD prints one field of a profile's condition.
condition() { kubectl -n "$1" get instrumentation "$2" -o jsonpath="{.status.conditions[?(@.type==\"$3\")].$4}"; }
# Pods named in the operator's "canary reverted" lines (stdin), each once: the
# operator logs a pod again until it sees that the pod is being deleted.
reverted_pods() { sed -n 's/.*canary reverted.*"pod": *"\([^"]*\)".*/\1/p' | sort -u; }

step "Sample workloads: an opted-in collector, an OTLP receiver and two applications"
kubectl create namespace observability --dry-run=client -o yaml | kubectl apply -f -
kubectl create namespace shop --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata: {name: agent-config, namespace: observability}
data:
  config.yaml: |
    receivers: {otlp: {protocols: {grpc: {}}}, kubeletstats: {}}
    exporters: {otlp: {endpoint: gateway.observability:4317}}
    service: {pipelines: {metrics: {receivers: [kubeletstats, otlp], exporters: [otlp]}}}
---
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: otel-agent
  namespace: observability
  labels: {collectorctrl.io/observe: "true", app.kubernetes.io/instance: platform}
spec:
  selector: {matchLabels: {app: otel-agent}}
  template:
    metadata: {labels: {app: otel-agent}}
    spec:
      containers:
        - name: otel-collector
          image: busybox:1.36
          command: ["sh", "-c", "sleep 3600"]
          volumeMounts: [{name: config, mountPath: /etc/otel}]
      volumes: [{name: config, configMap: {name: agent-config}}]
---
# The receiver prints every span it gets (debug exporter), so the test can read
# what arrived from its logs.
apiVersion: v1
kind: ConfigMap
metadata: {name: gateway-config, namespace: observability}
data:
  config.yaml: |
    receivers: {otlp: {protocols: {http: {endpoint: 0.0.0.0:4318}}}}
    exporters: {debug: {verbosity: detailed}, nop: {}}
    service:
      pipelines:
        traces: {receivers: [otlp], exporters: [debug]}
        metrics: {receivers: [otlp], exporters: [nop]}
        logs: {receivers: [otlp], exporters: [nop]}
---
apiVersion: v1
kind: Service
metadata: {name: otel-gateway, namespace: observability}
spec:
  selector: {app: otel-gateway}
  ports: [{name: otlp-http, port: 4318}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: otel-gateway, namespace: observability}
spec:
  selector: {matchLabels: {app: otel-gateway}}
  template:
    metadata: {labels: {app: otel-gateway}}
    spec:
      containers:
        - name: otel-collector
          image: otel/opentelemetry-collector:0.167.0
          args: ["--config=/etc/otel/config.yaml"]
          volumeMounts: [{name: config, mountPath: /etc/otel}]
      volumes: [{name: config, configMap: {name: gateway-config}}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: orders, namespace: shop}
spec:
  selector: {matchLabels: {app: orders}}
  template:
    metadata: {labels: {app: orders}}
    spec:
      containers:
        - name: app
          image: busybox:1.36
          command: ["sh", "-c", "sleep 3600"]
          env: [{name: JAVA_TOOL_OPTIONS, value: "-Xmx256m"}, {name: JAVA_HOME, value: /opt/java}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: shop, annotations: {collectorctrl.io/language: nodejs}}
spec:
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      containers:
        - name: app
          image: busybox:1.36
          command: ["sh", "-c", "sleep 3600"]
          env: [{name: NODE_OPTIONS, value: "--require newrelic"}]
EOF

step "Upgrade from a published release with the documented commands (chart ${PREVIOUS_CHART})"
kubectl create namespace "$NS" --dry-run=client -o yaml | kubectl apply -f -
kubectl -n "$NS" create secret generic collectorctrl-auth --from-literal=enrollment-token=cce_e2e_not_a_real_token \
  --dry-run=client -o yaml | kubectl apply -f -
helm install "$RELEASE" oci://ghcr.io/collectorctrl/charts/collectorctrl-operator --version "$PREVIOUS_CHART" \
  --namespace "$NS" --wait --timeout 3m \
  --set opamp.server=wss://collectorctrl.invalid:4320/v1/opamp \
  --set opamp.enrollmentSecret=collectorctrl-auth --set clusterName=e2e
kubectl apply -f "$CHART/crds/"
helm upgrade "$RELEASE" "$CHART" --namespace "$NS" --reset-then-reuse-values --wait --timeout 3m \
  --set image.repository="${IMAGE%:*}" --set image.tag="${IMAGE##*:}" --set image.pullPolicy=Never
helm upgrade "$RELEASE" "$CHART" --namespace "$NS" --reset-then-reuse-values --wait --timeout 3m \
  --set instrumentation.enabled=true --set instrumentation.defaultProfile.create=true \
  --set instrumentation.defaultProfile.exporterEndpoint=http://otel-gateway.observability:4318
kubectl -n "$NS" rollout status "deploy/${RELEASE}" --timeout=120s || fail "operator did not become ready"
kubectl -n "$NS" rollout status "deploy/${INJECTOR}" --timeout=120s || fail "injector did not become ready"
[ "$(kubectl -n "$NS" get deploy "$RELEASE" -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="CLUSTER_NAME")].value}')" = "e2e" ] || fail "the upgrade lost clusterName"

step "RBAC is exactly what the docs promise"
can() { kubectl auth can-i --as="$1" "${@:2}" >/dev/null 2>&1; }
OWN_WEBHOOK="mutatingwebhookconfigurations.admissionregistration.k8s.io/${RELEASE}-java"
# allowed ACCOUNT PERMISSION... and denied ACCOUNT PERMISSION...
allowed() { for p in "${@:2}"; do
  # shellcheck disable=SC2086
  can "$1" $p || fail "$1 lacks permission: $p"
done; }
denied() { for p in "${@:2}"; do
  # shellcheck disable=SC2086
  if can "$1" $p; then fail "$1 has unexpected permission: $p"; fi
done; }
allowed "$SA" "list deployments.apps -A" "watch pods -A" "list configmaps -A" "list services -A" "list namespaces" \
  "list mutatingwebhookconfigurations.admissionregistration.k8s.io" "get namespaces/kube-system" "list instrumentations.collectorctrl.io -A"
# The observer only reads, also with auto-instrumentation.
denied "$SA" "delete pods -A" "create pods --subresource=eviction -A" "patch instrumentations.collectorctrl.io --subresource=status -A" "update $OWN_WEBHOOK"
allowed "${SA}-injector" "list deployments.apps -A" "watch pods -A" "get configmaps -A" "get namespaces" \
  "list mutatingwebhookconfigurations.admissionregistration.k8s.io" "list instrumentations.collectorctrl.io -A" \
  "patch instrumentations.collectorctrl.io --subresource=status -A" "delete pods -A" "create pods --subresource=eviction -A" \
  "update $OWN_WEBHOOK" "update leases.coordination.k8s.io/${INJECTOR} -n $NS"
denied "${SA}-injector" "list configmaps -A" "list services -A" "update leases.coordination.k8s.io -n kube-system" "get collectormonitors.collectorctrl.io -A"
for account in "$SA" "${SA}-injector"; do
  denied "$account" "get secrets -A" "list secrets -A" "get secrets -n $NS" "update deployments.apps -A" "patch configmaps -A" \
    "create pods -A" "update pods -A" "update mutatingwebhookconfigurations.admissionregistration.k8s.io/some-other-webhook" \
    "create mutatingwebhookconfigurations.admissionregistration.k8s.io" "update instrumentations.collectorctrl.io -A" \
    "update collectormonitors.collectorctrl.io -A" "update leases.coordination.k8s.io -A"
done
echo "RBAC ok"

step "Webhook: CA bundle published, opted-in Java pods get the agent, canary is one pod"
for _ in $(seq 1 30); do
  CA="$(kubectl get mutatingwebhookconfiguration "${RELEASE}-java" -o jsonpath='{.webhooks[0].clientConfig.caBundle}')"
  [ -n "$CA" ] && break
  sleep 2
done
[ -n "$CA" ] || fail "webhook caBundle was not published"
kubectl apply -f - <<'EOF2'
apiVersion: apps/v1
kind: Deployment
metadata: {name: billing, namespace: shop}
spec:
  replicas: 1
  selector: {matchLabels: {app: billing}}
  template:
    metadata: {labels: {app: billing, collectorctrl.io/instrument-java: "true"}}
    spec:
      containers:
        - name: app
          image: busybox:1.36
          command: ["sh", "-c", "sleep 3600"]
          env: [{name: JAVA_TOOL_OPTIONS, value: "-Xmx256m"}, {name: JAVA_HOME, value: /opt/java}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: inventory, namespace: shop, annotations: {collectorctrl.io/language: java}}
spec:
  replicas: 2
  selector: {matchLabels: {app: inventory}}
  template:
    metadata: {labels: {app: inventory, collectorctrl.io/instrument-java: canary}}
    spec:
      containers:
        - name: app
          image: busybox:1.36
          command: ["sh", "-c", "sleep 3600"]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: legacy, namespace: shop}
spec:
  replicas: 1
  selector: {matchLabels: {app: legacy}}
  template:
    metadata: {labels: {app: legacy, collectorctrl.io/instrument-java: "true"}}
    spec:
      containers:
        - name: app
          image: busybox:1.36
          command: ["sh", "-c", "sleep 3600"]
          env: [{name: JAVA_TOOL_OPTIONS, value: "-javaagent:/opt/dd/dd-java-agent.jar"}]
EOF2
kubectl -n shop rollout status deploy/billing --timeout=180s || fail "billing did not roll out (agent init image pull?)"
kubectl -n shop rollout status deploy/inventory --timeout=180s || fail "inventory did not roll out"
kubectl -n shop rollout status deploy/legacy --timeout=120s || fail "legacy did not roll out"
BILLING="$(kubectl -n shop get pods -l app=billing -o jsonpath='{.items[0].metadata.name}')"
kubectl -n shop get pod "$BILLING" -o jsonpath='{.spec.initContainers[*].name}' | grep -q collectorctrl-java-agent || fail "billing pod has no agent init container"
JTO="$(kubectl -n shop get pod "$BILLING" -o jsonpath='{.spec.containers[0].env[?(@.name=="JAVA_TOOL_OPTIONS")].value}')"
case "$JTO" in
  "-Xmx256m -javaagent:/collectorctrl/java/opentelemetry-javaagent.jar"*) ;;
  *) fail "billing JAVA_TOOL_OPTIONS was not merged: $JTO" ;;
esac
kubectl -n shop get pod "$BILLING" -o jsonpath='{.spec.containers[0].env[?(@.name=="OTEL_EXPORTER_OTLP_ENDPOINT")].value}' | grep -q 'otel-gateway.observability:4318' || fail "billing pod lacks exporter settings"
[ "$(kubectl -n shop get pod "$BILLING" -o jsonpath='{.metadata.annotations.collectorctrl\.io/instrumentation-status}')" = "injected" ] || fail "billing pod not marked injected"
INSTRUMENTED="$(kubectl -n shop get pods -l app=inventory,collectorctrl.io/instrumented=java --no-headers | wc -l | tr -d ' ')"
[ "$INSTRUMENTED" = "1" ] || fail "canary should instrument exactly one inventory pod, got $INSTRUMENTED"
LEGACY="$(kubectl -n shop get pods -l app=legacy -o jsonpath='{.items[0].metadata.name}')"
kubectl -n shop get pod "$LEGACY" -o jsonpath='{.metadata.annotations.collectorctrl\.io/instrumentation-reason}' | grep -q '^agent_present' || fail "legacy pod with a Datadog agent was not skipped"
[ -z "$(kubectl -n shop get pod "$LEGACY" -o jsonpath='{.spec.initContainers}')" ] || fail "legacy pod was changed"
for _ in $(seq 1 30); do
  PODS="$(kubectl -n "$NS" get instrumentation default -o jsonpath='{.status.podsInstrumented}')"
  [ "${PODS:-0}" = "2" ] && break
  sleep 2
done
[ "${PODS:-0}" = "2" ] || fail "Instrumentation status reports ${PODS:-0} pods, want 2"
echo "Webhook ok: merged flags, exporter set, canary limited to one pod, foreign agent left alone, status rolled up"

step "Webhook: a direct caller gets a reference, never the ConfigMap value"
kubectl -n shop create configmap db --from-literal=url=e2e-canary-value
kubectl -n "$NS" port-forward "svc/${RELEASE}-webhook" 19443:443 >/dev/null 2>&1 &
FORWARD=$!
REVIEW='{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"1","kind":{"group":"","version":"v1","kind":"Pod"},"resource":{"group":"","version":"v1","resource":"pods"},"namespace":"shop","operation":"CREATE","object":{"apiVersion":"v1","kind":"Pod","metadata":{"name":"x","labels":{"collectorctrl.io/instrument-java":"true"}},"spec":{"containers":[{"name":"a","image":"a","command":["java"],"env":[{"name":"JAVA_TOOL_OPTIONS","valueFrom":{"configMapKeyRef":{"name":"db","key":"url"}}}]}]}}}}'
PATCH=""
for _ in $(seq 1 15); do
  PATCH="$(curl -sk --noproxy '*' --max-time 10 -H 'Content-Type: application/json' -d "$REVIEW" "https://127.0.0.1:19443/mutate-pod-java" | sed -n 's/.*"patch":"\([^"]*\)".*/\1/p' | base64 -d)" || true
  [ -n "$PATCH" ] && break
  sleep 2
done
kill "$FORWARD" 2>/dev/null || true
case "$PATCH" in
  *e2e-canary-value*) fail "the webhook returned a ConfigMap value" ;;
  *COLLECTORCTRL_JAVA_TOOL_OPTIONS*) echo "No leak: the answer refers to the ConfigMap" ;;
  *) fail "unexpected webhook answer: ${PATCH:-none}" ;;
esac

step "Canary revert: a broken agent image reverts the revision once and stays reverted"
kubectl apply -f - <<'EOF2'
apiVersion: collectorctrl.io/v1alpha1
kind: Instrumentation
metadata: {name: broken-agent, namespace: shop}
spec:
  exporter: {endpoint: http://otel-gateway.observability:4318}
  java: {image: "busybox:1.36"}
  canary: {maxRestarts: 2, autoRevert: true}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: flaky, namespace: shop}
spec:
  replicas: 1
  selector: {matchLabels: {app: flaky}}
  template:
    metadata:
      labels: {app: flaky, collectorctrl.io/instrument-java: canary}
      annotations: {collectorctrl.io/instrumentation: broken-agent}
    spec:
      containers:
        - name: app
          image: busybox:1.36
          command: ["sh", "-c", "sleep 3600"]
          env: [{name: JAVA_HOME, value: /opt/java}]
EOF2
for _ in $(seq 1 60); do
  ST="$(kubectl -n shop get instrumentation broken-agent -o jsonpath='{.status.workloads[0].state}')"
  [ "$ST" = "reverted" ] && break
  sleep 3
done
[ "$ST" = "reverted" ] || fail "broken-agent canary was not reverted (state: ${ST:-none})"
kubectl -n shop rollout status deploy/flaky --timeout=120s || fail "flaky did not recover after the revert"
FLAKY="$(kubectl -n shop get pods -l app=flaky --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}')"
kubectl -n shop get pod "$FLAKY" -o jsonpath='{.metadata.annotations.collectorctrl\.io/instrumentation-reason}' | grep -q '^reverted:' || fail "replacement pod was not skipped as reverted"
[ -z "$(kubectl -n shop get pod "$FLAKY" -o jsonpath='{.spec.initContainers}')" ] || fail "replacement pod still has the agent"
kubectl -n shop delete pod "$FLAKY" --wait=false; sleep 20
kubectl -n shop rollout status deploy/flaky --timeout=120s || fail "flaky did not recover after pod deletion"
REVERTED="$(injector_logs | reverted_pods)"
[ "$(grep -c . <<<"$REVERTED")" = "1" ] || fail "expected exactly one reverted pod, saw: ${REVERTED:-none}"
ST="$(kubectl -n shop get instrumentation broken-agent -o jsonpath='{.status.workloads[0].state}')"
[ "$ST" = "reverted" ] || fail "revert record lost after pod recreation (state: ${ST:-none})"
# Billing and inventory run with the default profile; broken-agent is the first in their namespace.
TAKES="$(condition shop broken-agent TakesOver message)"
case "$TAKES" in
  *"shop/Deployment/billing (now ${NS}/default)"*) ;;
  *) fail "broken-agent does not say that it takes over billing: ${TAKES:-no condition}" ;;
esac
echo "Revert ok: one pod reverted, replacement pods start without the agent, record kept, takeover announced"

step "Canary revert: an agent image that cannot be pulled does not keep the application down"
kubectl create namespace no-registry --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f - <<'EOF2'
apiVersion: collectorctrl.io/v1alpha1
kind: Instrumentation
metadata: {name: unpullable, namespace: no-registry}
spec:
  exporter: {endpoint: http://otel-gateway.observability:4318}
  java: {image: "registry.invalid/autoinstrumentation-java:none"}
  canary: {autoRevert: true}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: catalog, namespace: no-registry}
spec:
  replicas: 1
  selector: {matchLabels: {app: catalog}}
  template:
    metadata: {labels: {app: catalog, collectorctrl.io/instrument-java: canary}}
    spec:
      containers:
        - name: app
          image: busybox:1.36
          command: ["sh", "-c", "sleep 3600"]
          env: [{name: JAVA_HOME, value: /opt/java}]
EOF2
# The profile says so long before the revert, and still does afterwards.
for _ in $(seq 1 40); do
  WHY="$(condition no-registry unpullable Ready reason)"
  [ "$WHY" = "AgentCannotStart" ] && break
  sleep 3
done
[ "$WHY" = "AgentCannotStart" ] || fail "profile with an unpullable agent image is not reported (Ready reason: ${WHY:-none})"
ST="$(kubectl -n no-registry get instrumentation unpullable -o jsonpath='{.status.workloads[0].state}')"
[ "$ST" = "canary" ] || fail "expected the canary to be on trial still, got: ${ST:-none}"
# Longer than for a crash: a pull error counts only after a grace period.
ST=""
for _ in $(seq 1 120); do
  ST="$(kubectl -n no-registry get instrumentation unpullable -o jsonpath='{.status.workloads[0].state}')"
  [ "$ST" = "reverted" ] && break
  sleep 3
done
[ "$ST" = "reverted" ] || fail "canary with an unpullable agent image was not reverted (state: ${ST:-none})"
kubectl -n no-registry rollout status deploy/catalog --timeout=120s || fail "catalog did not start without the agent"
[ -z "$(kubectl -n no-registry get pods -l app=catalog,collectorctrl.io/instrumented=java --field-selector=status.phase=Running -o name)" ] || fail "catalog still runs with the agent"
[ "$(condition no-registry unpullable Ready status)" = "False" ] || fail "profile is Ready again although its agent never started"
echo "Unpullable image ok: reported, reverted, application running without the agent, profile not Ready"

step "Full rollout: an agent that breaks the application is taken out, one that does not is left in"
kubectl create namespace rollout --dry-run=client -o yaml | kubectl apply -f -
# "breaks" stops when it has the agent. "broken" always stops, with or without.
for app in breaks broken; do
  case "$app" in
    breaks) CMD='case "$JAVA_TOOL_OPTIONS" in *javaagent*) sleep 2; exit 1;; esac; sleep 3600' ;;
    broken) CMD='sleep 2; exit 1' ;;
  esac
  kubectl apply -f - <<EOF2
apiVersion: apps/v1
kind: Deployment
metadata: {name: ${app}, namespace: rollout}
spec:
  replicas: 3
  selector: {matchLabels: {app: ${app}}}
  template:
    metadata: {labels: {app: ${app}, collectorctrl.io/instrument-java: "true"}}
    spec:
      containers:
        - name: app
          image: busybox:1.36
          command: ["sh", "-c", '${CMD}']
          env: [{name: JAVA_HOME, value: /opt/java}]
          readinessProbe: {exec: {command: ["true"]}, initialDelaySeconds: 5}
EOF2
done
for _ in $(seq 1 10); do
  [ -n "$(kubectl -n rollout get pods -l app=breaks,collectorctrl.io/instrumented=java -o name)" ] && break
  sleep 1
done
[ -n "$(kubectl -n rollout get pods -l app=breaks,collectorctrl.io/instrumented=java -o name)" ] || fail "breaks did not get the agent at first"
kubectl -n rollout rollout status deploy/breaks --timeout=300s || fail "breaks does not run although the agent was to blame"
[ -z "$(kubectl -n rollout get pods -l app=breaks,collectorctrl.io/instrumented=java --field-selector=status.phase=Running -o name)" ] || fail "breaks still runs with the agent"
rollout_reason() { kubectl -n "$NS" get instrumentation default -o jsonpath="{.status.workloads[?(@.name==\"$1\")].reason}"; }
rollout_reason breaks | grep -q 'pods failed with the agent' || fail "no reason recorded for breaks: $(rollout_reason breaks)"
for _ in $(seq 1 60); do
  rollout_reason broken | grep -q 'probably not the cause' && break
  sleep 3
done
rollout_reason broken | grep -q 'probably not the cause' || fail "broken: the agent is still blamed: $(rollout_reason broken)"
KEPT="$(kubectl -n rollout get pods -l app=broken,collectorctrl.io/instrumented=java --no-headers | wc -l | tr -d ' ')"
[ "$KEPT" = "2" ] || fail "broken: one pod is replaced as a test, so 2 should still have the agent, got ${KEPT}"
kubectl delete namespace rollout --timeout=120s
echo "Full rollout ok: breaks runs without the agent, broken was tested with one pod and left alone"

step "LimitRange: the agent's init container keeps to the namespace's limits"
kubectl create namespace limited --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f - <<'EOF2'
apiVersion: v1
kind: LimitRange
metadata: {name: bounds, namespace: limited}
spec:
  limits:
    - type: Container
      min: {cpu: 50m, memory: 64Mi}
      maxLimitRequestRatio: {cpu: "4", memory: "2"}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: ledger, namespace: limited}
spec:
  replicas: 1
  selector: {matchLabels: {app: ledger}}
  template:
    metadata: {labels: {app: ledger, collectorctrl.io/instrument-java: "true"}}
    spec:
      containers:
        - name: app
          image: busybox:1.36
          command: ["sh", "-c", "sleep 3600"]
          env: [{name: JAVA_HOME, value: /opt/java}]
          resources:
            requests: {cpu: 100m, memory: 128Mi}
            limits: {cpu: 200m, memory: 256Mi}
EOF2
kubectl -n limited rollout status deploy/ledger --timeout=180s || fail "ledger got no pod in a namespace with a LimitRange"
[ "$(kubectl -n limited get pods -l app=ledger -o jsonpath='{.items[0].metadata.annotations.collectorctrl\.io/instrumentation-status}')" = "injected" ] || fail "ledger was not instrumented"
echo "LimitRange ok"

step "Real Java application: the agent starts and its spans reach the collector"
# Pod Security 'restricted' is enforced, so the injected init container must
# meet it as well.
kubectl create namespace payments --dry-run=client -o yaml | kubectl apply -f -
kubectl label namespace payments pod-security.kubernetes.io/enforce=restricted --overwrite
kubectl apply -f - <<'EOF2'
apiVersion: v1
kind: ConfigMap
metadata: {name: checkout-source, namespace: payments}
data:
  App.java: |
    import com.sun.net.httpserver.HttpServer;
    import java.net.InetSocketAddress;
    import java.net.URI;
    import java.net.http.HttpClient;
    import java.net.http.HttpRequest;
    import java.net.http.HttpResponse;

    public class App {
      public static void main(String[] args) throws Exception {
        HttpServer server = HttpServer.create(new InetSocketAddress(8080), 0);
        server.createContext("/pay", exchange -> {
          exchange.sendResponseHeaders(204, -1);
          exchange.close();
        });
        server.start();
        HttpClient client = HttpClient.newHttpClient();
        HttpRequest request = HttpRequest.newBuilder(URI.create("http://localhost:8080/pay")).build();
        while (true) {
          client.send(request, HttpResponse.BodyHandlers.discarding());
          Thread.sleep(1000);
        }
      }
    }
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: checkout, namespace: payments}
spec:
  replicas: 1
  selector: {matchLabels: {app: checkout}}
  template:
    metadata: {labels: {app: checkout, collectorctrl.io/instrument-java: "true"}}
    spec:
      # Compiled first: the agent stays off when "java App.java" runs the source
      # directly, because it treats that as a JDK tool.
      initContainers:
        - name: compile
          image: &jdk eclipse-temurin:21.0.13.1_2-jdk-alpine
          command: ["javac", "-d", "/classes", "/source/App.java"]
          securityContext: &restricted
            runAsNonRoot: true
            runAsUser: 65534
            allowPrivilegeEscalation: false
            capabilities: {drop: [ALL]}
            seccompProfile: {type: RuntimeDefault}
          volumeMounts: [{name: source, mountPath: /source}, {name: classes, mountPath: /classes}]
      containers:
        - name: app
          image: *jdk
          command: ["java", "-cp", "/classes", "App"]
          env: [{name: JAVA_TOOL_OPTIONS, value: "-Xmx128m"}]
          securityContext: *restricted
          resources:
            requests: {cpu: 100m, memory: 256Mi}
            limits: {memory: 512Mi}
          volumeMounts: [{name: classes, mountPath: /classes}]
      volumes:
        - {name: source, configMap: {name: checkout-source}}
        - {name: classes, emptyDir: {}}
EOF2
kubectl -n observability rollout status deploy/otel-gateway --timeout=180s || fail "the OTLP receiver did not start"
kubectl -n payments rollout status deploy/checkout --timeout=300s || fail "checkout did not roll out"
CHECKOUT="$(kubectl -n payments get pods -l app=checkout,collectorctrl.io/instrumented=java -o jsonpath='{.items[0].metadata.name}')"
[ -n "$CHECKOUT" ] || fail "checkout was not instrumented"
# All of these must be in one ResourceSpans block of the collector's debug output.
WANT="service.name: Str(checkout)|k8s.namespace.name: Str(payments)|k8s.deployment.name: Str(checkout)|k8s.container.name: Str(app)|k8s.pod.name: Str(${CHECKOUT})|: GET /pay|: Server"
span_received() {
  kubectl -n observability logs deploy/otel-gateway | awk -v want="$WANT" '
    BEGIN { n = split(want, w, "|") }
    /ResourceSpans #/ { hits = 0; split("", seen) }
    { for (i = 1; i <= n; i++) if (!(i in seen) && index($0, w[i])) { seen[i] = 1; if (++hits == n) found = 1 } }
    END { exit !found }'
}
RECEIVED=no
for _ in $(seq 1 40); do
  if span_received; then RECEIVED=yes; break; fi
  sleep 3
done
if [ "$RECEIVED" != yes ]; then
  kubectl -n payments logs "$CHECKOUT" -c app --tail=50 >&2 || true
  kubectl -n observability logs deploy/otel-gateway --tail=100 >&2 || true
  fail "no server span from checkout with the expected service.name and k8s attributes"
fi
echo "Telemetry ok: server span received from pod ${CHECKOUT}"

step "Reconcile for a while, then read the logs"
sleep 45
LOGS="$(kubectl -n "$NS" logs "deploy/${RELEASE}"; injector_logs)"
grep -q 'starting manager' <<<"$LOGS" || fail "no startup log line"
if grep -iE 'is forbidden|panic|unable to create controller' <<<"$LOGS"; then fail "errors in operator logs"; fi
RESTARTS="$(kubectl -n "$NS" get pods -o jsonpath='{range .items[*]}{.status.containerStatuses[0].restartCount}{"\n"}{end}' | sort -u)"
[ "$RESTARTS" = "0" ] || fail "operator pods restarted: $(tr '\n' ' ' <<<"$RESTARTS")"
echo "Operator healthy, no RBAC errors, no restarts"

step "New pods get the agent while the injector pods are replaced"
kubectl create namespace steady --dry-run=client -o yaml | kubectl apply -f -
kubectl -n "$NS" rollout restart "deploy/${INJECTOR}"
kubectl -n "$NS" rollout status "deploy/${INJECTOR}" --timeout=180s >/dev/null &
ROLLOUT=$!
CREATED=0; MISSED=0; LAST=no
while :; do
  # A server-side dry run passes through the webhook and stores nothing.
  STATUS="$(kubectl -n steady run "p-${CREATED}" --image=busybox:1.36 --env=JAVA_HOME=/opt/java --labels=collectorctrl.io/instrument-java=true \
    --restart=Never --dry-run=server -o jsonpath='{.metadata.annotations.collectorctrl\.io/instrumentation-status}')" || fail "pod refused"
  CREATED=$((CREATED + 1))
  [ "$STATUS" = "injected" ] || MISSED=$((MISSED + 1))
  # Go on until the old pods are gone, not only until the new ones are ready.
  if ! kill -0 "$ROLLOUT" 2>/dev/null; then
    [ "$LAST" = yes ] && break
    [ "$(kubectl -n "$NS" get pods -l "app.kubernetes.io/name=${INJECTOR}" --no-headers | wc -l | tr -d ' ')" = "2" ] && LAST=yes
  fi
done
wait "$ROLLOUT" || fail "injector did not roll out"
[ "$MISSED" = "0" ] || fail "${MISSED} of ${CREATED} pods missed the agent while the injector was replaced"
CAS="$(kubectl get mutatingwebhookconfiguration "${RELEASE}-java" -o jsonpath='{.webhooks[0].clientConfig.caBundle}' | base64 -d | grep -c BEGIN)"
[ "$CAS" = "2" ] || fail "expected the CAs of the two injector pods in the webhook configuration, got ${CAS}"
echo "Availability ok: ${CREATED} pods created during the replacement, none missed"

step "Turn instrumentation off: running pods keep the agent until they are restarted"
helm upgrade "$RELEASE" "$CHART" --namespace "$NS" --reset-then-reuse-values --wait --timeout 3m \
  --set instrumentation.enabled=false
if kubectl get mutatingwebhookconfiguration "${RELEASE}-java" >/dev/null 2>&1; then fail "webhook configuration still exists"; fi
kubectl -n payments get pod "$CHECKOUT" >/dev/null || fail "turning instrumentation off removed a running pod"
kubectl -n payments rollout restart deploy/checkout
kubectl -n payments rollout status deploy/checkout --timeout=180s || fail "checkout did not restart"
# The old pod may still be terminating.
for _ in $(seq 1 30); do
  LEFT="$(kubectl -n payments get pods -l collectorctrl.io/instrumented=java -o name)"
  [ -z "$LEFT" ] && break
  sleep 2
done
[ -z "$LEFT" ] || fail "checkout still carries the agent after the restart"
echo "Switched off: webhook gone, restarted pods run without the agent"

step "Uninstall keeps the credential volume"
helm uninstall "$RELEASE" --namespace "$NS" --wait
kubectl -n "$NS" get pvc "${RELEASE}-credentials" >/dev/null || fail "credential PVC was deleted on uninstall"
echo "Credential PVC retained"

echo; echo "E2E passed"
