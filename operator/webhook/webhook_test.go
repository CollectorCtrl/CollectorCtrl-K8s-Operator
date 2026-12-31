// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package webhook

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	admissionreq "k8s.io/api/admission/v1"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/collectorctrl/collectorctrl/internal/instrument"
	"github.com/collectorctrl/collectorctrl/internal/registry"
	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
)

func scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	_ = admissionv1.AddToScheme(s)
	_ = appsv1.AddToScheme(s)
	_ = v1.AddToScheme(s)
	return s
}

func injector(t *testing.T, objects ...client.Object) *PodInjector {
	t.Helper()
	s := scheme()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
	return &PodInjector{Client: c, APIReader: c, OperatorNamespace: "collectorctrl-operator", OwnWebhookName: "collectorctrl-operator-java", Decoder: admission.NewDecoder(s)}
}

func request(t *testing.T, pod *corev1.Pod) admission.Request {
	t.Helper()
	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatal(err)
	}
	return admission.Request{AdmissionRequest: admissionreq.AdmissionRequest{
		UID: "1", Namespace: "shop", Operation: admissionreq.Create,
		Kind:   metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
		Object: runtime.RawExtension{Raw: raw},
	}}
}

func optedInPod(label string) *corev1.Pod {
	ctrl := true
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{GenerateName: "orders-abc12-", Namespace: "shop",
		Labels:          map[string]string{v1.LabelInstrumentJava: label, "pod-template-hash": "abc12"},
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "orders-abc12", UID: "rs-1", Controller: &ctrl}}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "acme/orders:1", Command: []string{"java", "-jar", "app.jar"}}}}}
}

func defaultProfile() *v1.Instrumentation {
	return &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: instrument.DefaultProfileName, Namespace: "collectorctrl-operator"},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}}}
}

func patchedPod(t *testing.T, resp admission.Response, original *corev1.Pod) *corev1.Pod {
	t.Helper()
	if !resp.Allowed {
		t.Fatalf("denied: %+v", resp.Result)
	}
	// Apply the JSON patch by re-running the same mutation path is circular;
	// instead decode the patch operations and check the essentials.
	out := original.DeepCopy()
	for _, op := range resp.Patches {
		switch {
		case op.Path == "/spec/initContainers" && op.Operation == "add":
			raw, _ := json.Marshal(op.Value)
			_ = json.Unmarshal(raw, &out.Spec.InitContainers)
		case op.Path == "/spec/containers/0/env" && op.Operation == "add":
			raw, _ := json.Marshal(op.Value)
			_ = json.Unmarshal(raw, &out.Spec.Containers[0].Env)
		case strings.HasPrefix(op.Path, "/metadata/annotations"):
			if out.Annotations == nil {
				out.Annotations = map[string]string{}
			}
			if op.Path == "/metadata/annotations" {
				raw, _ := json.Marshal(op.Value)
				_ = json.Unmarshal(raw, &out.Annotations)
			} else {
				key := strings.ReplaceAll(strings.TrimPrefix(op.Path, "/metadata/annotations/"), "~1", "/")
				out.Annotations[key], _ = op.Value.(string)
			}
		case strings.HasPrefix(op.Path, "/metadata/labels/"):
			key := strings.ReplaceAll(strings.TrimPrefix(op.Path, "/metadata/labels/"), "~1", "/")
			out.Labels[key], _ = op.Value.(string)
		}
	}
	return out
}

func TestWebhookInjectsWithDefaultProfile(t *testing.T) {
	h := injector(t, defaultProfile(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}})
	pod := optedInPod("true")
	resp := h.Handle(context.Background(), request(t, pod))
	out := patchedPod(t, resp, pod)
	if len(out.Spec.InitContainers) != 1 || out.Spec.InitContainers[0].Name != instrument.InitContainerName {
		t.Fatalf("init containers: %+v", out.Spec.InitContainers)
	}
	if out.Annotations[v1.AnnotationInstrumentationStatus] != "injected" || out.Annotations[v1.AnnotationInstrumentation] != "collectorctrl-operator/default" {
		t.Fatalf("annotations: %v", out.Annotations)
	}
	if out.Labels[v1.LabelInstrumented] != "java" {
		t.Fatalf("labels: %v", out.Labels)
	}
	found := false
	for _, e := range out.Spec.Containers[0].Env {
		if e.Name == "JAVA_TOOL_OPTIONS" && strings.Contains(e.Value, instrument.AgentJar) {
			found = true
		}
	}
	if !found {
		t.Fatalf("env: %+v", out.Spec.Containers[0].Env)
	}
}

func TestWebhookPrefersNamespaceProfileAndAnnotation(t *testing.T) {
	nsProfile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "shop-tracing", Namespace: "shop"}, Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://shop-gw:4318"}}}
	named := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "debug", Namespace: "observability"}, Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://debug:4318"}}}
	h := injector(t, defaultProfile(), nsProfile, named)
	pod := optedInPod("true")
	out := patchedPod(t, h.Handle(context.Background(), request(t, pod)), pod)
	if out.Annotations[v1.AnnotationInstrumentation] != "shop/shop-tracing" {
		t.Fatalf("profile: %v", out.Annotations[v1.AnnotationInstrumentation])
	}
	pod = optedInPod("true")
	pod.Annotations = map[string]string{v1.AnnotationInstrumentation: "observability/debug"}
	out = patchedPod(t, h.Handle(context.Background(), request(t, pod)), pod)
	if out.Annotations[v1.AnnotationInstrumentation] != "observability/debug" {
		t.Fatalf("profile: %v", out.Annotations[v1.AnnotationInstrumentation])
	}
	for _, e := range out.Spec.Containers[0].Env {
		if e.Name == "OTEL_EXPORTER_OTLP_ENDPOINT" && e.Value != "http://debug:4318" {
			t.Fatalf("endpoint %s", e.Value)
		}
	}
}

func TestWebhookRecordsSkipWithoutProfileAndNeverDenies(t *testing.T) {
	h := injector(t)
	pod := optedInPod("true")
	resp := h.Handle(context.Background(), request(t, pod))
	out := patchedPod(t, resp, pod)
	if out.Annotations[v1.AnnotationInstrumentationStatus] != "skipped" || !strings.HasPrefix(out.Annotations[v1.AnnotationInstrumentationReason], instrument.CodeNoProfile) {
		t.Fatalf("annotations: %v", out.Annotations)
	}
	if len(out.Spec.InitContainers) != 0 {
		t.Fatal("skipped pod was changed")
	}
	// Not opted in: untouched.
	plain := optedInPod("")
	resp = h.Handle(context.Background(), request(t, plain))
	if !resp.Allowed || len(resp.Patches) != 0 {
		t.Fatalf("not opted in: %+v", resp)
	}
	// Garbage: an error response, which failurePolicy Ignore turns into "allowed".
	resp = h.Handle(context.Background(), admission.Request{AdmissionRequest: admissionreq.AdmissionRequest{Object: runtime.RawExtension{Raw: []byte("{")}}})
	if resp.Allowed {
		t.Fatal("garbage should be an error response")
	}
}

func TestWebhookCanaryIsOnePodPerRevision(t *testing.T) {
	ctrl := true
	existing := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "orders-abc12-x", Namespace: "shop",
		Labels:          map[string]string{v1.LabelInstrumented: "java", v1.LabelInstrumentJava: "canary"},
		Annotations:     map[string]string{v1.AnnotationInstrumentationRevision: "abc12"},
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "orders-abc12", UID: "rs-1", Controller: &ctrl}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	h := injector(t, defaultProfile(), existing)
	pod := optedInPod("canary")
	out := patchedPod(t, h.Handle(context.Background(), request(t, pod)), pod)
	if out.Annotations[v1.AnnotationInstrumentationStatus] != "skipped" || !strings.HasPrefix(out.Annotations[v1.AnnotationInstrumentationReason], instrument.CodeCanaryPresent) {
		t.Fatalf("second canary: %v", out.Annotations)
	}
	// A new revision gets its own canary.
	pod = optedInPod("canary")
	pod.Labels["pod-template-hash"] = "def34"
	pod.OwnerReferences[0].Name, pod.OwnerReferences[0].UID = "orders-def34", "rs-2"
	out = patchedPod(t, h.Handle(context.Background(), request(t, pod)), pod)
	if out.Annotations[v1.AnnotationInstrumentationStatus] != "injected" || out.Annotations[v1.AnnotationInstrumentationMode] != "canary" {
		t.Fatalf("new revision canary: %v", out.Annotations)
	}
}

func TestWebhookSkipsWhenAnotherInjectorSelectsThePod(t *testing.T) {
	ignore := admissionv1.Ignore
	own := &admissionv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "collectorctrl-operator-java"}, Webhooks: []admissionv1.MutatingWebhook{{
		Name: "java.instrumentation.collectorctrl.io", FailurePolicy: &ignore,
		Rules: []admissionv1.RuleWithOperations{{Operations: []admissionv1.OperationType{admissionv1.Create}, Rule: admissionv1.Rule{Resources: []string{"pods"}}}}}}}
	dynatrace := &admissionv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "dynatrace-webhook"}, Webhooks: []admissionv1.MutatingWebhook{{
		Name:  "webhook.pod.dynatrace.com",
		Rules: []admissionv1.RuleWithOperations{{Operations: []admissionv1.OperationType{admissionv1.Create}, Rule: admissionv1.Rule{Resources: []string{"pods"}}}}}}}
	h := injector(t, defaultProfile(), own, dynatrace)
	pod := optedInPod("true")
	out := patchedPod(t, h.Handle(context.Background(), request(t, pod)), pod)
	if !strings.HasPrefix(out.Annotations[v1.AnnotationInstrumentationReason], instrument.CodeInjectorPresent) || !strings.Contains(out.Annotations[v1.AnnotationInstrumentationReason], "dynatrace-webhook") {
		t.Fatalf("reason: %v", out.Annotations[v1.AnnotationInstrumentationReason])
	}
	// With only our own webhook present, injection proceeds.
	h = injector(t, defaultProfile(), own)
	pod = optedInPod("true")
	out = patchedPod(t, h.Handle(context.Background(), request(t, pod)), pod)
	if out.Annotations[v1.AnnotationInstrumentationStatus] != "injected" {
		t.Fatalf("own webhook counted as foreign: %v", out.Annotations)
	}
}

func TestGenerateCertificatesAndPublishCABundle(t *testing.T) {
	dir := t.TempDir()
	names := ServiceDNSNames("collectorctrl-operator-webhook", "collectorctrl-operator")
	ca, renewAt, err := Certificates(dir, names, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(renewAt); left < 15*time.Hour || left > 16*time.Hour {
		t.Fatalf("renewed in %s, want two thirds of the validity", left)
	}
	// A restarted container uses the same certificate, another pod its own.
	if again, _, err := Certificates(dir, names, 24*time.Hour); err != nil || !bytes.Equal(again, ca) {
		t.Fatalf("certificate replaced on restart: %v", err)
	}
	if other, _, err := Certificates(t.TempDir(), names, 24*time.Hour); err != nil || bytes.Equal(other, ca) {
		t.Fatalf("two pods share a CA: %v", err)
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		t.Fatal("CA bundle is not PEM")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "collectorctrl-operator-webhook.collectorctrl-operator.svc", Roots: pool}); err != nil {
		t.Fatalf("serving certificate does not verify for the service name: %v", err)
	}

	cfg := &admissionv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "collectorctrl-operator-java"},
		Webhooks: []admissionv1.MutatingWebhook{{Name: "java.instrumentation.collectorctrl.io"}}}
	c := fake.NewClientBuilder().WithScheme(scheme()).WithObjects(cfg).Build()
	p := &CABundlePublisher{Client: c, Name: cfg.Name, CABundle: ca}
	changed, err := p.Publish(context.Background())
	if err != nil || !changed {
		t.Fatalf("publish: %v %v", changed, err)
	}
	changed, err = p.Publish(context.Background())
	if err != nil || changed {
		t.Fatalf("second publish should be a no-op: %v %v", changed, err)
	}
	got := &admissionv1.MutatingWebhookConfiguration{}
	_ = c.Get(context.Background(), client.ObjectKey{Name: cfg.Name}, got)
	if string(got.Webhooks[0].ClientConfig.CABundle) != string(ca) {
		t.Fatal("CA bundle not written")
	}
	p.Name = "missing"
	if _, err := p.Publish(context.Background()); err == nil {
		t.Fatal("missing configuration should error (and be retried)")
	}
}

func TestWebhookReinvocationIsANoOp(t *testing.T) {
	h := injector(t, defaultProfile())
	pod := optedInPod("true")
	first := h.Handle(context.Background(), request(t, pod))
	if !first.Allowed || len(first.Patches) == 0 {
		t.Fatalf("first call: %+v", first)
	}
	// Build the pod as the API server would hold it after the first mutation.
	mutated := pod.DeepCopy()
	mutated.Labels[v1.LabelInstrumented] = "java"
	mutated.Annotations = map[string]string{v1.AnnotationInstrumentationStatus: "injected", v1.AnnotationInstrumentation: "collectorctrl-operator/default"}
	mutated.Spec.InitContainers = []corev1.Container{{Name: instrument.InitContainerName}}
	mutated.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Value: "-javaagent:" + instrument.AgentJar}}
	second := h.Handle(context.Background(), request(t, mutated))
	if !second.Allowed || len(second.Patches) != 0 {
		t.Fatalf("re-invocation must not patch: %+v", second)
	}
}

// "kubectl annotate deployment/orders collectorctrl.io/language=java" (what the
// console suggests) must be enough for the webhook, not only for the report.
func TestWebhookReadsTheLanguageFromTheWorkload(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}
	unknown := func() *corev1.Pod {
		pod := optedInPod("true")
		pod.Spec.Containers = []corev1.Container{{Name: "app", Image: "acme/orders:1"}, {Name: "worker", Image: "acme/worker:1"}}
		return pod
	}
	pod := unknown()
	if out := patchedPod(t, injector(t, defaultProfile(), ns).Handle(context.Background(), request(t, pod)), pod); len(out.Spec.InitContainers) != 0 {
		t.Fatalf("containers of unknown language were instrumented")
	}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "shop", Annotations: map[string]string{"collectorctrl.io/language": "app=java"}}}
	pod = unknown()
	if out := patchedPod(t, injector(t, defaultProfile(), ns, dep).Handle(context.Background(), request(t, pod)), pod); len(out.Spec.InitContainers) != 1 {
		t.Fatalf("the workload's language annotation was not used: %v", out.Annotations)
	}
}

func reason(t *testing.T, resp admission.Response, pod *corev1.Pod) string {
	t.Helper()
	return patchedPod(t, resp, pod).Annotations[v1.AnnotationInstrumentationReason]
}

// SECU-1: anyone who reaches the webhook can send a review that names any
// namespace. The answer must not contain what is in its ConfigMaps.
func TestAdmissionResponseHoldsNoConfigMapValue(t *testing.T) {
	victim := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "victim", Namespace: "shop"}, Data: map[string]string{"db_url": "postgres://svc:S3cr3tPw@db"}}
	h := injector(t, defaultProfile(), victim)
	for _, name := range []string{"JAVA_TOOL_OPTIONS", "OTEL_RESOURCE_ATTRIBUTES", "CORECLR_PROFILER"} {
		pod := optedInPod("true")
		pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "CORECLR_ENABLE_PROFILING", Value: "1"}, {Name: name, ValueFrom: &corev1.EnvVarSource{
			ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "victim"}, Key: "db_url"}}}}
		raw, err := json.Marshal(h.Handle(context.Background(), request(t, pod)))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "S3cr3tPw") {
			t.Errorf("%s: the response holds the ConfigMap value: %s", name, raw)
		}
	}
}

// SECU-1: nor may it differ with the value, or a made-up review can test
// guesses: here thousands in the container name, compared as attribute keys.
func TestAdmissionResponseDoesNotConfirmGuesses(t *testing.T) {
	answer := func(value string) string {
		h := injector(t, defaultProfile(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "shop"}, Data: map[string]string{"password": value}})
		pod := optedInPod("true")
		pod.Spec.Containers[0].Name = "x,guess-1=1,guess-2=1"
		pod.Spec.Containers[0].Env = []corev1.EnvVar{
			{Name: "X", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "db"}, Key: "password"}}},
			{Name: "OTEL_RESOURCE_ATTRIBUTES", Value: "$(X)=1"},
		}
		resp := h.Handle(context.Background(), request(t, pod))
		if got := reason(t, resp, pod); !strings.HasPrefix(got, "OpenTelemetry Java agent added") {
			t.Fatalf("reason: %s", got)
		}
		// The order of the patch operations is random.
		ops := make([]string, 0, len(resp.Patches))
		for _, op := range resp.Patches {
			ops = append(ops, op.Json())
		}
		sort.Strings(ops)
		return strings.Join(ops, "\n")
	}
	if hit, miss := answer("guess-1"), answer("other"); hit != miss {
		t.Errorf("the response tells the values apart:\n%s\n%s", hit, miss)
	}
}

// SECU-1: flags of an image that only the profile's credentials can read stay
// out of the answer.
func TestPrivateImageFlagsStayOutOfTheResponse(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "robot" || p != "s3cret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="acme"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.Contains(r.URL.Path, "/manifests/") {
			_, _ = w.Write([]byte(`{"config":{"digest":"sha256:cfg"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"config":{"Env":["JAVA_TOOL_OPTIONS=-Dkey=S3cr3tFlag"]}}`))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	profile := defaultProfile()
	profile.Spec.Registry = v1.RegistrySpec{ReadImageConfig: true, CredentialsSecret: "pull"}
	h := injector(t, profile, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pull", Namespace: profile.Namespace}, Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"` + host + `":{"username":"robot","password":"s3cret"}}}`)}})
	h.Registry = registry.NewReader()
	h.Registry.HTTP = srv.Client()
	pod := optedInPod("true")
	pod.Spec.Containers[0].Image = host + "/acme/orders:1"
	resp := h.Handle(context.Background(), request(t, pod))
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "S3cr3tFlag") {
		t.Errorf("the response holds the image's flag: %s", raw)
	}
	// The reason also shows that the image was read: without the credentials
	// the code is image_env_unreadable.
	if got := reason(t, resp, pod); !strings.HasPrefix(got, instrument.CodeLauncherUnreadable) {
		t.Errorf("reason: %s", got)
	}
}

// LIVE-9: a ConfigMap created right before the workload is not in the cache yet.
func TestConfigMapMissingInTheCacheIsReadFromTheAPI(t *testing.T) {
	h := injector(t, defaultProfile(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "jvm", Namespace: "shop"}})
	h.Client = fake.NewClientBuilder().WithScheme(scheme()).Build()
	pod := optedInPod("true")
	pod.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "jvm"}}}}
	if got := reason(t, h.Handle(context.Background(), request(t, pod)), pod); !strings.HasPrefix(got, "OpenTelemetry Java agent added") {
		t.Fatalf("reason: %s", got)
	}
}

// V1-27: when webhook configurations cannot be listed, the last good list
// counts; without one a pod that asks another injector is left alone.
func TestInjectorListFailure(t *testing.T) {
	otel := &admissionv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "opentelemetry-operator"}, Webhooks: []admissionv1.MutatingWebhook{{
		Name:  "mpod.kb.io",
		Rules: []admissionv1.RuleWithOperations{{Operations: []admissionv1.OperationType{admissionv1.Create}, Rule: admissionv1.Rule{Resources: []string{"pods"}}}}}}}
	fail := false
	c := fake.NewClientBuilder().WithScheme(scheme()).WithObjects(defaultProfile(), otel, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}).
		WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*admissionv1.MutatingWebhookConfigurationList); ok && fail {
				return errors.New("the server is currently unable to handle the request")
			}
			return c.List(ctx, list, opts...)
		}}).Build()
	newInjector := func() *PodInjector {
		return &PodInjector{Client: c, APIReader: c, OperatorNamespace: "collectorctrl-operator", OwnWebhookName: "collectorctrl-operator-java", Decoder: admission.NewDecoder(scheme())}
	}
	both := func() *corev1.Pod {
		pod := optedInPod("true")
		pod.Annotations = map[string]string{"instrumentation.opentelemetry.io/inject-java": "true"}
		return pod
	}
	ask := func(h *PodInjector, pod *corev1.Pod) string {
		return reason(t, h.Handle(context.Background(), request(t, pod)), pod)
	}

	h := newInjector()
	if got := ask(h, both()); !strings.HasPrefix(got, instrument.CodeInjectorPresent) {
		t.Fatalf("list works: %s", got)
	}
	fail = true
	h.hooksAt = h.hooksAt.Add(-2 * cacheTTL)
	if got := ask(h, both()); !strings.HasPrefix(got, instrument.CodeInjectorPresent) {
		t.Errorf("last good list not used: %s", got)
	}
	h = newInjector()
	if got := ask(h, both()); !strings.HasPrefix(got, instrument.CodeInjectorsUnknown) {
		t.Errorf("no list, pod asks another injector: %s", got)
	}
	if got := ask(h, optedInPod("true")); !strings.Contains(got, instrument.NoteInjectorsNotChecked) || !strings.HasPrefix(got, "OpenTelemetry Java agent added") {
		t.Errorf("no list, no other request: %s", got)
	}
}

// RELI-8: the answer comes before the API server gives up, says why there is
// no agent, and the next pod gets the image's flags.
func TestSlowRegistrySkipsInTimeAndServesTheNextPod(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		if strings.Contains(r.URL.Path, "/manifests/") {
			_, _ = w.Write([]byte(`{"config":{"digest":"sha256:cfg"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"config":{"Env":["JAVA_TOOL_OPTIONS=-Xmx6g"]}}`))
	}))
	defer srv.Close()
	profile := defaultProfile()
	profile.Spec.Registry.ReadImageConfig = true
	h := injector(t, profile)
	h.Registry = registry.NewReader()
	h.Registry.HTTP = srv.Client()
	newPod := func() *corev1.Pod {
		pod := optedInPod("true")
		pod.Spec.Containers[0].Image = strings.TrimPrefix(srv.URL, "https://") + "/acme/orders:1"
		return pod
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	pod := newPod()
	got := reason(t, h.Handle(ctx, request(t, pod)), pod)
	if d := time.Since(start); d > 4500*time.Millisecond {
		t.Errorf("answered after %s", d)
	}
	if !strings.HasPrefix(got, instrument.CodeImageEnvUnreadable) {
		t.Errorf("slow registry: %s", got)
	}
	close(release)
	pod = newPod()
	out := patchedPod(t, h.Handle(context.Background(), request(t, pod)), pod)
	for _, e := range out.Spec.Containers[0].Env {
		if e.Name == "JAVA_TOOL_OPTIONS" && e.Value == "-Xmx6g -javaagent:"+instrument.AgentJar {
			return
		}
	}
	t.Fatalf("the image's flags are lost: %+v", out.Spec.Containers[0].Env)
}

func bundleOf(t *testing.T, c client.Client) []byte {
	t.Helper()
	got := &admissionv1.MutatingWebhookConfiguration{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: "hook"}, got); err != nil {
		t.Fatal(err)
	}
	return got.Webhooks[0].ClientConfig.CABundle
}

func hookClient() client.Client {
	return fake.NewClientBuilder().WithScheme(scheme()).WithObjects(&admissionv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "hook"}, Webhooks: []admissionv1.MutatingWebhook{{Name: "a"}}}).Build()
}

// Every webhook pod adds its CA, keeps the others and takes its own away.
func TestPodsShareTheCABundle(t *testing.T) {
	c := hookClient()
	names := ServiceDNSNames("svc", "ns")
	var pods []*CABundlePublisher
	var stop []context.CancelFunc
	var done []chan error
	for range 3 {
		ca, _, err := Certificates(t.TempDir(), names, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		p := &CABundlePublisher{Client: c, Name: "hook", CABundle: ca, Interval: 20 * time.Millisecond, Settle: time.Millisecond}
		if p.Ready(nil) == nil {
			t.Fatal("ready before the CA is published")
		}
		ctx, cancel := context.WithCancel(context.Background())
		ch := make(chan error, 1)
		go func() { ch <- p.Start(ctx) }()
		pods, stop, done = append(pods, p), append(stop, cancel), append(done, ch)
	}
	holds := func(want ...int) func() bool {
		return func() bool {
			b := bundleOf(t, c)
			n := 0
			for i, p := range pods {
				if slices.Contains(want, i) != bytes.Contains(b, p.CABundle) {
					return false
				}
				n++
			}
			return n == len(pods)
		}
	}
	eventually(t, "three CAs", func() bool { return holds(0, 1, 2)() && pods[0].Ready(nil) == nil && pods[2].Ready(nil) == nil })
	stop[1]()
	<-done[1]
	eventually(t, "the CA of the stopped pod is gone", holds(0, 2))
	stop[0]()
	stop[2]()
	<-done[0]
	<-done[2]
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("not reached: %s", what)
}

// While a certificate is renewed, whatever is served must be trusted.
func TestRenewalNeverServesAnUntrustedCertificate(t *testing.T) {
	c, dir, names := hookClient(), t.TempDir(), ServiceDNSNames("svc", "ns")
	ca, _, err := Certificates(dir, names, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	p := &CABundlePublisher{Client: c, Name: "hook", CABundle: ca, Dir: dir, DNSNames: names, Validity: time.Hour, RenewAt: time.Now().Add(-time.Second)}
	if _, err := p.Publish(context.Background()); err != nil {
		t.Fatal(err)
	}
	trusted := func() {
		t.Helper()
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile))
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(bundleOf(t, c))
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "svc.ns.svc", Roots: pool}); err != nil {
			t.Fatal(err)
		}
	}
	steps := 0
	if err := p.renew(context.Background(), func() bool { steps++; trusted(); return true }); err != nil {
		t.Fatal(err)
	}
	trusted()
	if b := bundleOf(t, c); steps < 2 || bytes.Contains(b, ca) || !bytes.Equal(b, p.CABundle) || time.Until(p.RenewAt) < 30*time.Minute {
		t.Fatalf("not renewed: steps=%d, next %s", steps, p.RenewAt)
	}
}

func TestMergeCAsDropsWhatIsOfNoUse(t *testing.T) {
	names := ServiceDNSNames("svc", "ns")
	mk := func(validity time.Duration) []byte {
		c, err := newCertificates(names, validity)
		if err != nil {
			t.Fatal(err)
		}
		return c.ca
	}
	now, own, expired := time.Now(), mk(time.Hour), mk(-time.Minute)
	got := mergeCAs(append([]byte("garbage\n"), expired...), own, nil, now)
	if !bytes.Equal(got, own) {
		t.Fatalf("%s", got)
	}
	bundle := own
	for range maxCAs + 5 {
		bundle = mergeCAs(bundle, mk(time.Hour), nil, now)
	}
	if n := bytes.Count(bundle, []byte("BEGIN")); n != maxCAs {
		t.Fatalf("%d entries", n)
	}
	if again := mergeCAs(bundle, own, nil, now); !bytes.Contains(again, own) || bytes.Count(again, []byte("BEGIN")) != maxCAs {
		t.Fatal("the pod's own CA must survive the limit")
	}
}

// Another webhook pod admitted the canary and this one's cache lags behind.
func TestCanaryAdmittedByAnotherPodIsSeen(t *testing.T) {
	h := injector(t, defaultProfile())
	canary := optedInPod("canary")
	first := h.Handle(context.Background(), request(t, canary))
	if len(first.Patches) == 0 {
		t.Fatal("no canary")
	}
	taken := optedInPod("canary")
	taken.Name = "other"
	taken.Labels[v1.LabelInstrumented] = "java"
	w := instrument.OwnerOf(taken)
	taken.Annotations = map[string]string{v1.AnnotationInstrumentationRevision: w.Revision}
	live := fake.NewClientBuilder().WithScheme(scheme()).WithObjects(taken).Build()
	if h.canaryTaken(context.Background(), taken.Namespace, w) {
		t.Fatal("taken already")
	}
	h.APIReader = live
	if !h.canaryTaken(context.Background(), taken.Namespace, w) {
		t.Fatal("the canary the API server knows was not seen")
	}
}
