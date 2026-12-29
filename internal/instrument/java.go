// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

// Package instrument decides whether a new pod gets the OpenTelemetry Java
// agent and builds the mutation. It is pure: the webhook gathers the inputs
// (profile, namespace labels, injectors, ConfigMap and image lookups, whether a
// canary already runs) and applies the result.
//
// Rules, in order: the pod must ask (collectorctrl.io/instrument-java), a
// profile must exist, the workload revision must not have been reverted, no
// APM agent of any vendor may be loaded or about to be injected, exactly one
// container must be the Java application, and its JAVA_TOOL_OPTIONS must be
// something the operator can read and extend. Existing JVM flags are kept:
// from the pod spec, from a ConfigMap, or from the image configuration when
// the profile allows the registry read.
//
// Whoever can reach the webhook can send it a made-up admission request and
// read the answer. The mutation therefore never contains a value the operator
// looked up in a ConfigMap or with registry credentials, and reasons never
// quote or characterise one. What a decision still tells: whether a ConfigMap
// or key that a pod must have exists, whether such a value loads an APM agent,
// which OTEL_* names it sets, and whether its resource attributes name the
// service. Values are only searched for these fixed texts, never for text of
// the request, which would confirm guesses.
package instrument

import (
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/collectorctrl/collectorctrl/internal/readiness"
	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
)

// DefaultJavaImage carries the upstream OpenTelemetry Java agent at /javaagent.jar.
const DefaultJavaImage = "ghcr.io/open-telemetry/opentelemetry-operator/autoinstrumentation-java:2.33.1"

// Names used in the mutated pod. The jar name contains "opentelemetry-javaagent"
// so the readiness report recognises it as an OpenTelemetry agent.
const (
	VolumeName        = "collectorctrl-java-agent"
	InitContainerName = "collectorctrl-java-agent"
	MountPath         = "/collectorctrl/java"
	AgentJar          = MountPath + "/opentelemetry-javaagent.jar"
	// Helper variables; see carry.
	helperPrefix     = "COLLECTORCTRL_"
	podNameEnv       = helperPrefix + "POD_NAME"
	launcherHelper   = helperPrefix + "JAVA_TOOL_OPTIONS"
	attributesHelper = helperPrefix + "OTEL_RESOURCE_ATTRIBUTES"

	launcherEnv   = "JAVA_TOOL_OPTIONS"
	attributesEnv = "OTEL_RESOURCE_ATTRIBUTES"
	endpointEnv   = "OTEL_EXPORTER_OTLP_ENDPOINT"
	samplerEnv    = "OTEL_TRACES_SAMPLER"

	// agentUser runs the init container when the pod must not run as root but
	// names no user: the agent image's own default user is root.
	agentUser = int64(65532)

	// AnnotationForce lets a pod be instrumented although JAVA_TOOL_OPTIONS
	// could be set where the operator cannot read it: by a Secret through
	// envFrom (the explicit value then wins), a ConfigMap that is not readable,
	// or an image that could not be read (its flags are then lost).
	AnnotationForce = "collectorctrl.io/instrument-force"
)

// Decision codes. Stable: the server and UIs key on them.
const (
	CodeInjected           = "injected"
	CodeNotRequested       = "not_requested"
	CodeNoProfile          = "no_profile"
	CodeReverted           = "reverted"
	CodeCanaryPresent      = "canary_present"
	CodeAgentPresent       = "agent_present"
	CodeInjectorPresent    = "injector_present"
	CodeContainerNotFound  = "container_not_found"
	CodeContainerAmbiguous = "container_ambiguous"
	CodeNotJava            = "not_java"
	CodeLauncherUnreadable = "launcher_unreadable"
	// CodeAlreadyInjected: the pod already carries this operator's agent (the
	// API server re-invoked the webhook after another mutation). Nothing changes.
	CodeAlreadyInjected = "already_injected"
	// CodeProfileInvalid: the profile has a value that would break the pod or
	// the agent (see ValidateProfile).
	CodeProfileInvalid = "profile_invalid"
	// CodeNameCollision: the pod already uses a volume, mount path, container
	// or variable name the injection needs.
	CodeNameCollision = "name_collision"
	// CodeInjectorsUnknown: the pod asks another injector for an agent and the
	// webhook configurations could not be read to see whether it would act.
	CodeInjectorsUnknown = "injectors_unknown"
	// CodeImageEnvUnreadable: the profile wants JVM flags of the image kept,
	// but the image configuration could not be read (in time).
	CodeImageEnvUnreadable = "image_env_unreadable"
	// CodeUnsupportedOS: the agent image is a Linux image.
	CodeUnsupportedOS = "unsupported_os"
)

// Notes on injected pods.
const (
	NoteImageEnvMerged     = "image_env_merged"
	NoteImageEnvNotChecked = "image_env_not_checked"
	NoteImageEnvUnreadable = "image_env_unreadable" // forced
	NoteConfigMapMerged    = "launcher_configmap_merged"
	NoteConfigMapForced    = "configmap_unread_forced"
	NoteLanguageAssumed    = "language_assumed"
	NoteEnvFromSecretForce = "envfrom_secret_forced"
	// NoteEnvFromSecretOTel: OTEL_* variables from an envFrom Secret, if any,
	// are overridden by the profile's.
	NoteEnvFromSecretOTel = "envfrom_secret_otel_unchecked"
	// NoteServiceNameUnread: OTEL_RESOURCE_ATTRIBUTES has parts the operator
	// cannot read, so OTEL_SERVICE_NAME is left to the application.
	NoteServiceNameUnread   = "service_name_unread"
	NoteInjectorsNotChecked = "injectors_not_checked"
)

// ErrImageEnvPrivate is returned by an ImageEnvLookup when the image sets the
// variable but could only be read with registry credentials. The value must
// not appear in the admission response.
var ErrImageEnvPrivate = errors.New("the image is private")

// Workload is the pod's controller, as far as owner references tell.
type Workload struct {
	Kind     string // Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, Pod, ...
	Name     string
	OwnerUID string // UID of the direct controller (ReplicaSet for Deployments)
	Revision string // pod-template-hash or controller-revision-hash
}

// OwnerOf derives the workload from the pod's controller reference. Pods of a
// Deployment are owned by a ReplicaSet named <deployment>-<pod-template-hash>.
func OwnerOf(pod *corev1.Pod) Workload {
	owner := metav1.GetControllerOf(pod)
	if owner == nil {
		name := pod.Name
		if name == "" {
			name = strings.TrimSuffix(pod.GenerateName, "-")
		}
		return Workload{Kind: "Pod", Name: name}
	}
	w := Workload{Kind: owner.Kind, Name: owner.Name, OwnerUID: string(owner.UID)}
	switch owner.Kind {
	case "ReplicaSet":
		hash := pod.Labels["pod-template-hash"]
		w.Revision = hash
		if hash != "" && strings.HasSuffix(owner.Name, "-"+hash) {
			w.Kind, w.Name = "Deployment", strings.TrimSuffix(owner.Name, "-"+hash)
		}
	case "StatefulSet", "DaemonSet":
		w.Revision = pod.Labels["controller-revision-hash"]
	}
	return w
}

// ModeOf maps the opt-in label to a mode; "" means not requested. Only the
// exact values count: the API server calls the webhook for no others.
func ModeOf(labels map[string]string) string {
	switch labels[v1.LabelInstrumentJava] {
	case "true":
		return v1.InstrumentModeAll
	case "canary":
		return v1.InstrumentModeCanary
	}
	return ""
}

// ProfileRef splits the collectorctrl.io/instrumentation annotation into
// namespace and name; the namespace is empty when only a name is given.
func ProfileRef(annotations map[string]string) (namespace, name string) {
	raw := strings.TrimSpace(annotations[v1.AnnotationInstrumentation])
	if raw == "" {
		return "", ""
	}
	if ns, n, ok := strings.Cut(raw, "/"); ok {
		return ns, n
	}
	return "", raw
}

// ImageEnvLookup returns the value of a variable in the image configuration.
// found is false when the image does not set it; err means the registry could
// not be read.
type ImageEnvLookup func(image, name string) (value string, found bool, err error)

// Input is everything Decide needs.
type Input struct {
	Pod       *corev1.Pod
	Namespace string // from the admission request; pod.Namespace may be empty
	Workload  Workload
	// WorkloadAnnotations are the owning workload's annotations; nil when it
	// could not be read.
	WorkloadAnnotations map[string]string
	Profile             *v1.Instrumentation // nil when none applies
	// CanaryTaken is true when another instrumented pod of this workload
	// revision already exists.
	CanaryTaken bool

	NamespaceLabels      map[string]string
	NamespaceAnnotations map[string]string
	Injectors            []readiness.Injector // other injectors; the operator's own webhook removed
	// InjectorsChecked is false when the injectors, or the namespace their
	// selectors match on, could not be read.
	InjectorsChecked bool
	Lookup           readiness.Lookup
	LookupAll        readiness.LookupAll
	// ImageEnv is nil when the profile does not allow registry reads.
	ImageEnv ImageEnvLookup
}

// Result is the decision and what to record on the pod.
type Result struct {
	Injected bool
	Code     string
	Reason   string
	Mode     string
	// Container names the instrumented containers, comma-separated when there
	// are several.
	Container string
	Notes     []string
	// containers are the instrumented containers as they will be, by name.
	containers map[string]corev1.Container
}

func skip(code, reason string) Result { return Result{Code: code, Reason: reason} }

// AlreadyInjected reports whether this operator's agent is in the pod: the
// instrumented label or the agent init container.
func AlreadyInjected(pod *corev1.Pod) bool {
	if pod.Labels[v1.LabelInstrumented] != "" {
		return true
	}
	for _, ic := range pod.Spec.InitContainers {
		if ic.Name == InitContainerName {
			return true
		}
	}
	return false
}

// Decide runs the rules.
func Decide(in Input) Result {
	pod := in.Pod
	mode := ModeOf(pod.Labels)
	if mode == "" {
		return skip(CodeNotRequested, "pod does not carry "+v1.LabelInstrumentJava+"=true or canary")
	}
	if AlreadyInjected(pod) {
		// Webhook re-invocation (reinvocationPolicy IfNeeded) or a pod created
		// from an already-mutated spec: the agent is there, leave it as it is.
		return Result{Code: CodeAlreadyInjected, Reason: "pod already carries the OpenTelemetry Java agent added by this operator", Mode: mode}
	}
	if in.Profile == nil {
		return skip(CodeNoProfile, "no Instrumentation profile applies: create one in the namespace, name it with "+v1.AnnotationInstrumentation+", or create a default profile in the operator namespace")
	}
	if err := ValidateProfile(in.Profile); err != nil {
		return skip(CodeProfileInvalid, fmt.Sprintf("Instrumentation %s/%s: %s", in.Profile.Namespace, in.Profile.Name, err))
	}
	if w, ok := in.Profile.Reverted(in.Namespace, in.Workload.Kind, in.Workload.Name, in.Workload.Revision); ok {
		return skip(CodeReverted, fmt.Sprintf("revision %s was reverted: %s; roll out a new revision to try again", w.Revision, w.Reason))
	}
	if mode == v1.InstrumentModeCanary && in.CanaryTaken {
		return skip(CodeCanaryPresent, "a canary pod of this revision is already instrumented; set "+v1.LabelInstrumentJava+"=true to roll out")
	}

	tmpl := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: pod.Labels, Annotations: pod.Annotations}, Spec: pod.Spec}
	analyze := func(lookup readiness.Lookup, lookupAll readiness.LookupAll) []readiness.Container {
		return readiness.Analyze(readiness.Input{
			Template: tmpl, WorkloadAnnotations: in.WorkloadAnnotations, NamespaceLabels: in.NamespaceLabels, NamespaceAnnotations: in.NamespaceAnnotations,
			Injectors: in.Injectors, InjectorsChecked: len(in.Injectors) > 0 || in.InjectorsChecked, Lookup: lookup, LookupAll: lookupAll,
		})
	}
	// First without lookups: only what the pod itself says may be quoted.
	for _, c := range analyze(nil, nil) {
		if len(c.Agents) > 0 {
			a := c.Agents[0]
			return skip(CodeAgentPresent, fmt.Sprintf("container %s already loads a %s %s agent (%s)", c.Name, a.Vendor, a.Language, a.Evidence))
		}
	}
	containers := analyze(in.Lookup, in.LookupAll)
	for _, c := range containers {
		if len(c.Agents) > 0 {
			return agentFromLookup(c.Name)
		}
		if len(c.SelectedBy) > 0 {
			return skip(CodeInjectorPresent, fmt.Sprintf("container %s is selected by injector webhook %s", c.Name, strings.Join(c.SelectedBy, ", ")))
		}
	}
	out := Result{Injected: true, Code: CodeInjected, Mode: mode, containers: map[string]corev1.Container{}}
	if !in.InjectorsChecked {
		for _, c := range containers {
			for _, r := range c.Requests {
				if r.Vendor != "collectorctrl" {
					return skip(CodeInjectorsUnknown, fmt.Sprintf("%s asks for a %s agent, and the injector webhooks could not be read to see whether one is added", r.Via, r.Vendor))
				}
			}
		}
		out.Notes = append(out.Notes, NoteInjectorsNotChecked)
	}

	targets, note, res := pickContainers(pod, containers)
	if res != nil {
		return *res
	}
	if note != "" {
		out.Notes = append(out.Notes, note)
	}
	if pod.Spec.OS != nil && pod.Spec.OS.Name == corev1.Windows || pod.Spec.NodeSelector[corev1.LabelOSStable] == "windows" {
		return skip(CodeUnsupportedOS, "the Java agent image does not run on Windows nodes")
	}
	if clash := collision(pod, targets); clash != "" {
		return skip(CodeNameCollision, clash)
	}
	seen := map[string]bool{}
	picked := make([]string, 0, len(targets))
	for _, target := range targets {
		// One container that cannot be instrumented safely skips the whole
		// pod: a half-instrumented pod would look like a success.
		prepared, notes, failed := prepare(target, in, len(targets) > 1)
		if failed != nil {
			return *failed
		}
		for _, n := range notes {
			if !seen[n] {
				seen[n] = true
				out.Notes = append(out.Notes, n)
			}
		}
		out.containers[target.Name] = prepared
		picked = append(picked, target.Name)
	}
	out.Container = strings.Join(picked, ", ")
	if len(picked) > 1 {
		out.Reason = "OpenTelemetry Java agent added to containers " + out.Container
	} else {
		out.Reason = "OpenTelemetry Java agent added to container " + out.Container
	}
	return out
}

// agentFromLookup does not say which agent, from which value: see the package
// comment.
func agentFromLookup(container string) Result {
	return skip(CodeAgentPresent, fmt.Sprintf("container %s already loads an APM agent through a value from outside the pod spec", container))
}

// collision describes the first name in the pod that the injection needs for
// itself; "" when there is none. The API server would reject the pod, or the
// injection would change what the name means to the application.
func collision(pod *corev1.Pod, targets []corev1.Container) string {
	for _, v := range pod.Spec.Volumes {
		if v.Name == VolumeName {
			return "the pod already has a volume named " + VolumeName
		}
	}
	for _, c := range pod.Spec.Containers {
		if c.Name == InitContainerName {
			return "the pod already has a container named " + InitContainerName
		}
	}
	for _, c := range targets {
		paths := make([]string, 0, len(c.VolumeMounts)+len(c.VolumeDevices))
		for _, m := range c.VolumeMounts {
			paths = append(paths, m.MountPath)
		}
		for _, d := range c.VolumeDevices {
			paths = append(paths, d.DevicePath)
		}
		for _, p := range paths {
			p = path.Clean(p)
			if p == MountPath || strings.HasPrefix(p, MountPath+"/") || strings.HasPrefix(MountPath, p+"/") {
				return fmt.Sprintf("container %s already mounts %s, which overlaps %s", c.Name, p, MountPath)
			}
		}
		for _, e := range c.Env {
			if e.Name == podNameEnv || e.Name == launcherHelper || e.Name == attributesHelper {
				return fmt.Sprintf("container %s already defines %s", c.Name, e.Name)
			}
		}
	}
	return ""
}

// pickContainers chooses the application containers: the annotated ones
// (one name, or several separated by commas), else every Java container,
// else the single application container.
func pickContainers(pod *corev1.Pod, analysed []readiness.Container) ([]corev1.Container, string, *Result) {
	byName := map[string]corev1.Container{}
	for _, c := range pod.Spec.Containers {
		byName[c.Name] = c
	}
	if raw := strings.TrimSpace(pod.Annotations[v1.AnnotationInstrumentContainer]); raw != "" {
		var out []corev1.Container
		for _, want := range strings.Split(raw, ",") {
			want = strings.TrimSpace(want)
			c, ok := byName[want]
			if !ok {
				r := skip(CodeContainerNotFound, fmt.Sprintf("container %q named in %s does not exist", want, v1.AnnotationInstrumentContainer))
				return nil, "", &r
			}
			out = append(out, c)
		}
		return out, "", nil
	}
	var java, other []readiness.Container
	for _, c := range analysed {
		switch c.Language {
		case readiness.LangJava:
			java = append(java, c)
		case readiness.LangUnknown:
			other = append(other, c)
		}
	}
	switch {
	case len(java) > 0:
		// Every Java container is an application worth instrumenting; the
		// annotation narrows it down when only some are wanted.
		out := make([]corev1.Container, 0, len(java))
		for _, c := range java {
			out = append(out, byName[c.Name])
		}
		return out, "", nil
	case len(other) == 1 && len(analysed) == 1:
		return []corev1.Container{byName[other[0].Name]}, NoteLanguageAssumed, nil
	case len(other) > 1:
		r := skip(CodeContainerAmbiguous, fmt.Sprintf("%d containers of unknown language (%s); name one with %s", len(other), names(other), v1.AnnotationInstrumentContainer))
		return nil, "", &r
	}
	langs := make([]string, 0, len(analysed))
	for _, c := range analysed {
		langs = append(langs, c.Name+"="+c.Language)
	}
	if len(analysed) == 0 {
		r := skip(CodeNotJava, "no application container (only infrastructure images)")
		return nil, "", &r
	}
	r := skip(CodeNotJava, "no Java container found ("+strings.Join(langs, ", ")+"); set "+v1.AnnotationInstrumentContainer+" or "+readiness.AnnotationLanguage)
	return nil, "", &r
}

func names(cs []readiness.Container) string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return strings.Join(out, ", ")
}

// prepare returns the container with the agent: mount, launcher flag and OTel
// settings the application does not have itself.
func prepare(c corev1.Container, in Input, shared bool) (corev1.Container, []string, *Result) {
	env := resolveEnv(c, in.Lookup, in.LookupAll)
	before, base, notes, failed := launcherBase(c, env, in)
	if failed != nil {
		return c, nil, failed
	}
	out := *c.DeepCopy()
	out.VolumeMounts = append(out.VolumeMounts, corev1.VolumeMount{Name: VolumeName, MountPath: MountPath, ReadOnly: true})
	flags := "-javaagent:" + AgentJar
	if extra := strings.TrimSpace(in.Profile.Spec.Java.ExtraOptions); extra != "" {
		flags += " " + extra
	}
	setEnv(&out, launcherEnv, strings.TrimSpace(strings.TrimSpace(base)+" "+flags), before...)

	settings, note := otelEnv(in, c, env, shared)
	if note != "" {
		notes = append(notes, note)
	}
	for _, e := range settings {
		if e.Name == attributesEnv {
			carried, value := mergeAttributes(c, env, e.Value)
			setEnv(&out, attributesEnv, value, append([]corev1.EnvVar{
				{Name: podNameEnv, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
			}, carried...)...)
			continue
		}
		out.Env = append(out.Env, e)
	}
	return out, notes, nil
}

// launcherBase finds the JAVA_TOOL_OPTIONS the process would have had without
// the agent, so the agent is appended rather than replacing it: an expression
// for the value, and the entries that must come before it.
func launcherBase(c corev1.Container, env map[string]resolved, in Input) ([]corev1.EnvVar, string, []string, *Result) {
	var notes []string
	unreadable := func(code, format string, args ...any) ([]corev1.EnvVar, string, []string, *Result) {
		r := skip(code, fmt.Sprintf(format, args...))
		return nil, "", nil, &r
	}
	force := strings.EqualFold(strings.TrimSpace(in.Pod.Annotations[AnnotationForce]), "true")
	entry, n := envEntry(c, launcherEnv)
	current, isSet := env[launcherEnv]
	switch {
	case n > 1:
		return unreadable(CodeLauncherUnreadable, "JAVA_TOOL_OPTIONS is defined %d times", n)
	case entry == nil || entry.ValueFrom == nil:
	case entry.ValueFrom.ConfigMapKeyRef != nil:
		ref := entry.ValueFrom.ConfigMapKeyRef
		switch {
		case !isSet || current.known:
			notes = append(notes, NoteConfigMapMerged)
		case force:
			notes = append(notes, NoteConfigMapForced)
		default:
			return unreadable(CodeLauncherUnreadable, "JAVA_TOOL_OPTIONS comes from ConfigMap %s key %s, which could not be read", ref.Name, ref.Key)
		}
	case entry.ValueFrom.SecretKeyRef != nil:
		return unreadable(CodeLauncherUnreadable, "JAVA_TOOL_OPTIONS comes from Secret %s; the operator does not read Secrets, so it cannot tell whether an agent is loaded", entry.ValueFrom.SecretKeyRef.Name)
	default:
		return unreadable(CodeLauncherUnreadable, "JAVA_TOOL_OPTIONS comes from a field or resource reference, which cannot be merged")
	}
	// The readiness analysis looks at values as written; this one after $(VAR)
	// expansion.
	for _, name := range []string{launcherEnv, "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS", "JAVA_OPTS"} {
		if hasAgentFlag(env[name].text) {
			r := agentFromLookup(c.Name)
			return nil, "", nil, &r
		}
	}

	// Nothing behind a definite explicit value can change it.
	definite := entry != nil && (entry.ValueFrom == nil || !optional(entry.ValueFrom))
	var secrets []string
	otelSecret := false
	for _, src := range c.EnvFrom {
		launcher := !definite && envFromKey(src.Prefix, launcherEnv) != ""
		otel := strings.HasPrefix(src.Prefix, "OTEL_") || strings.HasPrefix("OTEL_", src.Prefix)
		switch {
		case src.SecretRef != nil:
			if launcher {
				secrets = append(secrets, src.SecretRef.Name)
			}
			otelSecret = otelSecret || otel
		case src.ConfigMapRef != nil && (launcher || otel):
			if o := src.ConfigMapRef.Optional; o != nil && *o {
				continue // may be missing; its flags are carried in case it appears
			}
			if in.LookupAll != nil {
				if _, ok := in.LookupAll(src.ConfigMapRef.Name); ok {
					continue
				}
			}
			if !force {
				return unreadable(CodeLauncherUnreadable, "envFrom ConfigMap %s could not be read; it may set JAVA_TOOL_OPTIONS or OTEL_* variables", src.ConfigMapRef.Name)
			}
			notes = append(notes, NoteConfigMapForced)
		}
	}
	if len(secrets) > 0 {
		if !force {
			return unreadable(CodeLauncherUnreadable, "envFrom Secret %s may set JAVA_TOOL_OPTIONS; the operator does not read Secrets. Set %s=true after confirming it does not", strings.Join(secrets, ", "), AnnotationForce)
		}
		notes = append(notes, NoteEnvFromSecretForce)
	}
	if otelSecret {
		notes = append(notes, NoteEnvFromSecretOTel)
	}

	// Nothing in the pod spec: the image may still set it.
	fallback := ""
	if !definite && !isSet {
		if in.ImageEnv == nil {
			notes = append(notes, NoteImageEnvNotChecked)
		} else {
			v, found, err := in.ImageEnv(c.Image, launcherEnv)
			switch {
			case err != nil && force:
				notes = append(notes, NoteImageEnvUnreadable)
			case errors.Is(err, ErrImageEnvPrivate):
				return unreadable(CodeLauncherUnreadable, "the private image of container %s sets JAVA_TOOL_OPTIONS, which the operator does not copy to the pod; set the same value in the pod template", c.Name)
			case err != nil:
				return unreadable(CodeImageEnvUnreadable, "the image configuration of container %s could not be read, so JVM flags in the image would be lost; a new pod tries again", c.Name)
			case found && hasAgentFlag(v):
				r := agentFromLookup(c.Name)
				return nil, "", nil, &r
			case found:
				fallback = escape(v)
				notes = append(notes, NoteImageEnvMerged)
			}
		}
	}
	before, base := carry(c, launcherEnv, launcherHelper, fallback)
	return before, base, notes, nil
}

// Apply records the decision on the pod and, when injected, adds the agent.
func Apply(pod *corev1.Pod, in Input, res Result) {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	if res.Code == CodeAlreadyInjected || AlreadyInjected(pod) {
		return // never rewrite the markers of a pod this operator already changed
	}
	if !res.Injected {
		pod.Annotations[v1.AnnotationInstrumentationStatus] = "skipped"
		pod.Annotations[v1.AnnotationInstrumentationReason] = reasonText(res.Code + ": " + res.Reason)
		return
	}
	profile := in.Profile
	pod.Labels[v1.LabelInstrumented] = readiness.LangJava
	pod.Annotations[v1.AnnotationInstrumentationStatus] = "injected"
	pod.Annotations[v1.AnnotationInstrumentation] = profile.Namespace + "/" + profile.Name
	pod.Annotations[v1.AnnotationInstrumentationMode] = res.Mode
	if in.Workload.Revision != "" {
		pod.Annotations[v1.AnnotationInstrumentationRevision] = in.Workload.Revision
	}
	reason := res.Reason
	if len(res.Notes) > 0 {
		notes := append([]string(nil), res.Notes...)
		sort.Strings(notes)
		reason += " (" + strings.Join(notes, ", ") + ")"
	}
	pod.Annotations[v1.AnnotationInstrumentationReason] = reasonText(reason)

	// Volume and init container that copies the agent.
	limit := resource.MustParse("256Mi")
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: VolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &limit}}})
	var first *corev1.Container
	for i := range pod.Spec.Containers {
		if c, ok := res.containers[pod.Spec.Containers[i].Name]; ok {
			pod.Spec.Containers[i] = c
			if first == nil {
				first = &pod.Spec.Containers[i]
			}
		}
	}
	image := profile.Spec.Java.Image
	if image == "" {
		image = DefaultJavaImage
	}
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{
		Name: InitContainerName, Image: image,
		Command:         []string{"cp", "/javaagent.jar", AgentJar},
		VolumeMounts:    []corev1.VolumeMount{{Name: VolumeName, MountPath: MountPath}},
		Resources:       initResources(pod, profile.Spec.Java.Resources, first.Resources),
		SecurityContext: initSecurityContext(pod, first.SecurityContext, in.NamespaceAnnotations),
	})
}

// reasonText keeps a reason on one line and within the 512 bytes the server
// accepts.
func reasonText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 500 {
		s = strings.ToValidUTF8(s[:497], "") + "..."
	}
	return s
}

var initResourceNames = []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage}

// initResources gives the init container the application container's requests
// and limits. LimitRange defaults are already in there, so they pass whatever
// the namespace demands, and the pod keeps its quality of service class. An
// application without any gets an init container without any (unless the
// profile says otherwise): a best-effort pod that became burstable could fall
// under a ResourceQuota its other containers do not meet.
func initResources(pod *corev1.Pod, profile, app corev1.ResourceRequirements) corev1.ResourceRequirements {
	pick := func(from corev1.ResourceList) corev1.ResourceList {
		var out corev1.ResourceList
		for _, name := range initResourceNames {
			if q, ok := from[name]; ok {
				if out == nil {
					out = corev1.ResourceList{}
				}
				out[name] = q.DeepCopy()
			}
		}
		return out
	}
	out := corev1.ResourceRequirements{Requests: pick(app.Requests), Limits: pick(app.Limits)}
	if out.Requests == nil && out.Limits == nil && pod.Spec.Resources == nil {
		out = corev1.ResourceRequirements{Requests: pick(profile.Requests), Limits: pick(profile.Limits)}
	}
	return out
}

// Annotations OpenShift uses when it assigns user IDs.
const (
	openShiftUIDRange = "openshift.io/sa.scc.uid-range"
	openShiftSCC      = "openshift.io/scc"
)

// initSecurityContext is what copying one file needs: the application's user,
// so that Pod Security and OpenShift accept the init container where they
// accept the application, and nothing else of its rights.
func initSecurityContext(pod *corev1.Pod, app *corev1.SecurityContext, nsAnnotations map[string]string) *corev1.SecurityContext {
	yes, no := true, false
	out := &corev1.SecurityContext{
		Privileged: &no, AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes,
		Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	var user *int64
	var nonRoot *bool
	if sc := pod.Spec.SecurityContext; sc != nil {
		user, nonRoot = sc.RunAsUser, sc.RunAsNonRoot
	}
	if app != nil {
		app = app.DeepCopy()
		out.RunAsUser, out.RunAsGroup, out.RunAsNonRoot, out.SeccompProfile = app.RunAsUser, app.RunAsGroup, app.RunAsNonRoot, app.SeccompProfile
		if app.RunAsUser != nil {
			user = app.RunAsUser
		}
		if app.RunAsNonRoot != nil {
			nonRoot = app.RunAsNonRoot
		}
	}
	// OpenShift assigns a user from the namespace's range and rejects others.
	// It does so before it calls webhooks: a pod that has its SCC and still no
	// user runs under one that assigns none, such as nonroot-v2.
	assignsUser := nsAnnotations[openShiftUIDRange] != "" && pod.Annotations[openShiftSCC] == ""
	if user == nil && nonRoot != nil && *nonRoot && !assignsUser {
		id := agentUser
		out.RunAsUser = &id
	}
	return out
}

// otelEnv builds the SDK settings the application does not have itself:
// exporter, service name, resource attributes (Kubernetes first, then the
// profile's), propagators, sampler and the profile's extra variables. env is
// the application's environment.
//
// shared is true when several containers of the pod are instrumented: each
// then reports as its own service, named after the workload and the container.
func otelEnv(in Input, c corev1.Container, env map[string]resolved, shared bool) ([]corev1.EnvVar, string) {
	spec := in.Profile.Spec
	have := map[string]bool{}
	for name := range env {
		have[name] = true
	}
	for _, e := range c.Env {
		have[e.Name] = true
	}
	ownEndpoint, ownSampler := have[endpointEnv], have[samplerEnv]
	var out []corev1.EnvVar
	add := func(e corev1.EnvVar) {
		// Settings that belong together stay together: protocol and headers
		// of the profile are wrong for the application's own endpoint.
		if have[e.Name] || (ownEndpoint && strings.HasPrefix(e.Name, "OTEL_EXPORTER_OTLP_")) || (ownSampler && e.Name == samplerEnv+"_ARG") {
			return
		}
		have[e.Name] = true
		out = append(out, e)
	}

	protocol := spec.Exporter.Protocol
	if protocol == "" {
		protocol = "http/protobuf"
	}
	service := in.Workload.Name
	if shared {
		service += "-" + c.Name
	}
	add(corev1.EnvVar{Name: endpointEnv, Value: spec.Exporter.Endpoint})
	add(corev1.EnvVar{Name: "OTEL_EXPORTER_OTLP_PROTOCOL", Value: protocol})
	// OTEL_SERVICE_NAME would win over a service.name the application has in
	// its attributes.
	note := ""
	own, complete := map[string]bool{}, true
	if have[attributesEnv] {
		if v, ok := env[attributesEnv]; ok {
			own, complete = attributeKeys(v)
		}
	}
	switch {
	case own["service.name"]:
	case !complete && !have["OTEL_SERVICE_NAME"]:
		note = NoteServiceNameUnread
	default:
		add(corev1.EnvVar{Name: "OTEL_SERVICE_NAME", Value: service})
	}

	attrs := []string{
		"k8s.namespace.name=" + in.Namespace,
		"k8s.pod.name=$(" + podNameEnv + ")",
		"k8s.container.name=" + c.Name,
	}
	switch in.Workload.Kind {
	case "Deployment":
		attrs = append(attrs, "k8s.deployment.name="+in.Workload.Name)
	case "StatefulSet":
		attrs = append(attrs, "k8s.statefulset.name="+in.Workload.Name)
	case "DaemonSet":
		attrs = append(attrs, "k8s.daemonset.name="+in.Workload.Name)
	}
	keys := make([]string, 0, len(spec.ResourceAttributes))
	for k := range spec.ResourceAttributes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		attrs = append(attrs, k+"="+spec.ResourceAttributes[k])
	}
	// The one variable that is merged rather than left alone.
	have[attributesEnv] = true
	out = append(out, corev1.EnvVar{Name: attributesEnv, Value: strings.Join(attrs, ",")})
	if len(spec.Propagators) > 0 {
		add(corev1.EnvVar{Name: "OTEL_PROPAGATORS", Value: strings.Join(spec.Propagators, ",")})
	}
	if spec.Sampler != nil && spec.Sampler.Type != "" {
		add(corev1.EnvVar{Name: samplerEnv, Value: spec.Sampler.Type})
		if spec.Sampler.Argument != "" {
			add(corev1.EnvVar{Name: samplerEnv + "_ARG", Value: spec.Sampler.Argument})
		}
	}
	have[launcherEnv] = true
	for _, e := range spec.Env {
		if strings.HasPrefix(e.Name, helperPrefix) {
			continue
		}
		e = *e.DeepCopy()
		// The profile's author does not know whether the Secret or ConfigMap
		// exists in this namespace; without optional the pod would not start.
		if src := e.ValueFrom; src != nil {
			yes := true
			if src.ConfigMapKeyRef != nil {
				src.ConfigMapKeyRef.Optional = &yes
			}
			if src.SecretKeyRef != nil {
				src.SecretKeyRef.Optional = &yes
			}
		}
		add(e)
	}
	return out, note
}

// mergeAttributes puts the application's own resource attributes behind the
// operator's: where a key appears twice, the SDK takes the last.
func mergeAttributes(c corev1.Container, env map[string]resolved, attrs string) ([]corev1.EnvVar, string) {
	entry, n := envEntry(c, attributesEnv)
	if _, isSet := env[attributesEnv]; !isSet && n == 0 {
		return nil, attrs
	}
	before, own := carry(c, attributesEnv, attributesHelper, "")
	if entry != nil && entry.ValueFrom == nil {
		// Repeated keys are left out as far as the pod spec itself shows them.
		// Not from the expanded value: attrs has text of the request, so what
		// is left out would confirm guesses of a looked-up value.
		keys, _ := attributeKeys(resolved{text: entry.Value})
		var kept []string
		for _, pair := range strings.Split(attrs, ",") {
			if k, _, _ := strings.Cut(pair, "="); !keys[k] {
				kept = append(kept, pair)
			}
		}
		attrs = strings.Join(kept, ",")
	}
	return before, strings.Trim(attrs+","+strings.TrimSpace(own), ",")
}
