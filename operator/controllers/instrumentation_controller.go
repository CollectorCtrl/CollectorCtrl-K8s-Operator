// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package controllers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/collectorctrl/collectorctrl/internal/instrument"
	"github.com/collectorctrl/collectorctrl/internal/readiness"
	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
)

// InstrumentationReconciler keeps Instrumentation status current: which
// workload revisions use the profile, how many pods carry the agent, and
// whether a canary failed. A canary pod that the agent keeps from starting, or
// that restarts too often early in its life, reverts its workload revision: the
// revert is recorded in status (the webhook then skips that revision) and,
// unless the profile says otherwise, the pod is evicted so its replacement
// starts without the agent. Full rollouts are guarded too, see guardRollout.
type InstrumentationReconciler struct {
	client.Client
	// OperatorNamespace holds the default profile (default: POD_NAMESPACE).
	OperatorNamespace string
	// Now is overridable in tests.
	Now func() time.Time
	// tried is when a crashing pod of a reverted rollout was last replaced to
	// see whether it runs without the agent. Only the reconcile loop uses it.
	tried map[string]time.Time
}

const (
	instrumentationRequeue = 2 * time.Minute
	// unsettledRequeue applies while a pod is not Ready or its eviction is
	// refused: deadlines pass and budgets recover without any pod event.
	unsettledRequeue = 30 * time.Second
)

// Reconcile implements reconcile.Reconciler.
func (r *InstrumentationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithName("instrumentation")
	profile := &v1.Instrumentation{}
	if err := r.Get(ctx, req.NamespacedName, profile); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.MatchingLabels{v1.LabelInstrumented: readiness.LangJava}); err != nil {
		return ctrl.Result{}, err
	}
	ref := profile.Namespace + "/" + profile.Name
	var mine []corev1.Pod
	for _, p := range pods.Items {
		if p.Annotations[v1.AnnotationInstrumentation] == ref {
			mine = append(mine, p)
		}
	}

	status, reverts, failing, blocked := r.rollUp(ctx, profile, mine)
	ready := metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "Active", ObservedGeneration: profile.Generation,
		Message:            fmt.Sprintf("%d pods instrumented across %d workload revisions", status.PodsInstrumented, len(status.Workloads)),
		LastTransitionTime: metav1.NewTime(r.now()),
	}
	rejected, err := r.rejectedPods(ctx, profile, status)
	if err != nil {
		return ctrl.Result{}, err
	}
	takesOver, err := r.takesOver(ctx, ref, pods.Items)
	if err != nil {
		return ctrl.Result{}, err
	}
	blame, others := splitReverts(profile, status, mine)
	blocked = append(blocked, blame...)
	invalid := instrument.ValidateProfile(profile)
	switch {
	case invalid != nil:
		// The webhook skips every pod that uses this profile (profile_invalid).
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, "InvalidProfile", invalid.Error()
	case len(rejected) > 0:
		ready.Status, ready.Reason = metav1.ConditionFalse, "PodsNotCreated"
		ready.Message += "; " + firstOf(rejected)
	case len(blocked) > 0:
		// Before PodsFailing: this one is up to the profile, not to an application.
		ready.Status, ready.Reason = metav1.ConditionFalse, "AgentCannotStart"
		ready.Message += "; " + firstOf(blocked)
	case len(failing) > 0:
		ready.Status, ready.Reason = metav1.ConditionFalse, "PodsFailing"
		ready.Message += "; " + firstOf(failing)
	case len(others) > 0:
		ready.Message += "; reverted: " + firstOf(others)
	}
	status.Conditions = []metav1.Condition{ready}
	if len(takesOver) > 0 {
		status.Conditions = append(status.Conditions, metav1.Condition{
			Type: v1.ConditionTakesOver, Status: metav1.ConditionTrue, Reason: "AtNextRestart", ObservedGeneration: profile.Generation,
			Message: "pods that restart get this profile instead of the one they run with: " + firstOf(takesOver), LastTransitionTime: ready.LastTransitionTime,
		})
	}
	for i := range status.Conditions {
		c := &status.Conditions[i]
		if old := meta.FindStatusCondition(profile.Status.Conditions, c.Type); old != nil && old.Status == c.Status {
			c.LastTransitionTime = old.LastTransitionTime
		}
	}
	status.ObservedGeneration = profile.Generation

	// Status first: the webhook reads the revert from status, so it must be
	// persisted before the failing pod is deleted and a replacement admitted.
	// A merge patch cannot hit a resourceVersion conflict from a stale cache.
	if !statusEqual(profile.Status, status) {
		original := profile.DeepCopy()
		profile.Status = status
		if err := r.Status().Patch(ctx, profile, client.MergeFrom(original)); err != nil {
			log.Error(err, "instrumentation status not written; reverts are not applied until it is")
			return ctrl.Result{}, err
		}
	}
	var failed []error
	unsettled := false
	for i := range reverts {
		rv := &reverts[i]
		what, remove := "canary reverted", profile.AutoRevertEnabled()
		if rv.full {
			what, remove = "failing pod of a reverted rollout", true
		}
		// Nothing would create a bare pod again.
		remove = remove && metav1.GetControllerOf(&rv.pod) != nil
		log.Info(what, "workload", rv.workload.Kind+"/"+rv.workload.Name, "namespace", rv.pod.Namespace, "pod", rv.pod.Name, "reason", rv.reason, "deletePod", remove)
		if remove {
			switch err := r.removePod(ctx, &rv.pod); {
			case apierrors.IsTooManyRequests(err):
				unsettled = true
				log.Info("reverted pod is Ready and protected by a PodDisruptionBudget; trying again later", "namespace", rv.pod.Namespace, "pod", rv.pod.Name, "detail", err.Error())
			case err != nil:
				failed = append(failed, fmt.Errorf("remove reverted pod %s/%s: %w", rv.pod.Namespace, rv.pod.Name, err))
			}
		}
	}
	if len(failed) > 0 {
		return ctrl.Result{}, errors.Join(failed...)
	}
	for i := range mine {
		unsettled = unsettled || !podReady(&mine[i])
	}
	if unsettled {
		return ctrl.Result{RequeueAfter: unsettledRequeue}, nil
	}
	return ctrl.Result{RequeueAfter: instrumentationRequeue}, nil
}

// removePod evicts a pod, so a PodDisruptionBudget is respected while the pod
// serves traffic. A budget only counts Ready pods, but by default it also
// refuses to evict a pod that is not Ready when the budget is already short,
// which would keep a crash-looping single replica for ever. Deleting such a
// pod costs the budget nothing, so that is what happens when eviction fails.
func (r *InstrumentationReconciler) removePod(ctx context.Context, pod *corev1.Pod) error {
	err := r.SubResource("eviction").Create(ctx, pod, &policyv1.Eviction{
		ObjectMeta:    metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace},
		DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}},
	})
	if err != nil && !apierrors.IsNotFound(err) && !podReady(pod) {
		// The resource version makes sure the pod has not become Ready since.
		err = r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion})
	}
	return client.IgnoreNotFound(err)
}

type revert struct {
	pod      corev1.Pod
	full     bool // of a full rollout, not a canary
	workload instrument.Workload
	reason   string
}

// rollUp computes the new status from the profile's pods, carrying reverted
// revisions forward while any pod of the workload still asks for the agent.
// It also returns the canary pods to remove, one line per workload revision
// with an instrumented pod in trouble, and one per revision whose agent cannot
// start.
func (r *InstrumentationReconciler) rollUp(ctx context.Context, profile *v1.Instrumentation, pods []corev1.Pod) (v1.InstrumentationStatus, []revert, []string, []string) {
	type key struct{ ns, kind, name, rev string }
	groups := map[key]*v1.InstrumentedWorkload{}
	previous := map[key]v1.InstrumentedWorkload{}
	for _, w := range profile.Status.Workloads {
		previous[key{w.Namespace, w.Kind, w.Name, w.Revision}] = w
	}
	// The cache lists in random order; reasons name the first failing pod.
	sort.Slice(pods, func(i, j int) bool {
		return pods[i].Namespace+"/"+pods[i].Name < pods[j].Namespace+"/"+pods[j].Name
	})
	var reverts []revert
	troubles, blocks := map[key]string{}, map[key]string{}
	now := metav1.NewTime(r.now())
	total := int32(0)
	full := map[key][]*corev1.Pod{} // running pods of full rollouts
	for i := range pods {
		p := &pods[i]
		canary := p.Annotations[v1.AnnotationInstrumentationMode] == v1.InstrumentModeCanary
		failedAt, agentFailed := failedInAgentInit(p)
		// An old failed Job pod says nothing about the profile today, but its
		// canary revert must last as long as the Job may create pods.
		agentFailed = agentFailed && (canary || now.Sub(failedAt) < recentFailure)
		finished := p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
		if p.DeletionTimestamp != nil || (finished && !agentFailed) {
			continue
		}
		w := instrument.OwnerOf(p)
		if rev := p.Annotations[v1.AnnotationInstrumentationRevision]; rev != "" {
			w.Revision = rev
		}
		k := key{p.Namespace, w.Kind, w.Name, w.Revision}
		g := groups[k]
		if g == nil {
			g = &v1.InstrumentedWorkload{Namespace: p.Namespace, Kind: w.Kind, Name: w.Name, Revision: w.Revision, Mode: v1.InstrumentModeCanary, State: v1.WorkloadStateCanary}
			if prev, ok := previous[k]; ok {
				g.State, g.LastTransition = prev.State, prev.LastTransition
				if prev.State == v1.WorkloadStateReverted {
					g.Reason, g.LastExit, g.ProfileGeneration = prev.Reason, prev.LastExit, prev.ProfileGeneration
				}
			}
			groups[k] = g
		}
		if !finished {
			g.Pods++
			total++
		}
		if p.Annotations[v1.AnnotationInstrumentationMode] == v1.InstrumentModeAll {
			g.Mode = v1.InstrumentModeAll
			if g.State != v1.WorkloadStateReverted {
				g.State = v1.WorkloadStateRolled
			}
		}
		if finished {
			// The Job creates the next pod itself; this one stays for its logs.
			reason := "pod " + p.Name + ": agent init container failed, so the application never ran"
			switch {
			case g.State == v1.WorkloadStateReverted:
			case canary || (profile.RolloutRevertEnabled() && w.Kind != "Pod"):
				if canary {
					reason = "canary " + reason
				}
				g.State, g.Reason, g.LastTransition, g.ProfileGeneration = v1.WorkloadStateReverted, reason, &now, profile.Generation
				g.LastExit = lastExit(p)
				logf.FromContext(ctx).Info("reverted", "workload", w.Kind+"/"+w.Name, "namespace", p.Namespace, "pod", p.Name, "reason", g.Reason, "deletePod", false)
			case troubles[k] == "":
				g.Reason, troubles[k] = reason, reason
			}
			continue
		}
		if canary && g.State == v1.WorkloadStateReverted {
			// Every failing canary of the revision goes, not only the first, and
			// again on each pass until it is gone. A pod that was on trial when
			// the revision was reverted stays on trial. A pod created after the
			// revert was admitted before the webhook could see it: it goes even
			// when it has not failed.
			since := now.Time
			if g.LastTransition != nil {
				since = g.LastTransition.Time
			}
			reason, failing := r.canaryFailing(ctx, p, profile.MaxRestartsOrDefault(), since)
			if !failing && p.CreationTimestamp.After(since) {
				reason, failing = g.Reason+" (replacement pod admitted before the revert was visible)", true
			}
			if failing {
				reverts = append(reverts, revert{pod: *p, workload: w, reason: reason})
				if troubles[k] == "" {
					troubles[k] = fmt.Sprintf("reverted, but pod %s still runs with the agent", p.Name)
				}
			}
			continue
		}
		if canary {
			if reason, failing := r.canaryFailing(ctx, p, profile.MaxRestartsOrDefault(), now.Time); failing {
				g.State, g.Reason, g.LastTransition, g.ProfileGeneration = v1.WorkloadStateReverted, reason, &now, profile.Generation
				g.LastExit = lastExit(p) // the pod goes, and this with it
				reverts = append(reverts, revert{pod: *p, workload: w, reason: reason})
				troubles[k] = reason
				continue
			}
		}
		if !canary {
			full[k] = append(full[k], p)
		}
		if reason := agentWaiting(p, now.Time); reason != "" && blocks[k] == "" {
			blocks[k] = "pod " + p.Name + reason
			if g.Reason == "" {
				g.Reason = blocks[k]
			}
		}
		if troubles[k] == "" {
			if reason := podTrouble(p, now.Time); reason != "" {
				troubles[k] = reason
				if g.State != v1.WorkloadStateReverted {
					g.Reason = reason
				}
			}
		}
	}
	for k, running := range full {
		remove, trouble := r.guardRollout(ctx, profile, groups[k], running, now)
		for _, p := range remove {
			reverts = append(reverts, revert{pod: *p, full: true, workload: instrument.OwnerOf(p), reason: groups[k].Reason})
		}
		if trouble != "" {
			troubles[k] = trouble
		}
	}
	// Keep reverted revisions that currently have no instrumented pod (the
	// failing pod was deleted): without the record the next pod would be
	// instrumented again. They are dropped once no pod of that revision asks.
	for k, prev := range previous {
		if prev.State != v1.WorkloadStateReverted {
			continue
		}
		if _, ok := groups[k]; ok {
			continue
		}
		if r.revisionStillRequests(prev) {
			prev.Pods = 0
			groups[k] = &prev
		}
	}
	out := v1.InstrumentationStatus{PodsInstrumented: total}
	for _, g := range groups {
		if g.LastTransition == nil {
			g.LastTransition = &now
			if prev, ok := previous[key{g.Namespace, g.Kind, g.Name, g.Revision}]; ok && prev.LastTransition != nil && prev.State == g.State {
				g.LastTransition = prev.LastTransition
			}
		}
		out.Workloads = append(out.Workloads, *g)
	}
	sort.Slice(out.Workloads, func(i, j int) bool {
		a, b := out.Workloads[i], out.Workloads[j]
		return a.Namespace+"/"+a.Kind+"/"+a.Name+"/"+a.Revision < b.Namespace+"/"+b.Kind+"/"+b.Name+"/"+b.Revision
	})
	lines := func(m map[key]string) []string {
		l := make([]string, 0, len(m))
		for k, reason := range m {
			l = append(l, k.ns+"/"+k.kind+"/"+k.name+": "+reason)
		}
		sort.Strings(l)
		return l
	}
	return out, reverts, lines(troubles), lines(blocks)
}

// notTheAgent ends the reason of a reverted rollout whose pods fail without the
// agent as well.
const notTheAgent = "; pods without the agent fail too, so the agent is probably not the cause"

// guardRollout reverts a revision whose pods all get the agent when a fifth of
// them or more fail with it. It returns the pods to replace, and what is wrong
// when that does not help.
//
// A pod that the agent keeps from starting is the agent's fault, so all of them
// are replaced at once. A crash can have other causes, and usually there are no
// pods without the agent to compare with. One failing pod is therefore replaced
// first; the others follow when it is Ready without the agent. When a pod of
// the revision has long been Ready with the agent, crashes are not blamed on it.
func (r *InstrumentationReconciler) guardRollout(ctx context.Context, profile *v1.Instrumentation, g *v1.InstrumentedWorkload, pods []*corev1.Pod, now metav1.Time) (remove []*corev1.Pod, trouble string) {
	if !profile.RolloutRevertEnabled() || g.Kind == "Pod" {
		return nil, ""
	}
	reverted, at := g.State == v1.WorkloadStateReverted, now.Time
	if reverted && g.LastTransition != nil {
		at = g.LastTransition.Time // who was on trial then stays on trial
	}
	var blocked, crashed []*corev1.Pod
	blockedWhy, crashedWhy, proven := "", "", false
	for _, p := range pods {
		if why := agentInitFailing(p, profile.MaxRestartsOrDefault(), now.Time); why != "" {
			blocked = append(blocked, p)
			blockedWhy = cmp.Or(blockedWhy, podRole(p)+why)
		} else if why, failing := r.canaryFailing(ctx, p, profile.MaxRestartsOrDefault(), at); failing {
			crashed = append(crashed, p)
			crashedWhy = cmp.Or(crashedWhy, why)
		} else if podReady(p) && now.Sub(appStart(p)) >= canaryTrial {
			proven = true
		}
	}
	works, fails, settling := false, false, false
	if len(crashed) > 0 {
		works, fails, settling = r.withoutAgent(ctx, crashed[0], profile.MaxRestartsOrDefault(), now.Time)
	}
	appToBlame := fails && !works
	if !reverted {
		failing := len(blocked)
		if !proven && !appToBlame {
			failing += len(crashed)
		}
		if failing == 0 || failing*5 < len(pods) {
			return nil, ""
		}
		g.State, g.LastTransition, g.ProfileGeneration = v1.WorkloadStateReverted, &now, profile.Generation
		g.Reason = fmt.Sprintf("%d of %d pods failed with the agent; %s", failing, len(pods), cmp.Or(blockedWhy, crashedWhy))
		// Of the pods the reason is about; they are replaced next.
		if g.LastExit = lastExit(blocked...); len(blocked) == 0 {
			g.LastExit = lastExit(crashed...)
		}
		logf.FromContext(ctx).Info("rollout reverted", "workload", g.Kind+"/"+g.Name, "namespace", g.Namespace, "revision", g.Revision, "reason", g.Reason)
	}
	g.Reason = strings.TrimSuffix(g.Reason, notTheAgent)
	remove = blocked
	id := g.Namespace + "/" + g.Kind + "/" + g.Name + "/" + g.Revision
	switch {
	case len(crashed) == 0:
	case works:
		// Those that serve between their crashes go one at a time.
		for _, p := range crashed {
			if !podReady(p) {
				remove = append(remove, p)
			} else if !settling {
				remove, settling = append(remove, p), true
			}
		}
	case fails:
		g.Reason += notTheAgent
		return remove, g.Reason
	case !settling && len(blocked) == 0 && now.Sub(r.tried[id]) >= time.Minute:
		// The cache may not have the replacement yet at the next pass, hence tried.
		if r.tried == nil || len(r.tried) > 1024 {
			r.tried = map[string]time.Time{}
		}
		r.tried[id] = now.Time
		remove = append(remove, crashed[0])
	}
	return remove, ""
}

// withoutAgent says how the pods of p's revision without the agent fare: some
// are Ready, some fail, or one is still starting or being replaced.
func (r *InstrumentationReconciler) withoutAgent(ctx context.Context, p *corev1.Pod, maxRestarts int32, now time.Time) (works, fails, settling bool) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(p.Namespace), client.HasLabels{v1.LabelInstrumentJava}); err != nil {
		return false, false, true
	}
	own := instrument.OwnerOf(p)
	for i := range pods.Items {
		s := &pods.Items[i]
		if own.OwnerUID == "" || instrument.OwnerOf(s) != own {
			continue
		}
		switch {
		case s.DeletionTimestamp != nil:
			settling = true
		case s.Labels[v1.LabelInstrumented] != "":
		case podReady(s):
			works = true
		case slices.ContainsFunc(s.Status.ContainerStatuses, func(cs corev1.ContainerStatus) bool {
			return cs.RestartCount >= maxRestarts || crashLooping(cs, now)
		}):
			fails = true
		default:
			settling = true
		}
	}
	return works, fails, settling
}

// splitReverts separates the reverted workloads. blame holds those where the
// agent itself did not start: any other workload would meet the same, so the
// profile is not Ready. That ends when the profile is changed, or when the
// agent starts in some pod after the revert. others failed with a running
// agent, which can be up to the application.
func splitReverts(profile *v1.Instrumentation, status v1.InstrumentationStatus, pods []corev1.Pod) (blame, others []string) {
	var worked time.Time
	for i := range pods {
		for _, cs := range pods[i].Status.InitContainerStatuses {
			if t := cs.State.Terminated; cs.Name == instrument.InitContainerName && t != nil && t.ExitCode == 0 {
				worked = latest(worked, t.FinishedAt.Time)
			}
		}
	}
	for _, w := range status.Workloads {
		if w.State != v1.WorkloadStateReverted {
			continue
		}
		line := w.Namespace + "/" + w.Kind + "/" + w.Name + ": " + w.Reason
		changed := w.ProfileGeneration != 0 && w.ProfileGeneration != profile.Generation
		switch {
		case !strings.Contains(w.Reason, agentInit):
			others = append(others, line)
		case !changed && (w.LastTransition == nil || !worked.After(w.LastTransition.Time)):
			blame = append(blame, line)
		}
	}
	return blame, others
}

// takesOver lists workloads that run with another profile and get this one
// when their pods restart, because a profile was created, deleted or renamed
// since. Workloads that name their profile are not affected.
func (r *InstrumentationReconciler) takesOver(ctx context.Context, ref string, pods []corev1.Pod) ([]string, error) {
	var all v1.InstrumentationList
	if err := r.List(ctx, &all); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for i := range pods {
		p := &pods[i]
		runs := p.Annotations[v1.AnnotationInstrumentation]
		if runs == "" || runs == ref || p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		w := instrument.OwnerOf(p)
		line := p.Namespace + "/" + w.Kind + "/" + w.Name + " (now " + runs + ")"
		if seen[line+w.Revision] {
			continue
		}
		seen[line+w.Revision] = true
		template, err := r.templateOf(ctx, p)
		if err != nil {
			return nil, err
		}
		if template != nil && instrument.ProfileFor(template.Annotations, p.Namespace, r.OperatorNamespace, all.Items) == ref {
			out = append(out, line)
		}
	}
	sort.Strings(out)
	return slices.Compact(out), nil
}

// templateOf returns the pod template a pod was made from; nil when its owner
// is gone or of another kind. The pod itself always names a profile: the
// webhook writes the one it used.
func (r *InstrumentationReconciler) templateOf(ctx context.Context, p *corev1.Pod) (*corev1.PodTemplateSpec, error) {
	owner := metav1.GetControllerOf(p)
	if owner == nil {
		return nil, nil
	}
	key := client.ObjectKey{Namespace: p.Namespace, Name: owner.Name}
	var err error
	var template *corev1.PodTemplateSpec
	switch owner.Kind {
	case "ReplicaSet":
		o := &appsv1.ReplicaSet{}
		err, template = r.Get(ctx, key, o), &o.Spec.Template
	case "StatefulSet":
		o := &appsv1.StatefulSet{}
		err, template = r.Get(ctx, key, o), &o.Spec.Template
	case "DaemonSet":
		o := &appsv1.DaemonSet{}
		err, template = r.Get(ctx, key, o), &o.Spec.Template
	default:
		return nil, nil
	}
	if err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return template, nil
}

// firstOf keeps a condition message short.
func firstOf(items []string) string {
	if len(items) == 1 {
		return items[0]
	}
	return fmt.Sprintf("%s (and %d more)", items[0], len(items)-1)
}

// rejectedPods lists opted-in ReplicaSets of this profile whose pods the API
// server refuses to create. No pod exists then, so nothing else in the status
// shows it. StatefulSets and DaemonSets report this only through events, which
// the operator does not read.
func (r *InstrumentationReconciler) rejectedPods(ctx context.Context, profile *v1.Instrumentation, status v1.InstrumentationStatus) ([]string, error) {
	var sets appsv1.ReplicaSetList
	if err := r.List(ctx, &sets); err != nil {
		return nil, err
	}
	current := &v1.Instrumentation{Status: status}
	var out []string
	for i := range sets.Items {
		rs := &sets.Items[i]
		if instrument.ModeOf(rs.Spec.Template.Labels) == "" || (rs.Spec.Replicas != nil && *rs.Spec.Replicas == 0) {
			continue
		}
		message := ""
		for _, c := range rs.Status.Conditions {
			if c.Type == appsv1.ReplicaSetReplicaFailure && c.Status == corev1.ConditionTrue && c.Reason == "FailedCreate" {
				message = c.Message
			}
		}
		if message == "" {
			continue
		}
		applies, err := r.appliesTo(ctx, profile, rs)
		if err != nil {
			return nil, err
		}
		owner := instrument.OwnerOf(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: rs.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}}})
		// Pods of a reverted revision start without the agent.
		if _, reverted := current.Reverted(rs.Namespace, owner.Kind, owner.Name, owner.Revision); !applies || reverted {
			continue
		}
		if len(message) > 500 {
			message = strings.ToValidUTF8(message[:500], "") + "..."
		}
		out = append(out, fmt.Sprintf("%s/%s/%s: pods cannot be created: %s", rs.Namespace, owner.Kind, owner.Name, message))
	}
	sort.Strings(out)
	return out, nil
}

// appliesTo mirrors the webhook's choice of profile for pods of a ReplicaSet.
func (r *InstrumentationReconciler) appliesTo(ctx context.Context, profile *v1.Instrumentation, rs *appsv1.ReplicaSet) (bool, error) {
	var local v1.InstrumentationList
	if err := r.List(ctx, &local, client.InNamespace(rs.Namespace)); err != nil {
		return false, err
	}
	return instrument.ProfileFor(rs.Spec.Template.Annotations, rs.Namespace, r.OperatorNamespace, local.Items) == profile.Namespace+"/"+profile.Name, nil
}

// revertGrace keeps a fresh revert record even when nothing can be seen
// asking for the agent: the failing pod is terminating and its replacement is
// not in the cache yet.
const revertGrace = 15 * time.Minute

// revisionStillRequests reports whether the reverted workload revision still
// exists and asks for the agent, in which case the record must stay or the
// next pod would be instrumented again. It decides from the owning object
// (the ReplicaSet with that pod-template-hash, or the StatefulSet/DaemonSet),
// not from pods, which come and go.
func (r *InstrumentationReconciler) revisionStillRequests(w v1.InstrumentedWorkload) bool {
	if w.LastTransition != nil && r.now().Sub(w.LastTransition.Time) < revertGrace {
		return true
	}
	ctx := context.Background()
	switch w.Kind {
	case "Deployment":
		var sets appsv1.ReplicaSetList
		if err := r.List(ctx, &sets, client.InNamespace(w.Namespace), client.MatchingLabels{"pod-template-hash": w.Revision}); err != nil {
			return true // be conservative: keep the revert
		}
		for i := range sets.Items {
			rs := &sets.Items[i]
			owner := metav1.GetControllerOf(rs)
			if owner != nil && owner.Kind == "Deployment" && owner.Name == w.Name && instrument.ModeOf(rs.Spec.Template.Labels) != "" {
				return true
			}
		}
		return false
	case "StatefulSet":
		sts := &appsv1.StatefulSet{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: w.Name}, sts); err != nil {
			return !apierrors.IsNotFound(err)
		}
		return instrument.ModeOf(sts.Spec.Template.Labels) != "" && (w.Revision == "" || sts.Status.UpdateRevision == w.Revision || sts.Status.CurrentRevision == w.Revision)
	case "DaemonSet":
		ds := &appsv1.DaemonSet{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: w.Name}, ds); err != nil {
			return !apierrors.IsNotFound(err)
		}
		return instrument.ModeOf(ds.Spec.Template.Labels) != ""
	}
	// Other owners (ReplicaSet, Job, bare Pod): keep while a pod of it exists.
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(w.Namespace), client.HasLabels{v1.LabelInstrumentJava}); err != nil {
		return true
	}
	for i := range pods.Items {
		o := instrument.OwnerOf(&pods.Items[i])
		if o.Kind == w.Kind && o.Name == w.Name && (w.Revision == "" || o.Revision == w.Revision) {
			return true
		}
	}
	return false
}

// How long an instrumented pod may take, and how long a canary is on trial.
const (
	// startErrorDeadline is how long a container may stay in an image pull or
	// configuration error. It covers about five pull attempts, so a registry
	// hiccup does not count.
	startErrorDeadline = 3 * time.Minute
	// reportDelay is how long the agent may stay in such an error before the
	// profile says so. Nothing is reverted yet.
	reportDelay = 30 * time.Second
	// agentInitDeadline bounds the agent init container without any error: it
	// copies one file, so all that can take minutes is a hanging image pull.
	agentInitDeadline = 10 * time.Minute
	// readyDeadline is how long an application may run without ever being Ready.
	readyDeadline = 15 * time.Minute
	// canaryTrial is how long after its containers start a canary is judged by
	// restarts. Later restarts are not blamed on the agent.
	canaryTrial = 30 * time.Minute
	// shortRun is the run time after which the kubelet resets the restart
	// back-off. Two shorter runs in a row are a crash loop.
	shortRun = 10 * time.Minute
	// recentFailure is how long a failure counts as current. A container that
	// fails twice within it is in trouble, although the kubelet never backs off.
	recentFailure = time.Hour
)

// agentInit is in every reason that blames the agent's own container, also in
// records written by 0.9.0 and 0.9.1.
const agentInit = "agent init container"

// agentWaiting says that the agent cannot start so far, before the deadline
// that ends the canary.
func agentWaiting(p *corev1.Pod, now time.Time) string {
	for _, cs := range p.Status.InitContainerStatuses {
		if w := cs.State.Waiting; cs.Name == instrument.InitContainerName && w != nil && startErrors[w.Reason] && now.Sub(podStart(p)) >= reportDelay {
			return fmt.Sprintf(": %s cannot start (%s)", agentInit, w.Reason)
		}
	}
	return ""
}

// startErrors are the waiting reasons of a container the kubelet cannot start.
var startErrors = map[string]bool{
	"ErrImagePull": true, "ImagePullBackOff": true, "InvalidImageName": true, "ErrImageNeverPull": true,
	"ImageInspectError": true, "RegistryUnavailable": true, "SignatureValidationFailed": true,
	"CreateContainerConfigError": true, "CreateContainerError": true, "RunContainerError": true,
}

// createErrors are the startErrors that the injected environment and mount can
// cause in an application container. It never causes an image pull error there.
var createErrors = map[string]bool{
	"CreateContainerConfigError": true, "CreateContainerError": true, "RunContainerError": true,
}

func podRole(p *corev1.Pod) string {
	if p.Annotations[v1.AnnotationInstrumentationMode] == v1.InstrumentModeCanary {
		return "canary pod " + p.Name
	}
	return "pod " + p.Name
}

// canaryFailing reports whether the agent is to blame for a canary pod's
// trouble. at is the moment that decides whether the trial is over.
//
// An application that never starts or never becomes Ready may have been slow or
// broken before, so that alone is no proof. It counts only when at least two pods of the same
// revision without the agent are Ready and none is unready. (With one, an
// application that keeps a standby replica unready would be blamed.)
func (r *InstrumentationReconciler) canaryFailing(ctx context.Context, p *corev1.Pod, maxRestarts int32, at time.Time) (string, bool) {
	now := r.now()
	if reason := agentInitFailing(p, maxRestarts, now); reason != "" {
		return podRole(p) + reason, true
	}
	if c := neverReady(p, now); c != "" && r.siblingsReady(ctx, p) {
		return fmt.Sprintf("%s: container %s is not ready %s after its start with the agent, pods without the agent are", podRole(p), c, readyDeadline), true
	}
	statuses := instrumentedStatuses(p)
	for _, cs := range statuses {
		// RestartCount 0: a container that ran before did start with the agent.
		if w := cs.State.Waiting; w != nil && createErrors[w.Reason] && cs.RestartCount == 0 && now.Sub(appStart(p)) >= startErrorDeadline && r.siblingsReady(ctx, p) {
			return fmt.Sprintf("%s: container %s cannot start with the agent (%s), pods without the agent run", podRole(p), cs.Name, w.Reason), true
		}
	}
	if age := at.Sub(appStart(p)); age >= canaryTrial {
		// Runs of shortRun and more are too long to reach maxRestarts within the
		// trial, so they get one trial period per restart. Shorter runs would
		// have: they started later and are not blamed on the agent.
		for _, cs := range statuses {
			last := cs.LastTerminationState.Terminated
			if cs.RestartCount >= maxRestarts && age < time.Duration(maxRestarts)*canaryTrial &&
				last != nil && last.ExitCode != 0 && last.FinishedAt.Sub(last.StartedAt.Time) >= shortRun {
				return fmt.Sprintf("%s: container %s failed and restarted %d times with the agent", podRole(p), cs.Name, cs.RestartCount), true
			}
		}
		return "", false
	}
	var restarts int32
	crash := ""
	for _, cs := range statuses {
		restarts += cs.RestartCount
		if cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" {
			crash = cs.Name
		}
		if cs.LastTerminationState.Terminated != nil && cs.LastTerminationState.Terminated.Reason == "OOMKilled" && cs.RestartCount > 0 {
			crash = cs.Name + " (OOMKilled)"
		}
	}
	switch {
	case restarts >= maxRestarts:
		return fmt.Sprintf("%s restarted %d times with the agent", podRole(p), restarts), true
	case crash != "" && restarts > 0:
		return fmt.Sprintf("%s: container %s is crash-looping with the agent", podRole(p), crash), true
	}
	return "", false
}

// podTrouble says what is wrong with an instrumented pod right now, whether or
// not the agent causes it; "" when it looks healthy.
func podTrouble(p *corev1.Pod, now time.Time) string {
	if reason := agentInitFailing(p, 3, now); reason != "" {
		return "pod " + p.Name + reason
	}
	for _, cs := range instrumentedStatuses(p) {
		if crashLooping(cs, now) {
			return fmt.Sprintf("pod %s: container %s is crash-looping", p.Name, cs.Name)
		}
		if w := cs.State.Waiting; w != nil && startErrors[w.Reason] && now.Sub(appStart(p)) >= startErrorDeadline {
			return fmt.Sprintf("pod %s: container %s cannot start (%s)", p.Name, cs.Name, w.Reason)
		}
	}
	if c := neverReady(p, now); c != "" {
		return fmt.Sprintf("pod %s: container %s is not ready %s after its start", p.Name, c, readyDeadline)
	}
	return ""
}

// agentInitFailing says how the injected init container keeps a pod from
// starting; "" when it does not. No trial period applies: until it completes,
// the application cannot run.
func agentInitFailing(p *corev1.Pod, maxRestarts int32, now time.Time) string {
	var agent *corev1.ContainerStatus
	statuses := map[string]*corev1.ContainerStatus{}
	for i := range p.Status.InitContainerStatuses {
		cs := &p.Status.InitContainerStatuses[i]
		statuses[cs.Name] = cs
		if cs.Name == instrument.InitContainerName {
			agent = cs
		}
	}
	if agent == nil || (agent.State.Terminated != nil && agent.State.Terminated.ExitCode == 0) {
		return ""
	}
	// Restarts of a completed run come from a recreated pod sandbox (a node
	// reboot), so only failed runs count.
	last := agent.LastTerminationState.Terminated
	if agent.State.Terminated != nil {
		last = agent.State.Terminated
	}
	if agent.RestartCount >= maxRestarts && last != nil && last.ExitCode != 0 {
		return fmt.Sprintf(": agent init container failed and restarted %d times", agent.RestartCount)
	}
	waiting := ""
	if agent.State.Waiting != nil {
		waiting = agent.State.Waiting.Reason
	}
	if waiting == "CrashLoopBackOff" {
		return ": agent init container is crash-looping"
	}

	// Since when the pod waits for the agent: the sandbox is up and the init
	// containers before it are through.
	since, reached := podStart(p), false
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReadyToStartContainers && c.Status == corev1.ConditionTrue {
			since, reached = latest(since, c.LastTransitionTime.Time), true
		}
	}
	for _, c := range p.Spec.InitContainers {
		if c.Name == instrument.InitContainerName {
			break
		}
		cs := statuses[c.Name]
		switch {
		case cs != nil && cs.State.Terminated != nil && cs.State.Terminated.ExitCode == 0:
			since = latest(since, cs.State.Terminated.FinishedAt.Time)
		case cs != nil && cs.State.Running != nil && cs.Started != nil && *cs.Started && c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways:
			since = latest(since, cs.State.Running.StartedAt.Time)
		default:
			reached = false
		}
	}
	switch blocked := now.Sub(since); {
	case startErrors[waiting] && blocked >= startErrorDeadline:
		return fmt.Sprintf(": agent init container cannot start (%s)", waiting)
	case reached && blocked >= agentInitDeadline:
		return fmt.Sprintf(": agent init container has not finished after %s", agentInitDeadline)
	}
	return ""
}

// neverReady names an instrumented container that has run for readyDeadline
// without a restart and without the pod ever being Ready.
func neverReady(p *corev1.Pod, now time.Time) string {
	for _, c := range p.Status.Conditions {
		if c.Type != corev1.PodReady || c.Status == corev1.ConditionTrue {
			continue
		}
		for _, cs := range instrumentedStatuses(p) {
			run := cs.State.Running
			// A pod that was Ready before lost it after the container started.
			if run != nil && !cs.Ready && cs.RestartCount == 0 && now.Sub(run.StartedAt.Time) >= readyDeadline && !c.LastTransitionTime.After(run.StartedAt.Time) {
				return cs.Name
			}
		}
	}
	return ""
}

// siblingsReady compares a canary with the pods of its revision that run the
// same template without the agent.
func (r *InstrumentationReconciler) siblingsReady(ctx context.Context, p *corev1.Pod) bool {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(p.Namespace), client.HasLabels{v1.LabelInstrumentJava}); err != nil {
		return false
	}
	own, ready := instrument.OwnerOf(p), 0
	for i := range pods.Items {
		s := &pods.Items[i]
		if s.Labels[v1.LabelInstrumented] != "" || s.DeletionTimestamp != nil || own.OwnerUID == "" || instrument.OwnerOf(s) != own {
			continue
		}
		if !podReady(s) {
			return false
		}
		ready++
	}
	return ready >= 2
}

// crashLooping also covers the short runs between two back-offs, so the status
// does not flip to healthy on every restart.
func crashLooping(cs corev1.ContainerStatus, now time.Time) bool {
	if cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" {
		return true
	}
	last := cs.LastTerminationState.Terminated
	if cs.RestartCount < 2 || last == nil {
		return false
	}
	limit := shortRun
	if last.ExitCode != 0 {
		limit = recentFailure
	}
	return last.FinishedAt.Sub(last.StartedAt.Time) < limit &&
		(cs.State.Running == nil || now.Sub(cs.State.Running.StartedAt.Time) < limit)
}

// failedInAgentInit reports whether the agent init container failed a pod that
// does not restart its containers (Jobs, bare pods), and when. Such a pod goes
// to phase Failed at once. A pod the kubelet or a drain stopped, also with a
// non-zero exit code, does not count.
func failedInAgentInit(p *corev1.Pod) (time.Time, bool) {
	if p.Status.Phase != corev1.PodFailed || p.Spec.RestartPolicy != corev1.RestartPolicyNever || p.Status.Reason != "" {
		return time.Time{}, false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue {
			return time.Time{}, false
		}
	}
	for _, cs := range p.Status.InitContainerStatuses {
		if t := cs.State.Terminated; cs.Name == instrument.InitContainerName && t != nil && t.ExitCode != 0 {
			return t.FinishedAt.Time, true
		}
	}
	return time.Time{}, false
}

// instrumentedStatuses returns the statuses of the containers that carry the
// agent: the ones that mount its volume. Sidecars do not.
func instrumentedStatuses(p *corev1.Pod) []corev1.ContainerStatus {
	agent := map[string]bool{}
	for _, c := range p.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if m.Name == instrument.VolumeName {
				agent[c.Name] = true
			}
		}
	}
	var out []corev1.ContainerStatus
	for _, cs := range p.Status.ContainerStatuses {
		if agent[cs.Name] {
			out = append(out, cs)
		}
	}
	return out
}

// lastExit finds how a container with the agent, or the agent's own init
// container, last ended in these pods; nil when none did. A completed run of
// the init container is no news.
func lastExit(pods ...*corev1.Pod) *v1.ContainerExit {
	var out *v1.ContainerExit
	var latestExit time.Time
	look := func(name string, states ...corev1.ContainerState) {
		for _, s := range states {
			t := s.Terminated
			if t == nil || (name == instrument.InitContainerName && t.ExitCode == 0) {
				continue
			}
			if out == nil || t.FinishedAt.After(latestExit) {
				out, latestExit = &v1.ContainerExit{Container: name, Reason: t.Reason, ExitCode: t.ExitCode}, t.FinishedAt.Time
				if !t.FinishedAt.IsZero() { // the API server refuses a null time
					out.FinishedAt = t.FinishedAt.DeepCopy()
				}
			}
		}
	}
	for _, p := range pods {
		for _, cs := range p.Status.InitContainerStatuses {
			if cs.Name == instrument.InitContainerName {
				look(cs.Name, cs.State, cs.LastTerminationState)
			}
		}
		for _, cs := range instrumentedStatuses(p) {
			look(cs.Name, cs.State, cs.LastTerminationState)
		}
	}
	return out
}

func podStart(p *corev1.Pod) time.Time {
	if p.Status.StartTime != nil {
		return p.Status.StartTime.Time
	}
	return p.CreationTimestamp.Time
}

// appStart is when the application containers could first start: when the agent
// init container finished. After a sandbox was recreated that time is a new
// one, so the pod's own start counts then.
func appStart(p *corev1.Pod) time.Time {
	for _, cs := range p.Status.InitContainerStatuses {
		if cs.Name == instrument.InitContainerName && cs.RestartCount == 0 && cs.State.Terminated != nil {
			return latest(podStart(p), cs.State.Terminated.FinishedAt.Time)
		}
	}
	return podStart(p)
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func statusEqual(a, b v1.InstrumentationStatus) bool {
	if a.PodsInstrumented != b.PodsInstrumented || a.ObservedGeneration != b.ObservedGeneration || len(a.Workloads) != len(b.Workloads) || len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Workloads {
		x, y := a.Workloads[i], b.Workloads[i]
		x.LastTransition, y.LastTransition = nil, nil
		if !apiequality.Semantic.DeepEqual(x, y) {
			return false
		}
	}
	for i := range a.Conditions {
		x, y := a.Conditions[i], b.Conditions[i]
		if x.Type != y.Type || x.Status != y.Status || x.Reason != y.Reason || x.Message != y.Message {
			return false
		}
	}
	return true
}

func (r *InstrumentationReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager watches Instrumentations and the pods that carry an agent.
func (r *InstrumentationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.OperatorNamespace == "" {
		r.OperatorNamespace = os.Getenv("POD_NAMESPACE")
	}
	podToProfile := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		ref := obj.GetAnnotations()[v1.AnnotationInstrumentation]
		if ref == "" {
			return nil
		}
		ns, name := instrument.ProfileRef(map[string]string{v1.AnnotationInstrumentation: ref})
		if ns == "" || name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}}
	})
	instrumented := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetLabels()[v1.LabelInstrumented] != ""
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("instrumentation").
		For(&v1.Instrumentation{}).
		Watches(&corev1.Pod{}, podToProfile, builder.WithPredicates(instrumented, predicate.Funcs{
			CreateFunc: func(event.CreateEvent) bool { return true },
			DeleteFunc: func(event.DeleteEvent) bool { return true },
			UpdateFunc: func(e event.UpdateEvent) bool {
				o, n := e.ObjectOld.(*corev1.Pod), e.ObjectNew.(*corev1.Pod)
				return podDigest(o) != podDigest(n)
			},
		})).
		Complete(r)
}

// podDigest holds what the controller judges a pod by: phase, deletion,
// readiness, and per container the restarts and why it is waiting.
func podDigest(p *corev1.Pod) string {
	var b strings.Builder
	fmt.Fprint(&b, p.Status.Phase, p.DeletionTimestamp != nil, podReady(p))
	for _, list := range [][]corev1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
		for _, cs := range list {
			waiting := ""
			if cs.State.Waiting != nil {
				waiting = cs.State.Waiting.Reason
			}
			fmt.Fprint(&b, "|", cs.Name, cs.Ready, " ", cs.RestartCount, waiting, cs.State.Terminated != nil)
		}
	}
	return b.String()
}
