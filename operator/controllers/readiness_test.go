// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package controllers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/collectorctrl/collectorctrl/internal/instrument"
	"github.com/collectorctrl/collectorctrl/internal/readiness"
	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
	"github.com/collectorctrl/collectorctrl/pkg/opamp"
)

func readinessFixture(t *testing.T, withWebhooks bool, objects ...client.Object) *ClusterObserver {
	t.Helper()
	s := runtime.NewScheme()
	_ = appsv1.AddToScheme(s)
	_ = corev1.AddToScheme(s)
	_ = v1.AddToScheme(s)
	if withWebhooks {
		_ = admissionv1.AddToScheme(s)
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
	r := &CollectorMonitorReconciler{Client: c, Scheme: s, ClusterID: "cluster-1"}
	return &ClusterObserver{Monitors: r, ClusterName: "prod-eu", APIReader: c, ReadinessExclude: DefaultReadinessExclusions}
}

func appDeployment(ns, name string, c corev1.Container) *appsv1.Deployment {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name),
		Labels: map[string]string{"app.kubernetes.io/instance": "shop"}}}
	d.Spec.Template.Labels = map[string]string{"app": name}
	d.Spec.Template.Spec.Containers = []corev1.Container{c}
	return d
}

func TestReadinessReport(t *testing.T) {
	ctrl := true
	orders := appDeployment("shop", "orders", corev1.Container{Name: "app", Image: "acme/orders:2", Command: []string{"java", "-jar", "app.jar"}})
	orders.Spec.Template.Annotations = map[string]string{"instrumentation.opentelemetry.io/inject-java": "true"}
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "orders-7d", Namespace: "shop", UID: "rs-orders",
		OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "orders", UID: orders.UID, Controller: &ctrl}}}}
	oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "orders-7d-old", Namespace: "shop", CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour)),
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "orders-7d", UID: rs.UID, Controller: &ctrl}}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	newPod := oldPod.DeepCopy()
	newPod.Name, newPod.CreationTimestamp = "orders-7d-new", metav1.NewTime(time.Now())
	newPod.Spec.InitContainers = []corev1.Container{{Name: "opentelemetry-auto-instrumentation-java"}}
	newPod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Value: " -javaagent:/otel-auto-instrumentation-java/javaagent.jar"}}

	web := appDeployment("shop", "web", corev1.Container{Name: "app", Image: "node:20", Command: []string{"node", "server.js"},
		EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "web-env"}}}}})
	webEnv := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "web-env", Namespace: "shop"}, Data: map[string]string{"NODE_OPTIONS": "--max-old-space-size=512"}}
	collector := appDeployment("shop", "gateway", corev1.Container{Name: "otel", Image: "otel/opentelemetry-collector-contrib:0.112.0"})
	system := appDeployment("kube-system", "coredns", corev1.Container{Name: "coredns", Image: "registry.k8s.io/coredns/coredns:v1.11.1"})
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop", Labels: map[string]string{"kubernetes.io/metadata.name": "shop"}}}
	hook := &admissionv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "opentelemetry-operator-mutation"}, Webhooks: []admissionv1.MutatingWebhook{{
		Name: "mpod.kb.io", SideEffects: nil, AdmissionReviewVersions: []string{"v1"},
		Rules: []admissionv1.RuleWithOperations{{Operations: []admissionv1.OperationType{admissionv1.Create}, Rule: admissionv1.Rule{Resources: []string{"pods"}}}},
	}}}

	o := readinessFixture(t, true, orders, rs, oldPod, newPod, web, webEnv, collector, system, ns, hook)
	rep, err := o.Readiness(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !rep.InjectorsChecked || len(rep.Injectors) != 1 || rep.RegistryChecked || rep.ClusterName != "prod-eu" {
		t.Fatalf("header %+v", rep)
	}
	if len(rep.Workloads) != 2 {
		t.Fatalf("want orders and web only (collector and kube-system skipped), got %+v", rep.Workloads)
	}
	o1, w1 := rep.Workloads[0], rep.Workloads[1]
	if o1.Name != "orders" || o1.Verdict != readiness.VerdictInstrumented || o1.Pod != "orders-7d-new" || o1.Stack != "shop" {
		t.Errorf("orders %+v", o1)
	}
	if w1.Name != "web" || w1.Verdict != readiness.VerdictReady || w1.Pod != "" {
		t.Errorf("web %+v", w1)
	}
	if rep.Summary[readiness.VerdictInstrumented] != 1 || rep.Summary[readiness.VerdictReady] != 1 {
		t.Errorf("summary %v", rep.Summary)
	}
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), "max-old-space") {
		t.Errorf("launcher value leaked: %s", raw)
	}
}

func TestReadinessWithoutWebhookAccess(t *testing.T) {
	app := appDeployment("shop", "web", corev1.Container{Name: "app", Image: "node:20", Command: []string{"node", "server.js"}})
	o := readinessFixture(t, false, app)
	rep, err := o.Readiness(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.InjectorsChecked || len(rep.Workloads) != 1 {
		t.Fatalf("got %+v", rep)
	}
	found := false
	for _, f := range rep.Workloads[0].Containers[0].Findings {
		found = found || f.Code == readiness.CodeInjectorsNotChecked
	}
	if !found {
		t.Errorf("reasons %v", rep.Workloads[0].Containers[0].Reasons)
	}
}

func TestReadinessReportsInstrumentationState(t *testing.T) {
	ctrl := true
	optIn := func(name, mode string) *appsv1.Deployment {
		d := appDeployment("shop", name, corev1.Container{Name: "app", Image: "acme/" + name + ":1", Command: []string{"java", "-jar", "app.jar"}})
		d.Spec.Template.Labels[v1.LabelInstrumentJava] = mode
		return d
	}
	podOf := func(d *appsv1.Deployment, name string, instrumented bool, ann map[string]string) []client.Object {
		rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: d.Name + "-abc12", Namespace: "shop", UID: types.UID("rs-" + d.Name),
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: d.Name, UID: d.UID, Controller: &ctrl}}}}
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop", Labels: map[string]string{"pod-template-hash": "abc12"}, Annotations: ann,
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: &ctrl}}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		p.Labels[v1.LabelInstrumentJava] = d.Spec.Template.Labels[v1.LabelInstrumentJava] // as Kubernetes copies template labels
		if instrumented {
			p.Labels[v1.LabelInstrumented] = "java"
			p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Value: "-javaagent:/collectorctrl/java/opentelemetry-javaagent.jar"}}
		}
		return []client.Object{rs, p}
	}
	rolled := optIn("orders", "true")
	canary := optIn("payments", "canary")
	skipped := optIn("legacy", "true")
	pending := optIn("fresh", "true")
	reverted := optIn("flaky", "canary")
	plain := appDeployment("shop", "web", corev1.Container{Name: "app", Image: "node:20", Command: []string{"node", "s.js"}})
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator"},
		Spec:   v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}},
		Status: v1.InstrumentationStatus{Workloads: []v1.InstrumentedWorkload{{Namespace: "shop", Kind: "Deployment", Name: "flaky", Revision: "abc12", Mode: "canary", State: v1.WorkloadStateReverted, Reason: "canary pod flaky-abc12-q restarted 3 times with the agent"}}}}
	objects := []client.Object{rolled, canary, skipped, pending, reverted, plain, profile}
	objects = append(objects, podOf(rolled, "orders-abc12-a", true, map[string]string{v1.AnnotationInstrumentation: "collectorctrl-operator/default", v1.AnnotationInstrumentationMode: "all"})...)
	objects = append(objects, podOf(canary, "payments-abc12-a", true, map[string]string{v1.AnnotationInstrumentation: "collectorctrl-operator/default", v1.AnnotationInstrumentationMode: "canary"})...)
	objects = append(objects, podOf(skipped, "legacy-abc12-a", false, map[string]string{v1.AnnotationInstrumentationStatus: "skipped", v1.AnnotationInstrumentationReason: "agent_present: container app already loads a datadog java agent"})...)
	objects = append(objects, podOf(reverted, "flaky-abc12-r", false, map[string]string{v1.AnnotationInstrumentationStatus: "skipped", v1.AnnotationInstrumentationReason: "reverted: ..."})...)
	o := readinessFixture(t, false, objects...)
	o.InstrumentationEnabled = true
	rep, err := o.Readiness(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*opamp.InstrumentationState{}
	for _, w := range rep.Workloads {
		byName[w.Name] = w.Instrumentation
	}
	if byName["web"] != nil {
		t.Errorf("web has no opt-in but state %+v", byName["web"])
	}
	check := func(name, state string, pods int, reasonFragment string) {
		st := byName[name]
		if st == nil {
			t.Fatalf("%s: no instrumentation state", name)
		}
		if st.State != state || st.Pods != pods || !strings.Contains(st.Reason, reasonFragment) {
			t.Errorf("%s: %+v", name, st)
		}
	}
	check("orders", "rolled-out", 1, "")
	check("payments", "canary", 1, "")
	check("legacy", "skipped", 0, "agent_present")
	check("fresh", "pending", 0, "")
	check("flaky", "reverted", 0, "restarted 3 times")
	if byName["orders"].Profile != "collectorctrl-operator/default" || byName["orders"].Requested != "all" || byName["payments"].Requested != "canary" {
		t.Errorf("profile/requested: %+v %+v", byName["orders"], byName["payments"])
	}
	// Serialises under the documented key.
	raw, _ := json.Marshal(rep.Workloads[0])
	if !strings.Contains(string(raw), `"instrumentation":{`) {
		t.Errorf("payload: %s", raw)
	}
}

// A report is identified by its content, not by when it was taken.
func TestReadinessSumIgnoresObservedAt(t *testing.T) {
	a := opamp.InstrumentationReadiness{ClusterID: "c", ObservedAt: time.Unix(1, 0), Summary: map[string]int{"ready": 1}}
	b := a
	b.ObservedAt = time.Unix(999, 0)
	if readinessSum(a) != readinessSum(b) {
		t.Fatal("same content must give the same sum")
	}
	b.Summary = map[string]int{"ready": 2}
	if readinessSum(a) == readinessSum(b) {
		t.Fatal("changed content must give a different sum")
	}
}

// rolloutPod describes one running pod of the workload in a rollout test.
type rolloutPod struct {
	name    string
	age     time.Duration
	asked   string // instrument-java label the pod was created with
	agent   bool
	skipped string // reason recorded by the webhook
	env     []corev1.EnvVar
	old     bool // belongs to the previous revision
}

func rolloutReport(t *testing.T, label string, pods ...rolloutPod) opamp.ReadinessWorkload {
	t.Helper()
	return rolloutReportWithEnv(t, label, nil, pods...)
}

// rolloutReportWithEnv also sets variables in the current pod template.
func rolloutReportWithEnv(t *testing.T, label string, env []corev1.EnvVar, pods ...rolloutPod) opamp.ReadinessWorkload {
	t.Helper()
	ctrl := true
	d := appDeployment("shop", "svc", corev1.Container{Name: "app", Image: "acme/svc:1", Command: []string{"java", "-jar", "app.jar"}, Env: env})
	if label != "" {
		d.Spec.Template.Labels[v1.LabelInstrumentJava] = label
	}
	objects := []client.Object{d}
	for _, hash := range []string{"1", "0"} {
		objects = append(objects, &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "svc-" + hash, Namespace: "shop", UID: types.UID("rs-" + hash),
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "svc", UID: d.UID, Controller: &ctrl}}}})
	}
	for _, s := range pods {
		hash := "1"
		if s.old {
			hash = "0"
		}
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: s.name, Namespace: "shop", CreationTimestamp: metav1.NewTime(time.Now().Add(-s.age)),
			Labels: map[string]string{"app": "svc", "pod-template-hash": hash}, Annotations: map[string]string{},
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "svc-" + hash, UID: types.UID("rs-" + hash), Controller: &ctrl}}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Env: s.env}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		if s.asked != "" {
			p.Labels[v1.LabelInstrumentJava] = s.asked
		}
		if s.agent {
			p.Labels[v1.LabelInstrumented] = "java"
			p.Annotations[v1.AnnotationInstrumentationMode] = instrument.ModeOf(p.Labels)
			p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Value: "-javaagent:" + instrument.AgentJar}}
		}
		if s.skipped != "" {
			p.Annotations[v1.AnnotationInstrumentationStatus], p.Annotations[v1.AnnotationInstrumentationReason] = "skipped", s.skipped
		}
		objects = append(objects, p)
	}
	o := readinessFixture(t, false, objects...)
	o.InstrumentationEnabled = true
	rep, err := o.Readiness(context.Background())
	if err != nil || len(rep.Workloads) != 1 {
		t.Fatalf("%v %+v", err, rep.Workloads)
	}
	checkServerContract(t, opamp.CleanReadiness(rep))
	return rep.Workloads[0]
}

func findingOf(w opamp.ReadinessWorkload, code string) *readiness.Finding {
	for _, c := range w.Containers {
		for i := range c.Findings {
			if c.Findings[i].Code == code {
				return &c.Findings[i]
			}
		}
	}
	return nil
}

// RELI-14, LIVE-12: a canary looks the same whichever pod is the newest.
func TestCanaryIsDescribedByItsOwnPod(t *testing.T) {
	for _, canaryAge := range []time.Duration{time.Hour, time.Second} {
		w := rolloutReport(t, "canary",
			rolloutPod{name: "svc-canary", age: canaryAge, asked: "canary", agent: true},
			rolloutPod{name: "svc-b", age: time.Minute, asked: "canary", skipped: "canary_present: a canary pod of this revision is already instrumented"},
			rolloutPod{name: "svc-c", age: 2 * time.Minute, asked: "canary", skipped: "canary_present: a canary pod of this revision is already instrumented"})
		if w.Pod != "svc-canary" || w.Verdict != readiness.VerdictInstrumented || findingOf(w, readiness.CodeInjectionNotApplied) != nil {
			t.Errorf("canary age %s: pod %s verdict %s findings %+v", canaryAge, w.Pod, w.Verdict, w.Containers[0].Findings)
		}
		if st := w.Instrumentation; st.State != "canary" || st.Pods != 1 || st.RunningPods != 3 || !strings.Contains(st.Reason, "1 of 3") {
			t.Errorf("state %+v", st)
		}
		if f := findingOf(w, readiness.CodePartialCoverage); f == nil || f.Subject != "1/3" || f.Severity != readiness.SeverityInfo {
			t.Errorf("partial coverage finding %+v", f)
		}
	}
}

// LIVE-4, SERV-3: the server reads rolled-out as "all pods carry the agent". The
// verdict stays instrumented, or the server hides the workload's route.
func TestRolledOutOnlyWhenAllPodsCarryTheAgent(t *testing.T) {
	agent := rolloutPod{name: "svc-a", age: time.Hour, asked: "true", agent: true}
	missed := rolloutPod{name: "svc-b", age: time.Minute, asked: "true"}
	w := rolloutReport(t, "true", agent, missed)
	if st := w.Instrumentation; st.State != "pending" || st.Pods != 1 || st.RunningPods != 2 || !strings.Contains(st.Reason, "1 of 2") {
		t.Errorf("missed pod: %+v", st)
	}
	if f := findingOf(w, readiness.CodePartialCoverage); w.Verdict != readiness.VerdictInstrumented || f == nil || f.Severity != readiness.SeverityWarning {
		t.Errorf("missed pod: verdict %s finding %+v", w.Verdict, f)
	}

	skipped := missed
	skipped.skipped = "agent_present: container app already loads a datadog java agent"
	if st := rolloutReport(t, "true", agent, skipped).Instrumentation; st.State != "skipped" ||
		!strings.HasPrefix(st.Reason, "agent_present: 1 of 2") || !strings.Contains(st.Reason, "datadog") {
		t.Errorf("skipped pod: %+v", st)
	}

	// Promotion: the pods of the canary revision only wait for their restart.
	old := rolloutPod{name: "svc-old", age: time.Minute, asked: "canary", skipped: "canary_present: already instrumented"}
	if st := rolloutReport(t, "true", agent, old).Instrumentation; st.State != "pending" {
		t.Errorf("promotion: %+v", st)
	}

	second := agent
	second.name = "svc-b"
	w = rolloutReport(t, "true", agent, second)
	if st := w.Instrumentation; st.State != "rolled-out" || st.Pods != 2 || st.RunningPods != 2 || st.Reason != "" || w.Verdict != readiness.VerdictInstrumented {
		t.Errorf("complete: %+v verdict %s", st, w.Verdict)
	}
}

// LIVE-13: pods that keep the agent after the opt-out are not a finished rollout.
func TestOptOutWithRemainingAgentIsNotRolledOut(t *testing.T) {
	st := rolloutReport(t, "", rolloutPod{name: "svc-a", age: time.Hour, asked: "true", agent: true}, rolloutPod{name: "svc-b", age: time.Minute}).Instrumentation
	if st == nil || st.State != "skipped" || st.Requested != "" || st.Pods != 1 || !strings.HasPrefix(st.Reason, "removing: ") || !strings.Contains(st.Reason, "1 of 2") {
		t.Errorf("got %+v", st)
	}
}

func TestConflictInPodWithoutOurAgentStaysVisible(t *testing.T) {
	both := []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Value: "-javaagent:/dd/dd-java-agent.jar -javaagent:/newrelic/newrelic.jar"}}
	w := rolloutReport(t, "canary", rolloutPod{name: "svc-a", age: time.Second, asked: "canary", agent: true}, rolloutPod{name: "svc-b", age: time.Hour, asked: "canary", env: both})
	if w.Pod != "svc-b" || w.Verdict != readiness.VerdictConflict {
		t.Errorf("pod %s verdict %s", w.Pod, w.Verdict)
	}
}

// A workload that moves to another vendor never runs two agents in one pod,
// although a pod of the old revision still carries ours.
func TestSwitchToAnotherVendorIsNoConflict(t *testing.T) {
	datadog := []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Value: "-javaagent:/dd/dd-java-agent.jar"}}
	old := rolloutPod{name: "svc-old", age: time.Hour, asked: "true", agent: true, old: true}
	for name, tc := range map[string]struct {
		label    string
		template []corev1.EnvVar
		skipped  string
	}{
		"label still set":     {"true", datadog, "agent_present: container app already loads a datadog java agent"},
		"opted out":           {"", datadog, ""},
		"injected by webhook": {"", nil, ""},
	} {
		w := rolloutReportWithEnv(t, tc.label, tc.template, old,
			rolloutPod{name: "svc-new", age: time.Minute, asked: tc.label, env: datadog, skipped: tc.skipped})
		if w.Pod != "svc-new" || w.Verdict != readiness.VerdictInstrumented || findingOf(w, readiness.CodeMultipleVendors) != nil {
			t.Errorf("%s: pod %s verdict %s findings %+v", name, w.Pod, w.Verdict, w.Containers[0].Findings)
		}
		if st := w.Instrumentation; st.State != "skipped" || st.Pods != 1 || !strings.Contains(st.Reason, "1 of 2") {
			t.Errorf("%s: state %+v", name, st)
		}
	}

	// Two agents that really share a process are still reported.
	w := rolloutReportWithEnv(t, "true", datadog, rolloutPod{name: "svc-a", age: time.Hour, asked: "true", agent: true},
		rolloutPod{name: "svc-b", age: time.Minute, asked: "true", env: datadog})
	if w.Pod != "svc-a" || w.Verdict != readiness.VerdictConflict {
		t.Errorf("same revision: pod %s verdict %s", w.Pod, w.Verdict)
	}
	// An old pod with our agent is described while nothing else is loaded.
	w = rolloutReport(t, "true", old, rolloutPod{name: "svc-new", age: time.Minute, asked: "true"})
	if w.Pod != "svc-old" || w.Verdict != readiness.VerdictInstrumented {
		t.Errorf("no other agent: pod %s verdict %s", w.Pod, w.Verdict)
	}
}

func TestReportSaysWhenTheNextRestartChangesTheProfile(t *testing.T) {
	const now, next = "collectorctrl-operator/default", "shop/team"
	st := func(state, reason string) *opamp.InstrumentationState {
		return &opamp.InstrumentationState{Requested: "all", State: state, Pods: 1, Profile: now, Reason: reason}
	}
	for name, c := range map[string]struct {
		st   *opamp.InstrumentationState
		next string
		want string
	}{
		"rolled out": {st("rolled-out", ""), next, "pods that restart get the profile shop/team instead of collectorctrl-operator/default"},
		"canary":     {st("canary", "1 of 3 running pods carry the agent"), next, "1 of 3 running pods carry the agent; pods that restart get the profile shop/team instead of collectorctrl-operator/default"},
		"same":       {st("rolled-out", ""), now, ""},
		"reverted":   {st("reverted", "x"), next, "x"},
	} {
		noteNextProfile(c.st, c.next)
		if c.st.Reason != c.want {
			t.Errorf("%s: %q", name, c.st.Reason)
		}
	}
	noteNextProfile(nil, next)
}

func TestReportExplainsPodsWithoutANote(t *testing.T) {
	since := metav1.NewTime(time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC))
	hook := func(exclude string) *readiness.Injector {
		return readiness.OwnInjector(readiness.ClassifyWebhooks([]admissionv1.MutatingWebhookConfiguration{{
			ObjectMeta: metav1.ObjectMeta{Name: "x-java", CreationTimestamp: since},
			Webhooks: []admissionv1.MutatingWebhook{{Name: "java.instrumentation.collectorctrl.io",
				Rules:             []admissionv1.RuleWithOperations{{Operations: []admissionv1.OperationType{admissionv1.Create}, Rule: admissionv1.Rule{Resources: []string{"pods"}}}},
				NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpNotIn, Values: []string{exclude}}}}}}}}))
	}
	pod := func(created time.Time, annotations map[string]string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(created), Annotations: annotations, Labels: map[string]string{v1.LabelInstrumentJava: "true"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	}
	before, after := since.Add(-time.Hour), since.Add(time.Hour)
	for name, c := range map[string]struct {
		own           *readiness.Injector
		pods          []corev1.Pod
		state, reason string
	}{
		"missed":           {hook("other"), []corev1.Pod{pod(after, nil), pod(before, nil)}, "pending", "missed: 1 of 2"},
		"older than it":    {hook("other"), []corev1.Pod{pod(before, nil)}, "pending", ""},
		"excluded":         {hook("shop"), []corev1.Pod{pod(after, nil)}, "skipped", "namespace_excluded: "},
		"no webhook":       {nil, []corev1.Pod{pod(after, nil)}, "skipped", "webhook_missing: "},
		"nothing runs yet": {hook("other"), nil, "pending", ""},
	} {
		tmpl := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1.LabelInstrumentJava: "true"}}}
		st := instrumentationState(tmpl, c.pods, nil, "shop", "Deployment", "orders")
		noteMissed(st, tmpl.Labels, c.pods, c.own, map[string]string{"kubernetes.io/metadata.name": "shop"})
		if st.State != c.state || !strings.HasPrefix(st.Reason, c.reason) || (c.reason == "" && st.Reason != "") {
			t.Errorf("%s: %s %q", name, st.State, st.Reason)
		}
	}
}
