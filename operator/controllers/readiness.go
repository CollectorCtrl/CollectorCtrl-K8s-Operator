// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package controllers

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/collectorctrl/collectorctrl/internal/instrument"
	"github.com/collectorctrl/collectorctrl/internal/otelconfig"
	"github.com/collectorctrl/collectorctrl/internal/readiness"
	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
	"github.com/collectorctrl/collectorctrl/pkg/opamp"
)

// maxReadinessWorkloads bounds one readiness message.
const maxReadinessWorkloads = 2000

// DefaultReadinessExclusions are namespaces never scanned for applications.
var DefaultReadinessExclusions = []string{"kube-system", "kube-public", "kube-node-lease"}

// Readiness builds the instrumentation readiness report: for every
// application workload, which language it runs, which APM agents are loaded
// or requested, which injector webhooks select it, and which launcher
// variables an injector would have to merge with. It reads Kubernetes objects
// only. It never reads Secrets or contacts an image registry.
func (o *ClusterObserver) Readiness(ctx context.Context) (opamp.InstrumentationReadiness, error) {
	r := o.Monitors
	rep := opamp.InstrumentationReadiness{
		Source: "kubernetes-api", ObservedAt: time.Now().UTC(), ClusterID: r.ClusterID, ClusterName: o.clusterName(),
		RegistryChecked: false, Injectors: []readiness.Injector{}, Workloads: []opamp.ReadinessWorkload{}, Summary: map[string]int{},
	}

	// Cluster-scoped reads go to the API server directly: they are small, run
	// every few minutes, and must fail softly in namespace-scoped installs.
	reader := o.APIReader
	if reader == nil {
		reader = r.Client
	}
	nsLabels, nsAnnotations := map[string]map[string]string{}, map[string]map[string]string{}
	var namespaces corev1.NamespaceList
	nsErr := reader.List(ctx, &namespaces)
	if nsErr == nil {
		for _, ns := range namespaces.Items {
			nsLabels[ns.Name], nsAnnotations[ns.Name] = ns.Labels, ns.Annotations
		}
	}
	var hooks admissionv1.MutatingWebhookConfigurationList
	if err := reader.List(ctx, &hooks); err == nil && nsErr == nil {
		rep.InjectorsChecked = true
		rep.Injectors = readiness.ClassifyWebhooks(hooks.Items)
	}

	podsByOwner, err := o.podsByOwner(ctx)
	if err != nil {
		return rep, err
	}
	var profiles []v1.Instrumentation
	rep.AutoInstrumentation = &opamp.AutoInstrumentation{Enabled: o.InstrumentationEnabled}
	if o.InstrumentationEnabled {
		var list v1.InstrumentationList
		if err := r.List(ctx, &list); err == nil {
			profiles = list.Items
			rep.AutoInstrumentation.ProfilesChecked = true
			rep.AutoInstrumentation.ProfileCount = len(profiles)
			rep.AutoInstrumentation.Profiles = profileStates(profiles, o.OperatorNamespace)
		}
	}
	excluded := map[string]bool{}
	for _, ns := range o.ReadinessExclude {
		excluded[ns] = true
	}

	add := func(obj client.Object, kind string, tmpl corev1.PodTemplateSpec) {
		ns := obj.GetNamespace()
		if excluded[ns] {
			return
		}
		in := readiness.Input{
			Template: tmpl, WorkloadAnnotations: obj.GetAnnotations(), NamespaceLabels: nsLabels[ns], NamespaceAnnotations: nsAnnotations[ns],
			Injectors: rep.Injectors, InjectorsChecked: rep.InjectorsChecked,
			Lookup: func(name, key string) (string, bool) {
				cm := &corev1.ConfigMap{}
				if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, cm); err != nil {
					return "", false
				}
				v, ok := cm.Data[key]
				return v, ok
			},
			LookupAll: func(name string) (map[string]string, bool) {
				cm := &corev1.ConfigMap{}
				if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, cm); err != nil {
					return nil, false
				}
				return cm.Data, true
			},
		}
		pods := podsByOwner[obj.GetUID()]
		pod, containers := analyseWorkload(in, pods)
		if len(containers) == 0 {
			return // collectors and other infrastructure only
		}
		stack, source := stackOf(&v1.CollectorMonitor{}, obj)
		w := opamp.ReadinessWorkload{Namespace: ns, Kind: kind, Name: obj.GetName(), UID: string(obj.GetUID()),
			Stack: stack, StackSource: source, Containers: containers}
		if pod != nil {
			w.Pod = pod.Name
		}
		if o.InstrumentationEnabled {
			w.Instrumentation = instrumentationState(tmpl, pods, profiles, ns, kind, obj.GetName())
			if rep.InjectorsChecked {
				noteMissed(w.Instrumentation, tmpl.Labels, pods, readiness.OwnInjector(rep.Injectors), nsLabels[ns])
			}
			addEvidence(w.Instrumentation, pods, profiles, ns, kind, obj.GetName())
			noteNextProfile(w.Instrumentation, instrument.ProfileFor(tmpl.Annotations, ns, o.OperatorNamespace, profiles))
			notePartialCoverage(containers, w.Instrumentation)
		}
		verdicts := make([]string, 0, len(containers))
		for _, c := range containers {
			verdicts = append(verdicts, c.Verdict)
		}
		w.Verdict = readiness.Worst(verdicts...)
		rep.Workloads = append(rep.Workloads, w)
	}

	var deps appsv1.DeploymentList
	if err := r.List(ctx, &deps); err != nil {
		return rep, err
	}
	for i := range deps.Items {
		add(&deps.Items[i], "Deployment", deps.Items[i].Spec.Template)
	}
	var sts appsv1.StatefulSetList
	if err := r.List(ctx, &sts); err != nil {
		return rep, err
	}
	for i := range sts.Items {
		add(&sts.Items[i], "StatefulSet", sts.Items[i].Spec.Template)
	}
	var ds appsv1.DaemonSetList
	if err := r.List(ctx, &ds); err != nil {
		return rep, err
	}
	for i := range ds.Items {
		add(&ds.Items[i], "DaemonSet", ds.Items[i].Spec.Template)
	}

	sort.Slice(rep.Workloads, func(i, j int) bool {
		a, b := rep.Workloads[i], rep.Workloads[j]
		return a.Namespace+"/"+a.Kind+"/"+a.Name < b.Namespace+"/"+b.Kind+"/"+b.Name
	})
	for _, w := range rep.Workloads {
		rep.Summary[w.Verdict]++
	}
	if len(rep.Workloads) > maxReadinessWorkloads {
		rep.Workloads, rep.Truncated = rep.Workloads[:maxReadinessWorkloads], true
	}
	for _, w := range rep.Workloads {
		for _, key := range o.NamespaceLabels {
			value, ok := nsLabels[w.Namespace][key]
			if !ok {
				continue
			}
			if rep.NamespaceLabels == nil {
				rep.NamespaceLabels = map[string]map[string]string{}
			}
			if rep.NamespaceLabels[w.Namespace] == nil {
				rep.NamespaceLabels[w.Namespace] = map[string]string{}
			}
			rep.NamespaceLabels[w.Namespace][key] = value
		}
	}
	return rep, nil
}

// maxNamespaceLabels bounds what every namespace adds to the report.
const maxNamespaceLabels = 10

// NamespaceLabelKeys reads the comma-separated label keys to send with each
// namespace. rejected holds those that are no label key or are too many.
func NamespaceLabelKeys(configured string) (keys, rejected []string) {
	for _, key := range strings.Split(configured, ",") {
		key = strings.TrimSpace(key)
		switch {
		case key == "" || slices.Contains(keys, key):
		case len(validation.IsQualifiedName(key)) > 0 || len(keys) == maxNamespaceLabels:
			rejected = append(rejected, key)
		default:
			keys = append(keys, key)
		}
	}
	return keys, rejected
}

// profileStates lists the profiles with the conditions of their status. Of the
// endpoint only scheme, host and port leave the cluster.
func profileStates(profiles []v1.Instrumentation, operatorNamespace string) []opamp.InstrumentationProfile {
	out := make([]opamp.InstrumentationProfile, 0, len(profiles))
	for i := range profiles {
		p := &profiles[i]
		s := opamp.InstrumentationProfile{Namespace: p.Namespace, Name: p.Name, Default: p.Namespace == operatorNamespace && p.Name == instrument.DefaultProfileName,
			Endpoint: otelconfig.PublicEndpoint(p.Spec.Exporter.Endpoint), Protocol: p.Spec.Exporter.Protocol,
			MaxRestarts: int(p.MaxRestartsOrDefault()), AutoRevert: p.AutoRevertEnabled(), RolloutAutoRevert: p.RolloutRevertEnabled(), Pods: int(p.Status.PodsInstrumented)}
		if s.Protocol == "" {
			s.Protocol = "http/protobuf"
		}
		// A status about an earlier version of the profile says nothing about this one.
		if p.Status.ObservedGeneration == p.Generation {
			for _, c := range p.Status.Conditions {
				s.Conditions = append(s.Conditions, opamp.ProfileCondition{Type: c.Type, Status: string(c.Status), Reason: c.Reason, Message: c.Message, Since: utc(&c.LastTransitionTime)})
			}
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Namespace+"/"+out[i].Name < out[j].Namespace+"/"+out[j].Name })
	return out
}

// addEvidence says since when the state holds and how the pods with the agent
// do: what a person needs to promote a canary, or to find out why it failed.
func addEvidence(st *opamp.InstrumentationState, pods []corev1.Pod, profiles []v1.Instrumentation, ns, kind, name string) {
	if st == nil {
		return
	}
	with, without := splitRunning(pods)
	var agents []*corev1.Pod
	for i := range with {
		p := &with[i]
		agents = append(agents, p)
		if podReady(p) {
			st.ReadyPods++
		}
		for _, cs := range instrumentedStatuses(p) {
			st.Restarts += int(cs.RestartCount)
		}
	}
	// The state is about the pods with the agent; a reverted one about the newest pod.
	subject := newest(with)
	if subject == nil || st.State == v1.WorkloadStateReverted {
		subject = newest(append(append([]corev1.Pod(nil), with...), without...))
	}
	if subject != nil {
		st.Revision = instrument.OwnerOf(subject).Revision
	}
	exit := lastExit(agents...)
	for i := range profiles {
		if profiles[i].Namespace+"/"+profiles[i].Name != st.Profile {
			continue
		}
		for _, w := range profiles[i].Status.Workloads {
			if w.Namespace == ns && w.Kind == kind && w.Name == name && w.Revision == st.Revision && w.State == st.State {
				st.Since = utc(w.LastTransition)
				if w.State == v1.WorkloadStateReverted {
					exit = w.LastExit
				}
			}
		}
	}
	if exit != nil {
		st.LastExit = &opamp.ContainerExit{Container: exit.Container, Reason: exit.Reason, ExitCode: exit.ExitCode, FinishedAt: utc(exit.FinishedAt)}
	}
}

// utc makes a report's content independent of the operator's time zone.
func utc(t *metav1.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// podsByOwner indexes pods by their workload's UID (Deployment through its
// ReplicaSets), listing pods and ReplicaSets once per scan.
func (o *ClusterObserver) podsByOwner(ctx context.Context) (map[types.UID][]corev1.Pod, error) {
	r := o.Monitors
	var replicas appsv1.ReplicaSetList
	if err := r.List(ctx, &replicas); err != nil {
		return nil, err
	}
	rsOwner := map[types.UID]types.UID{}
	for _, rs := range replicas.Items {
		if owner := metav1.GetControllerOf(&rs); owner != nil && owner.Kind == "Deployment" {
			rsOwner[rs.UID] = owner.UID
		}
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods); err != nil {
		return nil, err
	}
	out := map[types.UID][]corev1.Pod{}
	for _, p := range pods.Items {
		owner := metav1.GetControllerOf(&p)
		if owner == nil {
			continue
		}
		uid := owner.UID
		if d, ok := rsOwner[uid]; ok {
			uid = d
		}
		out[uid] = append(out[uid], p)
	}
	return out, nil
}

// newest picks the most recently created pod, with the name as tie-breaker.
func newest(pods []corev1.Pod) *corev1.Pod {
	var best *corev1.Pod
	for i := range pods {
		p := &pods[i]
		if best == nil || p.CreationTimestamp.After(best.CreationTimestamp.Time) ||
			(p.CreationTimestamp.Equal(&best.CreationTimestamp) && p.Name > best.Name) {
			best = p
		}
	}
	return best
}

// splitRunning separates the running, non-terminating pods that carry this
// operator's agent from those that do not.
func splitRunning(pods []corev1.Pod) (with, without []corev1.Pod) {
	for _, p := range pods {
		switch {
		case p.Status.Phase != corev1.PodRunning || p.DeletionTimestamp != nil:
		case p.Labels[v1.LabelInstrumented] != "":
			with = append(with, p)
		default:
			without = append(without, p)
		}
	}
	return with, without
}

// analyseWorkload analyses the pod that describes the workload best and
// returns it: the newest running one, except that a pod with this operator's
// agent (a canary, for example) comes before those without. A pod of another
// revision only does so while the newest pod and the template load no agent:
// together with theirs, its agent would look like two agents in one process. A
// conflict in a pod without our agent is never hidden.
func analyseWorkload(in readiness.Input, pods []corev1.Pod) (*corev1.Pod, []readiness.Container) {
	with, without := splitRunning(pods)
	current := newest(append(append([]corev1.Pod(nil), with...), without...))
	in.Pod = current
	containers := readiness.Analyze(in)
	if len(with) == 0 {
		return current, containers
	}
	if current.Labels[v1.LabelInstrumented] == "" {
		var same []corev1.Pod
		for _, p := range with {
			if instrument.OwnerOf(&p) == instrument.OwnerOf(current) {
				same = append(same, p)
			}
		}
		switch {
		case len(same) > 0:
			in.Pod = newest(same)
		case hasAgent(containers):
			return current, containers
		default:
			in.Pod = newest(with)
		}
		containers = readiness.Analyze(in)
	}
	if plain := newest(without); plain != nil && !hasConflict(containers) {
		other := in
		other.Pod = plain
		if found := readiness.Analyze(other); hasConflict(found) {
			return plain, found
		}
	}
	return in.Pod, containers
}

func hasAgent(containers []readiness.Container) bool {
	for _, c := range containers {
		if len(c.Agents) > 0 {
			return true
		}
	}
	return false
}

func hasConflict(containers []readiness.Container) bool {
	for _, c := range containers {
		if c.Verdict == readiness.VerdictConflict {
			return true
		}
	}
	return false
}

// noteMissed explains why pods that ask for the agent have none, not even a
// note from the webhook: it does not cover their namespace, or nobody answered
// when they were created. Nothing makes up for the latter but a restart.
func noteMissed(st *opamp.InstrumentationState, template map[string]string, pods []corev1.Pod, own *readiness.Injector, namespace map[string]string) {
	if st == nil || st.State != statePending {
		return
	}
	if own == nil {
		st.State, st.Reason = stateSkipped, "webhook_missing: the auto-instrumentation webhook is not registered in the cluster; upgrade or reinstall the operator's chart"
		return
	}
	if !own.Covers(namespace, template) {
		st.State, st.Reason = stateSkipped, "namespace_excluded: the webhook leaves this namespace out (instrumentation.excludeNamespaces)"
		return
	}
	missed := 0
	_, without := splitRunning(pods)
	for _, p := range without {
		if instrument.ModeOf(p.Labels) == st.Requested && p.Annotations[v1.AnnotationInstrumentationStatus] == "" && p.CreationTimestamp.After(own.Since()) {
			missed++
		}
	}
	if missed > 0 {
		st.Reason = fmt.Sprintf("missed: %d of %d running pods were created while no webhook pod answered and run without the agent; restart them to add it", missed, st.RunningPods)
	}
}

// noteNextProfile says when pods get another profile at their next restart,
// because one was created or deleted since they started.
func noteNextProfile(st *opamp.InstrumentationState, next string) {
	if st == nil || st.Requested == "" || st.Pods == 0 || st.Profile == "" || st.Profile == next ||
		(st.State != v1.WorkloadStateRolled && st.State != v1.WorkloadStateCanary) {
		return
	}
	if st.Reason != "" {
		st.Reason += "; "
	}
	st.Reason += "pods that restart get the profile " + next + " instead of " + st.Profile
}

// instrumentationState summarises CollectorCtrl's own Java auto-instrumentation
// for a workload: what the template asks for, how many of the running pods
// carry the agent, and why the others do not.
//
// Servers accept only the five states below. "rolled-out" is read as "all pods
// carry the agent", so it is used only when that is true. Anything partial is
// "pending" (a restart completes it) or "skipped" (Reason says what to do).
func instrumentationState(tmpl corev1.PodTemplateSpec, pods []corev1.Pod, profiles []v1.Instrumentation, ns, kind, name string) *opamp.InstrumentationState {
	with, without := splitRunning(pods)
	st := &opamp.InstrumentationState{Requested: instrument.ModeOf(tmpl.Labels), Pods: len(with), RunningPods: len(with) + len(without)}
	if st.Requested == "" && st.Pods == 0 {
		return nil
	}
	if p := newest(with); p != nil {
		st.Profile = p.Annotations[v1.AnnotationInstrumentation]
	}
	revision := ""
	if p := newest(append(append([]corev1.Pod(nil), with...), without...)); p != nil {
		revision = instrument.OwnerOf(p).Revision
	}
	for _, p := range profiles {
		if w, ok := p.Reverted(ns, kind, name, revision); ok && revision != "" {
			st.State, st.Reason, st.Profile = v1.WorkloadStateReverted, w.Reason, p.Namespace+"/"+p.Name
			return st
		}
	}

	coverage := fmt.Sprintf("%d of %d running pods carry the agent", st.Pods, st.RunningPods)
	code, text := skipReason(st.Requested, without)
	switch {
	case st.Requested == "":
		st.State = stateSkipped
		st.Reason = "removing: the workload no longer asks for the agent, but " + coverage + "; restart the rollout, or delete these pods, to remove it"
	case st.Pods == st.RunningPods && st.Pods > 0 && st.Requested == v1.InstrumentModeAll:
		st.State = v1.WorkloadStateRolled
	case st.Pods > 0 && st.Requested == v1.InstrumentModeCanary:
		st.State = v1.WorkloadStateCanary
		if len(without) > 0 {
			st.Reason = coverage
		}
	case code != "" && st.Pods > 0:
		st.State, st.Reason = stateSkipped, code+": "+coverage+"; "+text
	case code != "":
		st.State, st.Reason = stateSkipped, code+": "+text
	default:
		st.State = statePending // opted in; pods get the agent when they are created
		if st.Pods > 0 {
			st.Reason = coverage + "; the others get it when they restart"
		}
	}
	return st
}

// Rollout states without a counterpart in the Instrumentation status.
const (
	statePending = "pending"
	stateSkipped = "skipped"
)

// skipReason tells why the newest pod that asked for the agent in the
// workload's current mode did not get it. Pods from before the opt-in, or from
// before a canary was promoted, only wait for their restart.
func skipReason(requested string, without []corev1.Pod) (code, text string) {
	var asked []corev1.Pod
	for _, p := range without {
		if instrument.ModeOf(p.Labels) == requested {
			asked = append(asked, p)
		}
	}
	p := newest(asked)
	if p == nil || p.Annotations[v1.AnnotationInstrumentationStatus] != stateSkipped {
		return "", ""
	}
	code, text, found := strings.Cut(p.Annotations[v1.AnnotationInstrumentationReason], ": ")
	if !found {
		return "unknown", code
	}
	if code == instrument.CodeCanaryPresent {
		return "", "" // the canary is starting or was just replaced
	}
	return code, text
}

// notePartialCoverage says in the findings that the described pod is not the
// whole workload. The verdict stays: servers show the telemetry route of
// instrumented workloads only, and this one sends data already.
func notePartialCoverage(containers []readiness.Container, st *opamp.InstrumentationState) {
	if st == nil || st.Pods == 0 || st.Pods == st.RunningPods {
		return
	}
	f := readiness.Finding{Code: readiness.CodePartialCoverage, Severity: readiness.SeverityInfo,
		Subject: fmt.Sprintf("%d/%d", st.Pods, st.RunningPods),
		Message: fmt.Sprintf("%d of %d running pods carry the OpenTelemetry Java agent", st.Pods, st.RunningPods)}
	if st.Requested == v1.InstrumentModeAll {
		f.Severity = readiness.SeverityWarning
	}
	for i := range containers {
		c := &containers[i]
		loaded := false
		for _, a := range c.Agents {
			loaded = loaded || (a.Injected && a.Language == readiness.LangJava && a.Vendor == "opentelemetry")
		}
		if loaded {
			c.Findings, c.Reasons = append(c.Findings, f), append(c.Reasons, f.Message)
		}
	}
}
