// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package controllers

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/collectorctrl/collectorctrl/internal/instrument"
	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
	"github.com/collectorctrl/collectorctrl/pkg/opamp"
)

func terminated(reason string, code int32, at *metav1.Time) corev1.ContainerState {
	s := &corev1.ContainerStateTerminated{Reason: reason, ExitCode: code, Message: "password=hunter2"}
	if at != nil {
		s.FinishedAt = *at
	}
	return corev1.ContainerState{Terminated: s}
}

// The revert removes the canary pod, and with it the only trace of why it
// failed, so the status keeps how it ended.
func TestRevertKeepsHowTheCanaryEnded(t *testing.T) {
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator"},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}}}
	canary := instrumentedPod("orders-abc12-c", "canary", 3)
	canary.Status.ContainerStatuses[0].LastTerminationState = terminated("OOMKilled", 137, minutesAgo(1))
	canary.Status.ContainerStatuses = append(canary.Status.ContainerStatuses, corev1.ContainerStatus{Name: "istio-proxy", LastTerminationState: terminated("Error", 1, minutesAgo(0))})
	r, c := profileFixture(t, profile, canary)

	for pass, name := range []string{"the revert", "the next pass, without the pod"} {
		out := reconcileProfile(t, r, c)
		w := out.Status.Workloads[0]
		if w.State != v1.WorkloadStateReverted || w.LastExit == nil || w.LastExit.Container != "app" || w.LastExit.Reason != "OOMKilled" ||
			w.LastExit.ExitCode != 137 || !w.LastExit.FinishedAt.Time.Equal(minutesAgo(1).Time) {
			t.Fatalf("after %s: %+v, exit %+v", name, w, w.LastExit)
		}
		raw, _ := json.Marshal(out.Status)
		if strings.Contains(string(raw), "hunter2") {
			t.Errorf("a termination message can hold anything the application prints: %s", raw)
		}
		if pass == 1 && !podGone(t, c, canary) {
			t.Error("the canary pod is still there")
		}
		version := out.ResourceVersion
		if again := reconcileProfile(t, r, c); pass == 1 && again.ResourceVersion != version {
			t.Error("an unchanged status is written again")
		}
	}
}

// A full rollout replaces its failing pods as well.
func TestRolloutRevertKeepsHowAPodEnded(t *testing.T) {
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator"},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}}}
	crashing := instrumentedPod("orders-abc12-a", "all", 3)
	crashing.Status.ContainerStatuses[0].LastTerminationState = terminated("OOMKilled", 137, minutesAgo(1))
	r, c := profileFixture(t, profile, crashing, instrumentedPod("orders-abc12-b", "all", 0))
	for _, when := range []string{"the revert", "the next pass"} {
		w := reconcileProfile(t, r, c).Status.Workloads[0]
		if w.Mode != "all" || w.State != v1.WorkloadStateReverted || w.LastExit == nil || w.LastExit.Reason != "OOMKilled" || w.LastExit.ExitCode != 137 {
			t.Fatalf("after %s: %+v exit %+v", when, w, w.LastExit)
		}
	}

	// Agent and application fail in different pods: the exit goes with the reason.
	blocked := instrumentedPod("orders-abc12-a", "all", 0)
	blocked.Status.ContainerStatuses = nil
	blocked.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: instrument.InitContainerName, RestartCount: 3, State: terminated("Error", 2, minutesAgo(2))}}
	crashing = instrumentedPod("orders-abc12-b", "all", 3)
	crashing.Status.ContainerStatuses[0].LastTerminationState = terminated("OOMKilled", 137, minutesAgo(1))
	r, c = profileFixture(t, profile.DeepCopy(), blocked, crashing)
	if w := reconcileProfile(t, r, c).Status.Workloads[0]; !strings.Contains(w.Reason, "agent init container") || w.LastExit == nil || w.LastExit.Container != instrument.InitContainerName {
		t.Errorf("%+v exit %+v", w, w.LastExit)
	}
}

func TestLastExit(t *testing.T) {
	pod := func(edit func(*corev1.Pod)) *corev1.Pod {
		p := instrumentedPod("p", "canary", 0)
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: instrument.InitContainerName, State: terminated("Completed", 0, minutesAgo(1))}}
		if edit != nil {
			edit(p)
		}
		return p
	}
	if e := lastExit(pod(nil)); e != nil {
		t.Errorf("a completed init container is no news: %+v", e)
	}
	if e := lastExit(pod(func(p *corev1.Pod) { p.Status.InitContainerStatuses[0].State = terminated("Error", 2, minutesAgo(1)) })); e == nil || e.Container != instrument.InitContainerName || e.ExitCode != 2 {
		t.Errorf("failed init container: %+v", e)
	}
	older := pod(func(p *corev1.Pod) {
		p.Status.ContainerStatuses[0].LastTerminationState = terminated("Error", 1, minutesAgo(9))
	})
	newer := pod(func(p *corev1.Pod) {
		p.Status.ContainerStatuses[0].LastTerminationState = terminated("Completed", 0, minutesAgo(3))
	})
	if e := lastExit(older, newer); e == nil || e.Reason != "Completed" {
		t.Errorf("want the latest exit, got %+v", e)
	}
	// "finishedAt": null does not pass the CRD's schema.
	undated := lastExit(pod(func(p *corev1.Pod) { p.Status.ContainerStatuses[0].LastTerminationState = terminated("Error", 1, nil) }))
	if raw, _ := json.Marshal(undated); undated == nil || strings.Contains(string(raw), "finishedAt") {
		t.Errorf("undated exit: %s", raw)
	}
}

func TestReadinessCarriesTheEvidenceForARollout(t *testing.T) {
	started, ended := metav1.NewTime(time.Date(2026, 12, 31, 10, 4, 0, 0, time.FixedZone("CET", 3600))), metav1.NewTime(time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC))
	owned := func(p *corev1.Pod, name string) *corev1.Pod {
		p.Name, p.OwnerReferences[0].Name, p.OwnerReferences[0].UID = name+"-abc12-x", name+"-abc12", types.UID("rs-"+name)
		return p
	}
	replicaSet := func(d *appsv1.Deployment) *appsv1.ReplicaSet {
		ctrl := true
		return &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: d.Name + "-abc12", Namespace: "shop", UID: types.UID("rs-" + d.Name),
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: d.Name, UID: d.UID, Controller: &ctrl}}}}
	}
	canary := owned(instrumentedPod("", "canary", 1), "orders")
	canary.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Value: "-javaagent:" + instrument.AgentJar}}
	canary.Status.ContainerStatuses[0].LastTerminationState = terminated("Error", 1, &ended)
	canary.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	plain := owned(instrumentedPod("", "canary", 7), "orders")
	plain.Name, plain.Annotations = "orders-abc12-y", nil
	delete(plain.Labels, v1.LabelInstrumented)
	flaky := owned(instrumentedPod("", "canary", 0), "flaky")
	flaky.Annotations = nil
	delete(flaky.Labels, v1.LabelInstrumented)

	java := corev1.Container{Name: "app", Image: "acme/app:1", Command: []string{"java", "-jar", "app.jar"}}
	orders, flakyApp := appDeployment("shop", "orders", java), appDeployment("shop", "flaky", java)
	orders.Spec.Template.Labels[v1.LabelInstrumentJava], flakyApp.Spec.Template.Labels[v1.LabelInstrumentJava] = "canary", "canary"
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator", Generation: 2},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "https://user:hunter2@gw.example:4318/v1?token=hunter2"}},
		Status: v1.InstrumentationStatus{ObservedGeneration: 2, PodsInstrumented: 1,
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "InvalidProfile", Message: "must not have a query", LastTransitionTime: started}},
			Workloads: []v1.InstrumentedWorkload{
				{Namespace: "shop", Kind: "Deployment", Name: "orders", Revision: "abc12", Mode: "canary", State: v1.WorkloadStateCanary, LastTransition: &started},
				{Namespace: "shop", Kind: "Deployment", Name: "flaky", Revision: "abc12", Mode: "canary", State: v1.WorkloadStateReverted, Reason: "restarted", LastTransition: &started,
					LastExit: &v1.ContainerExit{Container: "app", Reason: "OOMKilled", ExitCode: 137, FinishedAt: &ended}},
			}}}
	edited := profile.DeepCopy() // its status is about the version before
	edited.Name, edited.Namespace, edited.Generation, edited.Spec.Exporter = "own", "pay", 3, v1.ExporterSpec{Endpoint: "http://gw:4317", Protocol: "grpc"}
	off := false
	edited.Spec.Canary.AutoRevert, edited.Spec.Rollout.AutoRevert = &off, &off

	o := readinessFixture(t, false, orders, flakyApp, replicaSet(orders), replicaSet(flakyApp), canary, plain, flaky, profile, edited)
	o.InstrumentationEnabled, o.OperatorNamespace = true, "collectorctrl-operator"
	rep, err := o.Readiness(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	checkServerContract(t, opamp.CleanReadiness(rep))
	states := map[string]*opamp.InstrumentationState{}
	for _, w := range rep.Workloads {
		states[w.Name] = w.Instrumentation
	}
	since, exitAt := started.UTC(), ended.UTC()
	if s := states["orders"]; s.State != "canary" || s.Revision != "abc12" || s.Since == nil || *s.Since != since || s.ReadyPods != 1 || s.Restarts != 1 ||
		!reflect.DeepEqual(s.LastExit, &opamp.ContainerExit{Container: "app", Reason: "Error", ExitCode: 1, FinishedAt: &exitAt}) {
		t.Errorf("canary: %+v exit %+v", s, s.LastExit)
	}
	if s := states["flaky"]; s.State != "reverted" || s.Since == nil || *s.Since != since || s.LastExit == nil || s.LastExit.Reason != "OOMKilled" || s.LastExit.ExitCode != 137 {
		t.Errorf("reverted: %+v exit %+v", s, s.LastExit)
	}

	ai := rep.AutoInstrumentation
	if ai == nil || !ai.Enabled || !ai.ProfilesChecked || ai.ProfileCount != 2 || len(ai.Profiles) != 2 {
		t.Fatalf("auto-instrumentation: %+v", ai)
	}
	want := opamp.InstrumentationProfile{Namespace: "collectorctrl-operator", Name: "default", Default: true, Endpoint: "https://gw.example:4318", Protocol: "http/protobuf",
		MaxRestarts: 3, AutoRevert: true, RolloutAutoRevert: true, Pods: 1, Conditions: []opamp.ProfileCondition{{Type: "Ready", Status: "False", Reason: "InvalidProfile", Message: "must not have a query", Since: &since}}}
	if !reflect.DeepEqual(ai.Profiles[0], want) {
		t.Errorf("profile %+v\nwant %+v", ai.Profiles[0], want)
	}
	if p := ai.Profiles[1]; p.Default || p.AutoRevert || p.RolloutAutoRevert || p.Protocol != "grpc" || p.Conditions != nil {
		t.Errorf("edited profile: %+v", p)
	}
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), "hunter2") {
		t.Errorf("a credential leaves the cluster: %s", raw)
	}

	// The same objects with the feature off: the server learns that, and nothing else.
	o.InstrumentationEnabled = false
	if rep, err = o.Readiness(context.Background()); err != nil || !reflect.DeepEqual(rep.AutoInstrumentation, &opamp.AutoInstrumentation{}) {
		t.Errorf("off: %+v %v", rep.AutoInstrumentation, err)
	}
}

func TestReadinessSendsOnlyTheChosenNamespaceLabels(t *testing.T) {
	java := corev1.Container{Name: "app", Image: "acme/app:1", Command: []string{"java"}}
	ns := func(name string, labels map[string]string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	o := readinessFixture(t, false, appDeployment("shop", "orders", java), appDeployment("pay", "ledger", java),
		ns("shop", map[string]string{"team": "storefront", "acme.io/domain": "42", "internal": "x"}), ns("pay", map[string]string{"internal": "x"}), ns("empty", map[string]string{"team": "nobody"}))
	rep, err := o.Readiness(context.Background())
	if err != nil || rep.NamespaceLabels != nil {
		t.Fatalf("nothing is sent by default: %v %v", rep.NamespaceLabels, err)
	}
	o.NamespaceLabels = []string{"team", "acme.io/domain"}
	if rep, err = o.Readiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := map[string]map[string]string{"shop": {"team": "storefront", "acme.io/domain": "42"}}; !reflect.DeepEqual(rep.NamespaceLabels, want) {
		t.Errorf("labels %v, want %v", rep.NamespaceLabels, want)
	}
	checkServerContract(t, opamp.CleanReadiness(rep))
}

func TestNamespaceLabelKeys(t *testing.T) {
	keys, rejected := NamespaceLabelKeys(" team, acme.io/domain,,team,not a key,a/b/c")
	if !reflect.DeepEqual(keys, []string{"team", "acme.io/domain"}) || !reflect.DeepEqual(rejected, []string{"not a key", "a/b/c"}) {
		t.Errorf("keys %q rejected %q", keys, rejected)
	}
	if keys, rejected = NamespaceLabelKeys("a,b,c,d,e,f,g,h,i,j,k"); len(keys) != maxNamespaceLabels || len(rejected) != 1 {
		t.Errorf("keys %q rejected %q", keys, rejected)
	}
	if keys, rejected = NamespaceLabelKeys(""); keys != nil || rejected != nil {
		t.Errorf("empty: %q %q", keys, rejected)
	}
}
