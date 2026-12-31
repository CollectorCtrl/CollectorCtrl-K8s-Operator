// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package controllers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/collectorctrl/collectorctrl/internal/instrument"
	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
)

var testNow = time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)

func minutesAgo(m int) *metav1.Time {
	t := metav1.NewTime(testNow.Add(-time.Duration(m) * time.Minute))
	return &t
}

func instrumentedPod(name, mode string, restarts int32) *corev1.Pod {
	ctrl := true
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop", UID: types.UID("uid-" + name),
		Labels:          map[string]string{v1.LabelInstrumented: "java", v1.LabelInstrumentJava: mode, "pod-template-hash": "abc12"},
		Annotations:     map[string]string{v1.AnnotationInstrumentation: "collectorctrl-operator/default", v1.AnnotationInstrumentationMode: mode, v1.AnnotationInstrumentationRevision: "abc12", v1.AnnotationInstrumentationStatus: "injected"},
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "orders-abc12", UID: "rs-1", Controller: &ctrl}}},
		Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: instrument.InitContainerName}},
			Containers: []corev1.Container{{Name: "app", Image: "acme/orders:1", VolumeMounts: []corev1.VolumeMount{{Name: instrument.VolumeName}}}, {Name: "istio-proxy"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, StartTime: minutesAgo(5), ContainerStatuses: []corev1.ContainerStatus{{Name: "app", RestartCount: restarts}}}}
}

func profileFixture(t *testing.T, objects ...client.Object) (*InstrumentationReconciler, client.Client) {
	t.Helper()
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	_ = appsv1.AddToScheme(s)
	_ = v1.AddToScheme(s)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithStatusSubresource(&v1.Instrumentation{}).Build()
	return &InstrumentationReconciler{Client: c, Now: func() time.Time { return time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC) }}, c
}

func reconcileProfile(t *testing.T, r *InstrumentationReconciler, c client.Client) *v1.Instrumentation {
	t.Helper()
	key := types.NamespacedName{Namespace: "collectorctrl-operator", Name: "default"}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	out := &v1.Instrumentation{}
	if err := c.Get(context.Background(), key, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestInstrumentationStatusRollsUpWorkloads(t *testing.T) {
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator", Generation: 2},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}}}
	other := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "shop"}, Spec: profile.Spec}
	foreign := instrumentedPod("orders-abc12-z", "all", 0)
	foreign.Annotations[v1.AnnotationInstrumentation] = "shop/other"
	r, c := profileFixture(t, profile, other, instrumentedPod("orders-abc12-a", "all", 0), instrumentedPod("orders-abc12-b", "all", 1), foreign)
	out := reconcileProfile(t, r, c)
	if out.Status.PodsInstrumented != 2 || len(out.Status.Workloads) != 1 || out.Status.ObservedGeneration != 2 {
		t.Fatalf("status %+v", out.Status)
	}
	w := out.Status.Workloads[0]
	if w.Kind != "Deployment" || w.Name != "orders" || w.Revision != "abc12" || w.Mode != "all" || w.State != v1.WorkloadStateRolled || w.Pods != 2 {
		t.Fatalf("workload %+v", w)
	}
	if len(out.Status.Conditions) != 1 || out.Status.Conditions[0].Status != metav1.ConditionTrue || !strings.Contains(out.Status.Conditions[0].Message, "2 pods") {
		t.Fatalf("conditions %+v", out.Status.Conditions)
	}
}

func TestFailingCanaryIsRevertedAndStaysReverted(t *testing.T) {
	two := int32(2)
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator"},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}, Canary: v1.CanarySpec{MaxRestarts: &two}}}
	canary := instrumentedPod("orders-abc12-c", "canary", 2)
	// An uninstrumented sibling that still asks for the agent keeps the revert alive.
	sibling := instrumentedPod("orders-abc12-s", "canary", 0)
	delete(sibling.Labels, v1.LabelInstrumented)
	sibling.Annotations = map[string]string{v1.AnnotationInstrumentationStatus: "skipped"}
	r, c := profileFixture(t, profile, canary, sibling)

	out := reconcileProfile(t, r, c)
	if len(out.Status.Workloads) != 1 || out.Status.Workloads[0].State != v1.WorkloadStateReverted || !strings.Contains(out.Status.Workloads[0].Reason, "restarted 2 times") {
		t.Fatalf("status %+v", out.Status)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(canary), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("canary pod should have been deleted, got %v", err)
	}
	// The webhook consults the same status.
	if _, ok := out.Reverted("shop", "Deployment", "orders", "abc12"); !ok {
		t.Fatal("Reverted() does not see the record")
	}
	// Next reconcile: the pod is gone but the revision still has a pod asking, so the record stays.
	out = reconcileProfile(t, r, c)
	if len(out.Status.Workloads) != 1 || out.Status.Workloads[0].State != v1.WorkloadStateReverted || out.Status.Workloads[0].Pods != 0 || out.Status.PodsInstrumented != 0 {
		t.Fatalf("status after deletion %+v", out.Status)
	}
	// Once the revision is gone (no ReplicaSet of that hash, no pod) and the
	// grace period has passed, the record is dropped.
	if err := c.Delete(context.Background(), sibling); err != nil {
		t.Fatal(err)
	}
	r.Now = func() time.Time { return time.Date(2026, 11, 3, 13, 0, 0, 0, time.UTC) }
	out = reconcileProfile(t, r, c)
	if len(out.Status.Workloads) != 0 {
		t.Fatalf("stale revert kept: %+v", out.Status.Workloads)
	}
}

func TestAutoRevertOffKeepsPod(t *testing.T) {
	off := false
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator"},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}, Canary: v1.CanarySpec{AutoRevert: &off}}}
	canary := instrumentedPod("orders-abc12-c", "canary", 0)
	canary.Status.ContainerStatuses[0].RestartCount = 1
	canary.Status.ContainerStatuses[0].State.Waiting = &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}
	r, c := profileFixture(t, profile, canary)
	out := reconcileProfile(t, r, c)
	if out.Status.Workloads[0].State != v1.WorkloadStateReverted || !strings.Contains(out.Status.Workloads[0].Reason, "crash-looping") {
		t.Fatalf("status %+v", out.Status)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(canary), &corev1.Pod{}); err != nil {
		t.Fatalf("pod should be kept with autoRevert=false: %v", err)
	}
}

func TestHealthyCanaryIsNotReverted(t *testing.T) {
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator"},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}}}
	r, c := profileFixture(t, profile, instrumentedPod("orders-abc12-c", "canary", 1))
	out := reconcileProfile(t, r, c)
	if w := out.Status.Workloads[0]; w.State != v1.WorkloadStateCanary || w.Pods != 1 || w.Mode != "canary" {
		t.Fatalf("%+v", w)
	}
	if instrument.OwnerOf(instrumentedPod("x", "canary", 0)).Name != "orders" {
		t.Fatal("owner derivation")
	}
}

func TestFailingAgentInitContainerRevertsCanary(t *testing.T) {
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator"},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}}}
	canary := instrumentedPod("orders-abc12-c", "canary", 0)
	canary.Status.Phase = corev1.PodPending
	canary.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: instrument.InitContainerName, RestartCount: 3,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
	r, c := profileFixture(t, profile, canary)
	out := reconcileProfile(t, r, c)
	if len(out.Status.Workloads) != 1 || out.Status.Workloads[0].State != v1.WorkloadStateReverted {
		t.Fatalf("init container failure not treated as a failing canary: %+v", out.Status)
	}
}

func TestRevertIsWrittenBeforePodDeletionAndStragglersAreReplaced(t *testing.T) {
	two := int32(2)
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator"},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}, Canary: v1.CanarySpec{MaxRestarts: &two}}}
	failing := instrumentedPod("flaky-abc12-a", "canary", 2)
	failing.CreationTimestamp = metav1.NewTime(time.Date(2026, 11, 3, 11, 0, 0, 0, time.UTC))
	r, c := profileFixture(t, profile, failing)
	out := reconcileProfile(t, r, c)
	if out.Status.Workloads[0].State != v1.WorkloadStateReverted {
		t.Fatalf("%+v", out.Status)
	}
	// As long as the canary is there, its deletion is tried again: the first
	// attempt may have failed.
	ghost := instrumentedPod("flaky-abc12-a", "canary", 2)
	ghost.CreationTimestamp = failing.CreationTimestamp
	if err := c.Create(context.Background(), ghost); err != nil {
		t.Fatal(err)
	}
	if _, reverts, _, _ := r.rollUp(context.Background(), out, []corev1.Pod{*ghost}); len(reverts) != 1 {
		t.Fatalf("reverted canary not flagged again: %+v", reverts)
	}
	if err := c.Delete(context.Background(), ghost); err != nil {
		t.Fatal(err)
	}
	// A replacement that still got the agent (webhook raced the revert) is deleted
	// on the next reconcile even though it has not failed yet.
	straggler := instrumentedPod("flaky-abc12-b", "canary", 0)
	straggler.CreationTimestamp = metav1.NewTime(time.Date(2026, 11, 3, 12, 0, 1, 0, time.UTC))
	if err := c.Create(context.Background(), straggler); err != nil {
		t.Fatal(err)
	}
	out = reconcileProfile(t, r, c)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(straggler), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("straggler should be deleted, got %v", err)
	}
	if out.Status.Workloads[0].State != v1.WorkloadStateReverted || !strings.Contains(out.Status.Workloads[0].Reason, "restarted 2 times") {
		t.Fatalf("revert record changed: %+v", out.Status.Workloads[0])
	}
	// A pod of the revision without the agent (the webhook skipped it) is left alone and keeps the record alive.
	clean := instrumentedPod("flaky-abc12-c", "canary", 0)
	delete(clean.Labels, v1.LabelInstrumented)
	clean.Annotations = map[string]string{v1.AnnotationInstrumentationStatus: "skipped"}
	if err := c.Create(context.Background(), clean); err != nil {
		t.Fatal(err)
	}
	out = reconcileProfile(t, r, c)
	if len(out.Status.Workloads) != 1 || out.Status.Workloads[0].State != v1.WorkloadStateReverted {
		t.Fatalf("record lost: %+v", out.Status)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(clean), &corev1.Pod{}); err != nil {
		t.Fatalf("clean pod must not be deleted: %v", err)
	}
}

// The sequence seen on a real cluster: the failing canary is deleted, the
// replacement is not in the cache yet, and a reconcile runs in between. The
// record must survive because the ReplicaSet of that revision still asks.
func TestRevertSurvivesTheGapBetweenPodDeletionAndReplacement(t *testing.T) {
	two := int32(2)
	ctrl := true
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator"},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}, Canary: v1.CanarySpec{MaxRestarts: &two}}}
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "orders-abc12", Namespace: "shop", Labels: map[string]string{"pod-template-hash": "abc12"},
		OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "orders", UID: "d-1", Controller: &ctrl}}}}
	rs.Spec.Template.Labels = map[string]string{"app": "orders", v1.LabelInstrumentJava: "canary", "pod-template-hash": "abc12"}
	failing := instrumentedPod("orders-abc12-a", "canary", 2)
	r, c := profileFixture(t, profile, rs, failing)
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }

	out := reconcileProfile(t, r, c) // reverts and deletes the pod
	if out.Status.Workloads[0].State != v1.WorkloadStateReverted {
		t.Fatalf("%+v", out.Status)
	}
	// Gap: no pod at all. Within the grace period the record stays regardless.
	out = reconcileProfile(t, r, c)
	if len(out.Status.Workloads) != 1 {
		t.Fatalf("record dropped in the gap: %+v", out.Status)
	}
	// Long after the grace period the ReplicaSet still exists and asks: keep.
	now = now.Add(time.Hour)
	out = reconcileProfile(t, r, c)
	if len(out.Status.Workloads) != 1 || out.Status.Workloads[0].State != v1.WorkloadStateReverted {
		t.Fatalf("record dropped although the ReplicaSet still asks: %+v", out.Status)
	}
	// The user rolls out a new revision (old ReplicaSet scaled away and removed): drop.
	if err := c.Delete(context.Background(), rs); err != nil {
		t.Fatal(err)
	}
	out = reconcileProfile(t, r, c)
	if len(out.Status.Workloads) != 0 {
		t.Fatalf("stale record kept: %+v", out.Status)
	}
}

func testProfile() *v1.Instrumentation {
	return &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator"},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}}}
}

func podGone(t *testing.T, c client.Client, p *corev1.Pod) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKeyFromObject(p), &corev1.Pod{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err != nil
}

func waiting(reason string) corev1.ContainerState {
	return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}
}

func ready(status corev1.ConditionStatus, since *metav1.Time) corev1.PodCondition {
	return corev1.PodCondition{Type: corev1.PodReady, Status: status, LastTransitionTime: *since}
}

// pendingPod waits in its agent init container.
func pendingPod(name, mode, reason string, startedMinutesAgo int) *corev1.Pod {
	p := instrumentedPod(name, mode, 0)
	p.Status = corev1.PodStatus{Phase: corev1.PodPending, StartTime: minutesAgo(startedMinutesAgo),
		InitContainerStatuses: []corev1.ContainerStatus{{Name: instrument.InitContainerName, State: waiting(reason)}},
		ContainerStatuses:     []corev1.ContainerStatus{{Name: "app", State: waiting("PodInitializing")}}}
	return p
}

// RELI-1, LIVE-3, VSEC-1: the agent image cannot be pulled or run.
func TestCanaryBlockedByAgentInitContainerIsReverted(t *testing.T) {
	sandboxUp := func(p *corev1.Pod) {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReadyToStartContainers, Status: corev1.ConditionTrue, LastTransitionTime: *p.Status.StartTime}}
	}
	slowInit := func(finished int) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.InitContainers = append([]corev1.Container{{Name: "migrate"}}, p.Spec.InitContainers...)
			p.Status.InitContainerStatuses = append(p.Status.InitContainerStatuses, corev1.ContainerStatus{Name: "migrate",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: *minutesAgo(finished)}}})
		}
	}
	for _, tc := range []struct {
		name, reason string
		age          int
		change       func(*corev1.Pod)
		reverted     bool
	}{
		{name: "pull back-off", reason: "ImagePullBackOff", age: 5, reverted: true},
		{name: "pull error", reason: "ErrImagePull", age: 5, reverted: true},
		{name: "bad image name", reason: "InvalidImageName", age: 5, reverted: true},
		{name: "runs as root", reason: "CreateContainerConfigError", age: 5, reverted: true},
		{name: "within the grace", reason: "ImagePullBackOff", age: 1},
		{name: "own init container was slow", reason: "ErrImagePull", age: 60, change: slowInit(1)},
		{name: "after own init container", reason: "ErrImagePull", age: 60, change: slowInit(5), reverted: true},
		{name: "pull hangs", reason: "PodInitializing", age: 11, change: sandboxUp, reverted: true},
		{name: "pull in progress", reason: "PodInitializing", age: 9, change: sandboxUp},
		{name: "volume not mounted", reason: "PodInitializing", age: 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canary := pendingPod("orders-abc12-c", "canary", tc.reason, tc.age)
			if tc.change != nil {
				tc.change(canary)
			}
			r, c := profileFixture(t, testProfile(), canary)
			out := reconcileProfile(t, r, c)
			w := out.Status.Workloads[0]
			if (w.State == v1.WorkloadStateReverted) != tc.reverted || podGone(t, c, canary) != tc.reverted {
				t.Fatalf("reverted=%v gone=%v, want %v: %+v", w.State, podGone(t, c, canary), tc.reverted, w)
			}
			if tc.reverted && !strings.Contains(w.Reason, "agent init container") {
				t.Fatalf("reason %q", w.Reason)
			}
		})
	}
}

// RELI-4: a long-lived canary and sidecar restarts are left alone.
func TestRestartsNotCausedByTheAgentDoNotRevert(t *testing.T) {
	oom := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", StartedAt: *minutesAgo(90 * 1440), FinishedAt: *minutesAgo(2)}}
	for name, change := range map[string]func(*corev1.Pod){
		"sidecar restarts": func(p *corev1.Pod) {
			p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{Name: "istio-proxy", RestartCount: 9, State: waiting("CrashLoopBackOff")})
		},
		"restarts over 90 days": func(p *corev1.Pod) {
			p.Status.StartTime = minutesAgo(90 * 1440)
			p.Status.ContainerStatuses[0].RestartCount = 5
			p.Status.ContainerStatuses[0].LastTerminationState = oom
			p.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: *minutesAgo(1)}}
		},
		"node reboots": func(p *corev1.Pod) {
			p.Status.StartTime = minutesAgo(90 * 1440)
			done := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: *minutesAgo(3)}}
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: instrument.InitContainerName, RestartCount: 4, State: done, LastTerminationState: done}}
			p.Status.ContainerStatuses[0].RestartCount = 4
		},
	} {
		t.Run(name, func(t *testing.T) {
			canary := instrumentedPod("orders-abc12-c", "canary", 0)
			change(canary)
			r, c := profileFixture(t, testProfile(), canary)
			out := reconcileProfile(t, r, c)
			if w := out.Status.Workloads[0]; w.State != v1.WorkloadStateCanary || w.Reason != "" || podGone(t, c, canary) || out.Status.Conditions[0].Status != metav1.ConditionTrue {
				t.Fatalf("%+v %+v", w, out.Status.Conditions)
			}
		})
	}
}

// LIVE-3: a canary that never gets Ready is only blamed on the agent when pods
// of the same revision without it are Ready; otherwise it is reported.
func TestNeverReadyCanaryNeedsProof(t *testing.T) {
	sibling := func(name string, status corev1.ConditionStatus) *corev1.Pod {
		p := instrumentedPod(name, "canary", 0)
		delete(p.Labels, v1.LabelInstrumented)
		p.Annotations = nil
		p.Status.Conditions = []corev1.PodCondition{ready(status, minutesAgo(10))}
		return p
	}
	for _, tc := range []struct {
		name     string
		siblings []corev1.ConditionStatus
		lostAt   int // minutes ago the Ready condition last changed; the container started 20 ago
		reverted bool
		healthy  bool
	}{
		{name: "alone", lostAt: 20},
		{name: "siblings ready", lostAt: 20, siblings: []corev1.ConditionStatus{"True", "True"}, reverted: true},
		{name: "one sibling may be a leader", lostAt: 20, siblings: []corev1.ConditionStatus{"True"}},
		{name: "sibling broken too", lostAt: 20, siblings: []corev1.ConditionStatus{"True", "True", "False"}},
		{name: "was ready before", lostAt: 2, siblings: []corev1.ConditionStatus{"True", "True"}, healthy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canary := instrumentedPod("orders-abc12-c", "canary", 0)
			canary.Status.StartTime = minutesAgo(20)
			canary.Status.ContainerStatuses[0].State.Running = &corev1.ContainerStateRunning{StartedAt: *minutesAgo(20)}
			canary.Status.Conditions = []corev1.PodCondition{ready("False", minutesAgo(tc.lostAt))}
			objects := []client.Object{testProfile(), canary}
			for i, s := range tc.siblings {
				objects = append(objects, sibling("orders-abc12-s"+string(rune('0'+i)), s))
			}
			r, c := profileFixture(t, objects...)
			out := reconcileProfile(t, r, c)
			w := out.Status.Workloads[0]
			if (w.State == v1.WorkloadStateReverted) != tc.reverted || podGone(t, c, canary) != tc.reverted {
				t.Fatalf("%+v", w)
			}
			if healthy := out.Status.Conditions[0].Status == metav1.ConditionTrue; healthy != tc.healthy || (w.Reason == "") != tc.healthy {
				t.Fatalf("healthy=%v: %+v %+v", healthy, w, out.Status.Conditions)
			}
		})
	}
}

// RELI-10: a failed removal is an error and is tried again, also when the
// trial period ends in between.
func TestFailedRemovalIsRetried(t *testing.T) {
	canary := instrumentedPod("orders-abc12-c", "canary", 3)
	canary.CreationTimestamp = *minutesAgo(5)
	r, c := profileFixture(t, testProfile(), canary)
	down := true
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		SubResourceCreate: func(ctx context.Context, cl client.Client, sub string, obj, subObj client.Object, opts ...client.SubResourceCreateOption) error {
			if down {
				return errors.New("etcdserver: leader changed")
			}
			return cl.SubResource(sub).Create(ctx, obj, subObj, opts...)
		},
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if down {
				return errors.New("etcdserver: leader changed")
			}
			return cl.Delete(ctx, obj, opts...)
		},
	})
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "collectorctrl-operator", Name: "default"}}
	if _, err := r.Reconcile(context.Background(), req); err == nil || podGone(t, c, canary) {
		t.Fatalf("want an error so the reconcile runs again, got %v", err)
	}
	down = false
	r.Now = func() time.Time { return testNow.Add(time.Hour) }
	out := reconcileProfile(t, r, c)
	if !podGone(t, c, canary) || out.Status.Workloads[0].State != v1.WorkloadStateReverted {
		t.Fatalf("canary still there: %+v", out.Status)
	}
	if out = reconcileProfile(t, r, c); out.Status.Conditions[0].Status != metav1.ConditionTrue {
		t.Fatalf("a completed revert is no trouble: %+v", out.Status.Conditions)
	}
}

// LIVE-6: all failing canaries of a revision go, a healthy one stays.
func TestEveryFailingCanaryIsReverted(t *testing.T) {
	a, b, slow, fine := instrumentedPod("orders-abc12-a", "canary", 4), instrumentedPod("orders-abc12-b", "canary", 7), instrumentedPod("orders-abc12-d", "canary", 0), instrumentedPod("orders-abc12-e", "canary", 0)
	for _, p := range []*corev1.Pod{a, b, slow, fine} {
		p.CreationTimestamp = *minutesAgo(5)
	}
	r, c := profileFixture(t, testProfile(), a, b, slow, fine)
	reconcileProfile(t, r, c)
	if !podGone(t, c, a) || !podGone(t, c, b) || podGone(t, c, slow) || podGone(t, c, fine) {
		t.Fatal("want exactly the failing canaries removed")
	}
	// One that fails after the revert goes as well.
	slow.Status.ContainerStatuses[0].RestartCount = 3
	if err := c.Status().Update(context.Background(), slow); err != nil {
		t.Fatal(err)
	}
	reconcileProfile(t, r, c)
	if !podGone(t, c, slow) || podGone(t, c, fine) {
		t.Fatal("canary that failed after the revert not removed")
	}
}

// RELI-4: a PodDisruptionBudget protects a Ready pod, not a crash-looping one.
func TestRevertRespectsDisruptionBudget(t *testing.T) {
	for _, isReady := range []bool{true, false} {
		canary := instrumentedPod("orders-abc12-c", "canary", 3)
		if isReady {
			canary.Status.Conditions = []corev1.PodCondition{ready("True", minutesAgo(1))}
		}
		r, c := profileFixture(t, testProfile(), canary)
		evictions := 0
		r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			SubResourceCreate: func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
				evictions++
				return apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
			},
		})
		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "collectorctrl-operator", Name: "default"}})
		if err != nil || evictions != 1 || podGone(t, c, canary) == isReady {
			t.Fatalf("ready=%v: evictions %d, gone %v, err %v", isReady, evictions, podGone(t, c, canary), err)
		}
		if res.RequeueAfter != unsettledRequeue {
			t.Fatalf("requeue after %s", res.RequeueAfter)
		}
	}
}

// RELI-3: mode true is never reverted, but it does not look healthy either.
func TestFailingRolloutIsOnlyReportedWhenRevertIsOff(t *testing.T) {
	short := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{StartedAt: *minutesAgo(3), FinishedAt: *minutesAgo(2)}}
	looping := instrumentedPod("orders-abc12-b", "all", 57)
	looping.Status.ContainerStatuses[0].State = waiting("CrashLoopBackOff")
	between := instrumentedPod("orders-abc12-b", "all", 57)
	between.Status.StartTime = minutesAgo(1440)
	between.Status.ContainerStatuses[0].LastTerminationState = short
	between.Status.ContainerStatuses[0].State.Running = &corev1.ContainerStateRunning{StartedAt: *minutesAgo(1)}
	for name, pod := range map[string]*corev1.Pod{
		"back-off": looping, "between back-offs": between, "image pull": pendingPod("orders-abc12-b", "all", "ImagePullBackOff", 5),
	} {
		t.Run(name, func(t *testing.T) {
			r, c := profileFixture(t, noRollback(), instrumentedPod("orders-abc12-a", "all", 0), pod)
			out := reconcileProfile(t, r, c)
			w, cond := out.Status.Workloads[0], out.Status.Conditions[0]
			if w.State != v1.WorkloadStateRolled || !strings.Contains(w.Reason, pod.Name) || podGone(t, c, pod) {
				t.Fatalf("%+v", w)
			}
			reason := map[bool]string{true: "AgentCannotStart", false: "PodsFailing"}[name == "image pull"]
			if cond.Status != metav1.ConditionFalse || cond.Reason != reason || !strings.Contains(cond.Message, "shop/Deployment/orders") {
				t.Fatalf("%+v", cond)
			}
			// Healthy again: the reason goes away.
			if err := c.Delete(context.Background(), pod); err != nil {
				t.Fatal(err)
			}
			out = reconcileProfile(t, r, c)
			if out.Status.Workloads[0].Reason != "" || out.Status.Conditions[0].Status != metav1.ConditionTrue {
				t.Fatalf("%+v", out.Status)
			}
		})
	}
}

// PACK-03: the API server refuses the pods, so there is none to look at.
func TestRejectedPodsMakeTheProfileNotReady(t *testing.T) {
	ctrl := true
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "app-859fb", Namespace: "shop", UID: "rs-1",
		OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "app", UID: "d-1", Controller: &ctrl}}}}
	rs.Spec.Template.Labels = map[string]string{v1.LabelInstrumentJava: "true", "pod-template-hash": "859fb"}
	rs.Status.Conditions = []appsv1.ReplicaSetCondition{{Type: appsv1.ReplicaSetReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate",
		Message: `Pod "app-859fb-h6l" is invalid: spec.initContainers[0].resources.requests: Invalid value`}}
	r, c := profileFixture(t, testProfile(), rs)
	r.OperatorNamespace = "collectorctrl-operator"
	cond := reconcileProfile(t, r, c).Status.Conditions[0]
	if cond.Status != metav1.ConditionFalse || cond.Reason != "PodsNotCreated" || !strings.Contains(cond.Message, "shop/Deployment/app: pods cannot be created") {
		t.Fatalf("%+v", cond)
	}
	// Not this profile's workload: the namespace has its own profile.
	own := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "team", Namespace: "shop"}, Spec: testProfile().Spec}
	if err := c.Create(context.Background(), own); err != nil {
		t.Fatal(err)
	}
	if cond = reconcileProfile(t, r, c).Status.Conditions[0]; cond.Status != metav1.ConditionTrue {
		t.Fatalf("%+v", cond)
	}
	if ok, err := r.appliesTo(context.Background(), own, rs); err != nil || !ok {
		t.Fatalf("namespace profile does not apply: %v %v", ok, err)
	}
	// Reverted: the pods start without the agent, the failure is not the profile's.
	status := v1.InstrumentationStatus{Workloads: []v1.InstrumentedWorkload{{Namespace: "shop", Kind: "Deployment", Name: "app", Revision: "859fb", State: v1.WorkloadStateReverted}}}
	if out, err := r.rejectedPods(context.Background(), own, status); err != nil || len(out) != 0 {
		t.Fatalf("%v %v", out, err)
	}
}

// RELI-1: a pull failure changes neither phase nor restart count.
func TestPodDigestSeesWaitingReasonAndReadiness(t *testing.T) {
	base := pendingPod("p", "canary", "PodInitializing", 1)
	pull := pendingPod("p", "canary", "ImagePullBackOff", 1)
	readied := pendingPod("p", "canary", "PodInitializing", 1)
	readied.Status.Conditions = []corev1.PodCondition{ready("True", minutesAgo(0))}
	noise := pendingPod("p", "canary", "PodInitializing", 1)
	noise.Status.InitContainerStatuses[0].State.Waiting.Message = "other"
	noise.Annotations["x"] = "y"
	if podDigest(base) == podDigest(pull) || podDigest(base) == podDigest(readied) {
		t.Fatal("change not seen")
	}
	if podDigest(base) != podDigest(noise) {
		t.Fatal("irrelevant change seen")
	}
}

// RELI-1, RELI-3: runs of 12 minutes are too long for a kubelet back-off and
// for maxRestarts within the trial.
func TestSlowCrashesAreJudged(t *testing.T) {
	// crashed is a pod whose app failed every run minutes since age minutes ago.
	crashed := func(mode string, restarts, run, age int) *corev1.Pod {
		p := instrumentedPod("orders-abc12-c", mode, int32(restarts))
		p.Status.StartTime = minutesAgo(age)
		cs := &p.Status.ContainerStatuses[0]
		cs.State.Running = &corev1.ContainerStateRunning{StartedAt: *minutesAgo(1)}
		cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1, StartedAt: *minutesAgo(1 + run), FinishedAt: *minutesAgo(1)}
		return p
	}
	for _, tc := range []struct {
		name              string
		pod               *corev1.Pod
		reverted, healthy bool
	}{
		{name: "canary, second restart", pod: crashed("canary", 2, 12, 25)},
		{name: "canary, third restart", pod: crashed("canary", 3, 12, 37), reverted: true},
		{name: "canary seen too late", pod: crashed("canary", 120, 12, 1440)},
		{name: "canary, sudden crash loop after the trial", pod: crashed("canary", 3, 1, 60)},
		{name: "canary, one failure after months", pod: crashed("canary", 5, 30*1440, 90*1440), healthy: true},
		{name: "rollout", pod: crashed("all", 120, 12, 1440)},
		{name: "rollout, one failure after months", pod: crashed("all", 5, 30*1440, 90*1440), healthy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, c := profileFixture(t, testProfile(), tc.pod)
			out := reconcileProfile(t, r, c)
			w, cond := out.Status.Workloads[0], out.Status.Conditions[0]
			if (w.State == v1.WorkloadStateReverted) != tc.reverted || podGone(t, c, tc.pod) != tc.reverted {
				t.Fatalf("%+v", w)
			}
			if (cond.Status == metav1.ConditionTrue) != tc.healthy || (w.Reason == "") != tc.healthy {
				t.Fatalf("%+v %+v", w, cond)
			}
		})
	}
}

// RELI-1: the kubelet cannot create the application container, for example
// because the injected environment refers to a missing Secret.
func TestCanaryAppContainerThatCannotStart(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		siblings     int
		restarts     int32
		age          int
		reverted     bool
	}{
		{name: "config error", reason: "CreateContainerConfigError", siblings: 2, age: 1440, reverted: true},
		{name: "create error", reason: "CreateContainerError", siblings: 2, age: 5, reverted: true},
		{name: "run error", reason: "RunContainerError", siblings: 2, age: 5, reverted: true},
		{name: "no proof", reason: "CreateContainerConfigError", age: 1440},
		{name: "within the grace", reason: "CreateContainerConfigError", siblings: 2, age: 1},
		{name: "ran with the agent before", reason: "CreateContainerConfigError", siblings: 2, restarts: 1, age: 1440},
		{name: "own image", reason: "ImagePullBackOff", siblings: 2, age: 1440},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canary := instrumentedPod("orders-abc12-c", "canary", tc.restarts)
			canary.Status.StartTime = minutesAgo(tc.age)
			canary.Status.ContainerStatuses[0].State = waiting(tc.reason)
			objects := []client.Object{testProfile(), canary}
			for i := 0; i < tc.siblings; i++ {
				s := instrumentedPod("orders-abc12-s"+string(rune('0'+i)), "canary", 0)
				delete(s.Labels, v1.LabelInstrumented)
				s.Annotations = nil
				s.Status.Conditions = []corev1.PodCondition{ready("True", minutesAgo(1))}
				objects = append(objects, s)
			}
			r, c := profileFixture(t, objects...)
			out := reconcileProfile(t, r, c)
			w := out.Status.Workloads[0]
			if (w.State == v1.WorkloadStateReverted) != tc.reverted || podGone(t, c, canary) != tc.reverted {
				t.Fatalf("%+v", w)
			}
			if !tc.reverted && (w.Reason == "") != (tc.age < 3) {
				t.Fatalf("not reported: %+v", w)
			}
		})
	}
}

// RELI-1: with restartPolicy Never a failing agent init container fails the
// whole pod, and every retry of the Job would be the next canary.
func TestJobPodFailedByAgentInitContainer(t *testing.T) {
	jobPod := func(name, mode string) *corev1.Pod {
		p := pendingPod(name, mode, "", 5)
		delete(p.Labels, "pod-template-hash")
		delete(p.Annotations, v1.AnnotationInstrumentationRevision)
		p.OwnerReferences[0].Kind, p.OwnerReferences[0].Name, p.OwnerReferences[0].UID = "Job", "import", "job-1"
		p.Spec.RestartPolicy = corev1.RestartPolicyNever
		p.Status.Phase = corev1.PodFailed
		p.Status.InitContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: *minutesAgo(4)}}
		return p
	}
	t.Run("canary", func(t *testing.T) {
		failed := jobPod("import-a", "canary")
		r, c := profileFixture(t, testProfile(), failed)
		out := reconcileProfile(t, r, c)
		if len(out.Status.Workloads) != 1 || out.Status.Workloads[0].State != v1.WorkloadStateReverted || out.Status.Workloads[0].Pods != 0 || out.Status.PodsInstrumented != 0 {
			t.Fatalf("%+v", out.Status)
		}
		if podGone(t, c, failed) {
			t.Fatal("a failed Job pod holds the logs and the Job's failure count")
		}
		// The Job's next pod starts without the agent, also much later.
		r.Now = func() time.Time { return testNow.Add(24 * time.Hour) }
		out = reconcileProfile(t, r, c)
		next := jobPod("import-b", "canary")
		delete(next.Labels, v1.LabelInstrumented)
		next.Annotations = nil
		next.Spec.InitContainers = nil
		if res := instrument.Decide(instrument.Input{Pod: next, Namespace: "shop", Workload: instrument.OwnerOf(next), Profile: out}); res.Code != instrument.CodeReverted {
			t.Fatalf("next pod: %+v", res)
		}
	})
	t.Run("rollout", func(t *testing.T) {
		r, c := profileFixture(t, testProfile(), jobPod("import-a", "all"))
		if out := reconcileProfile(t, r, c); out.Status.Workloads[0].State != v1.WorkloadStateReverted || strings.Contains(out.Status.Workloads[0].Reason, "canary") {
			t.Fatalf("the Job's next pod would fail as well: %+v", out.Status)
		}
	})
	t.Run("rollout without revert", func(t *testing.T) {
		r, c := profileFixture(t, noRollback(), jobPod("import-a", "all"))
		out := reconcileProfile(t, r, c)
		if cond := out.Status.Conditions[0]; cond.Reason != "PodsFailing" || out.Status.Workloads[0].State != v1.WorkloadStateRolled {
			t.Fatalf("%+v", out.Status)
		}
		r.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
		if out = reconcileProfile(t, r, c); out.Status.Conditions[0].Status != metav1.ConditionTrue {
			t.Fatalf("an old failure is still reported: %+v", out.Status)
		}
	})
	for name, change := range map[string]func(*corev1.Pod){
		"evicted": func(p *corev1.Pod) { p.Status.Reason = "Evicted" },
		"drained": func(p *corev1.Pod) {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}}
		},
		"application failed": func(p *corev1.Pod) {
			p.Status.InitContainerStatuses[0].State.Terminated.ExitCode = 0
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := jobPod("import-a", "canary")
			change(p)
			r, c := profileFixture(t, testProfile(), p)
			if out := reconcileProfile(t, r, c); len(out.Status.Workloads) != 0 {
				t.Fatalf("%+v", out.Status)
			}
		})
	}
}

func TestInvalidProfileIsNotReady(t *testing.T) {
	profile := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "collectorctrl-operator"},
		Spec: v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "grpc://gw:4317"}}}
	r, c := profileFixture(t, profile)
	got := reconcileProfile(t, r, c)
	if len(got.Status.Conditions) != 1 || got.Status.Conditions[0].Status != metav1.ConditionFalse || got.Status.Conditions[0].Reason != "InvalidProfile" {
		t.Fatalf("conditions = %+v, want Ready=False InvalidProfile", got.Status.Conditions)
	}
}

func condition(t *testing.T, p *v1.Instrumentation, kind string) metav1.Condition {
	t.Helper()
	if c := meta.FindStatusCondition(p.Status.Conditions, kind); c != nil {
		return *c
	}
	return metav1.Condition{}
}

// An agent that cannot start is up to the profile: it is not Ready while the
// canary waits, and stays so after the revert until something shows otherwise.
func TestProfileIsNotReadyWhileTheAgentCannotStart(t *testing.T) {
	canary := pendingPod("orders-abc12-c", "canary", "ImagePullBackOff", 1)
	profile := testProfile()
	profile.Generation = 1
	r, c := profileFixture(t, profile, canary)
	out := reconcileProfile(t, r, c)
	if got := condition(t, out, "Ready"); got.Reason != "AgentCannotStart" || !strings.Contains(got.Message, "orders-abc12-c") || podGone(t, c, canary) {
		t.Fatalf("waiting canary: %+v", got)
	}
	if w := out.Status.Workloads[0]; w.State != v1.WorkloadStateCanary || !strings.Contains(w.Reason, "ImagePullBackOff") {
		t.Fatalf("%+v", w)
	}

	now := r.now()
	r.Now = func() time.Time { return now.Add(3 * time.Minute) }
	out = reconcileProfile(t, r, c)
	since := condition(t, out, "Ready").LastTransitionTime
	if !podGone(t, c, canary) || out.Status.Workloads[0].State != v1.WorkloadStateReverted {
		t.Fatalf("not reverted: %+v", out.Status)
	}
	out = reconcileProfile(t, r, c) // the pod is gone
	if got := condition(t, out, "Ready"); got.Reason != "AgentCannotStart" || !strings.Contains(got.Message, "shop/Deployment/orders") || !got.LastTransitionTime.Equal(&since) {
		t.Fatalf("after the revert: %+v", got)
	}

	// Another workload starts the agent: the profile works.
	started := instrumentedPod("cart-9-a", "all", 0)
	started.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: instrument.InitContainerName,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: metav1.NewTime(r.now().Add(time.Minute))}}}}
	if err := c.Create(context.Background(), started); err != nil {
		t.Fatal(err)
	}
	if got := condition(t, reconcileProfile(t, r, c), "Ready"); got.Status != metav1.ConditionTrue {
		t.Fatalf("the agent starts elsewhere: %+v", got)
	}
	if err := c.Delete(context.Background(), started); err != nil {
		t.Fatal(err)
	}

	// So does a changed profile get the benefit of the doubt.
	out = reconcileProfile(t, r, c)
	if condition(t, out, "Ready").Status != metav1.ConditionFalse {
		t.Fatal("still the same profile")
	}
	out.Generation = 2
	if err := c.Update(context.Background(), out); err != nil {
		t.Fatal(err)
	}
	if got := condition(t, reconcileProfile(t, r, c), "Ready"); got.Status != metav1.ConditionTrue {
		t.Fatalf("changed profile: %+v", got)
	}
}

// One crashing application does not make a shared profile look broken.
func TestCrashingCanaryIsNamedButTheProfileStaysReady(t *testing.T) {
	r, c := profileFixture(t, testProfile(), instrumentedPod("orders-abc12-c", "canary", 5))
	reconcileProfile(t, r, c)
	got := condition(t, reconcileProfile(t, r, c), "Ready")
	if got.Status != metav1.ConditionTrue || !strings.Contains(got.Message, "reverted: shop/Deployment/orders") {
		t.Fatalf("%+v", got)
	}
}

// A profile created in a namespace replaces the default one for what already
// runs there, at the next restart. That must not come as a surprise.
func TestProfileSaysWhatItTakesOver(t *testing.T) {
	set := func(name string, annotations map[string]string) *appsv1.ReplicaSet {
		rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop"}}
		rs.Spec.Template.Annotations = annotations
		return rs
	}
	pod := func(name, set string) *corev1.Pod {
		p := instrumentedPod(name, "all", 0)
		p.OwnerReferences[0].Name = set
		return p
	}
	local := &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "team", Namespace: "shop"}, Spec: testProfile().Spec}
	r, c := profileFixture(t, testProfile(), local,
		set("orders-abc12", nil), pod("orders-abc12-a", "orders-abc12"), pod("orders-abc12-b", "orders-abc12"),
		set("cart-abc12", map[string]string{v1.AnnotationInstrumentation: "collectorctrl-operator/default"}), pod("cart-abc12-a", "cart-abc12"))
	r.OperatorNamespace = "collectorctrl-operator"
	reconcile := func(ns, name string) *v1.Instrumentation {
		t.Helper()
		key := types.NamespacedName{Namespace: ns, Name: name}
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		out := &v1.Instrumentation{}
		if err := c.Get(context.Background(), key, out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	got := condition(t, reconcile("shop", "team"), v1.ConditionTakesOver)
	if got.Status != metav1.ConditionTrue || !strings.Contains(got.Message, "shop/Deployment/orders (now collectorctrl-operator/default)") || strings.Contains(got.Message, "cart") || strings.Contains(got.Message, "more") {
		t.Fatalf("%+v", got)
	}
	if got := condition(t, reconcile("collectorctrl-operator", "default"), v1.ConditionTakesOver); got.Type != "" {
		t.Fatalf("the default profile takes over nothing: %+v", got)
	}
	// With a second profile in the namespace neither is meant.
	if err := c.Create(context.Background(), &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "shop"}, Spec: testProfile().Spec}); err != nil {
		t.Fatal(err)
	}
	if got := condition(t, reconcile("shop", "team"), v1.ConditionTakesOver); got.Type != "" {
		t.Fatalf("%+v", got)
	}
}

func noRollback() *v1.Instrumentation {
	p, off := testProfile(), false
	p.Spec.Rollout.AutoRevert = &off
	return p
}

// plainPod is a pod of the revision without the agent, created after a revert.
func plainPod(name string, isReady bool, restarts int32) *corev1.Pod {
	p := instrumentedPod(name, "all", restarts)
	delete(p.Labels, v1.LabelInstrumented)
	p.Annotations = map[string]string{v1.AnnotationInstrumentationStatus: "skipped"}
	p.Spec = corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}
	status := corev1.ConditionFalse
	if isReady {
		status = corev1.ConditionTrue
	}
	p.Status.Conditions = []corev1.PodCondition{ready(status, minutesAgo(1))}
	return p
}

func gone(t *testing.T, c client.Client, pods []*corev1.Pod) (n int) {
	t.Helper()
	for _, p := range pods {
		if podGone(t, c, p) {
			n++
		}
	}
	return n
}

func rolloutOf(t *testing.T, healthy, failing int, fail func(string) *corev1.Pod) (all []client.Object, bad []*corev1.Pod) {
	t.Helper()
	for i := range healthy {
		p := instrumentedPod(fmt.Sprintf("orders-abc12-h%d", i), "all", 0)
		p.Status.Conditions = []corev1.PodCondition{ready(corev1.ConditionTrue, minutesAgo(4))}
		all = append(all, p)
	}
	for i := range failing {
		p := fail(fmt.Sprintf("orders-abc12-x%d", i))
		all, bad = append(all, p), append(bad, p)
	}
	return all, bad
}

func crashing(name string) *corev1.Pod { return instrumentedPod(name, "all", 5) }

func TestBlockedPodsOfARolloutAreReplacedAtOnce(t *testing.T) {
	all, bad := rolloutOf(t, 6, 2, func(n string) *corev1.Pod { return pendingPod(n, "all", "ImagePullBackOff", 5) })
	r, c := profileFixture(t, append(all, testProfile())...)
	out := reconcileProfile(t, r, c)
	w := out.Status.Workloads[0]
	if w.State != v1.WorkloadStateReverted || !strings.Contains(w.Reason, "2 of 8 pods failed with the agent; pod orders-abc12-x0: agent init container") {
		t.Fatalf("%+v", w)
	}
	if gone(t, c, bad) != 2 || podGone(t, c, all[0].(*corev1.Pod)) {
		t.Fatal("both blocked pods must go and working ones stay")
	}
	out = reconcileProfile(t, r, c)
	if w := out.Status.Workloads[0]; w.State != v1.WorkloadStateReverted || w.Pods != 6 {
		t.Fatalf("record lost while other pods carry the agent: %+v", w)
	}
	if got := condition(t, out, "Ready"); got.Reason != "AgentCannotStart" {
		t.Fatalf("%+v", got)
	}
}

// A crash is only blamed on the agent once a pod runs without it.
func TestCrashingRolloutIsTestedWithOnePod(t *testing.T) {
	setup := func(t *testing.T) (*InstrumentationReconciler, client.Client, []*corev1.Pod) {
		all, bad := rolloutOf(t, 0, 4, crashing)
		r, c := profileFixture(t, append(all, testProfile())...)
		reconcileProfile(t, r, c)
		if n := gone(t, c, bad); n != 1 {
			t.Fatalf("%d pods replaced at first, want 1", n)
		}
		reconcileProfile(t, r, c) // the replacement is not visible yet
		if n := gone(t, c, bad); n != 1 {
			t.Fatalf("%d pods replaced before the first replacement was seen", n)
		}
		return r, c, bad
	}
	create := func(t *testing.T, c client.Client, p *corev1.Pod) {
		t.Helper()
		if err := c.Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	later := func(r *InstrumentationReconciler) {
		now := r.now()
		r.Now = func() time.Time { return now.Add(2 * time.Minute) }
	}
	t.Run("starting", func(t *testing.T) {
		r, c, bad := setup(t)
		create(t, c, plainPod("orders-abc12-n", false, 0))
		later(r)
		reconcileProfile(t, r, c)
		if n := gone(t, c, bad); n != 1 {
			t.Fatalf("%d pods replaced while the first replacement starts", n)
		}
	})
	t.Run("agent to blame", func(t *testing.T) {
		r, c, bad := setup(t)
		create(t, c, plainPod("orders-abc12-n", true, 0))
		out := reconcileProfile(t, r, c)
		if n := gone(t, c, bad); n != 4 || strings.Contains(out.Status.Workloads[0].Reason, notTheAgent) {
			t.Fatalf("%d replaced: %+v", n, out.Status.Workloads[0])
		}
	})
	t.Run("ready between crashes", func(t *testing.T) {
		all, bad := rolloutOf(t, 0, 3, func(n string) *corev1.Pod {
			p := crashing(n)
			p.Status.Conditions = []corev1.PodCondition{ready(corev1.ConditionTrue, minutesAgo(1))}
			return p
		})
		r, c := profileFixture(t, append(all, testProfile(), plainPod("orders-abc12-n", true, 0))...)
		reconcileProfile(t, r, c)
		if n := gone(t, c, bad); n != 1 {
			t.Fatalf("%d serving pods replaced at once", n)
		}
	})
	t.Run("application to blame", func(t *testing.T) {
		r, c, bad := setup(t)
		create(t, c, plainPod("orders-abc12-n", false, 5))
		var out *v1.Instrumentation
		for range 3 {
			later(r)
			out = reconcileProfile(t, r, c)
		}
		w := out.Status.Workloads[0]
		if n := gone(t, c, bad); n != 1 || strings.Count(w.Reason, notTheAgent) != 1 {
			t.Fatalf("%d replaced: %+v", n, w)
		}
		if got := condition(t, out, "Ready"); got.Status != metav1.ConditionFalse || !strings.Contains(got.Message, "probably not the cause") {
			t.Fatalf("%+v", got)
		}
	})
}

func TestRolloutIsNotRevertedWithoutGoodReason(t *testing.T) {
	proven := instrumentedPod("orders-abc12-old", "all", 0)
	proven.Status.StartTime = minutesAgo(45)
	proven.Status.Conditions = []corev1.PodCondition{ready(corev1.ConditionTrue, minutesAgo(44))}
	bare := crashing("tool")
	bare.OwnerReferences = nil
	few, _ := rolloutOf(t, 9, 1, crashing)
	half, _ := rolloutOf(t, 1, 1, crashing)
	for name, objects := range map[string][]client.Object{
		"one pod of ten":                few,
		"the revision has run well":     append([]client.Object{proven}, half...),
		"pods without the agent crash":  append([]client.Object{plainPod("orders-abc12-n", false, 6)}, half...),
		"nothing would create it again": {bare},
		"the trial of the pod is over":  {func() *corev1.Pod { p := crashing("orders-abc12-l"); p.Status.StartTime = minutesAgo(200); return p }()},
	} {
		t.Run(name, func(t *testing.T) {
			r, c := profileFixture(t, append([]client.Object{testProfile()}, objects...)...)
			out := reconcileProfile(t, r, c)
			for _, w := range out.Status.Workloads {
				if w.State == v1.WorkloadStateReverted {
					t.Fatalf("%+v", w)
				}
			}
			for _, o := range objects {
				if podGone(t, c, o.(*corev1.Pod)) {
					t.Fatalf("%s was removed", o.GetName())
				}
			}
		})
	}
}

// Eviction deletes a bare canary pod for good, and with it the application.
func TestBareCanaryIsNotRemoved(t *testing.T) {
	bare := instrumentedPod("tool", "canary", 5)
	bare.OwnerReferences = nil
	r, c := profileFixture(t, testProfile(), bare)
	out := reconcileProfile(t, r, c)
	if out.Status.Workloads[0].State != v1.WorkloadStateReverted || podGone(t, c, bare) {
		t.Fatalf("%+v gone=%v", out.Status.Workloads[0], podGone(t, c, bare))
	}
}
