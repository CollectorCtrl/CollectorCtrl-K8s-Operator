// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

// Package webhook serves the pod-mutating admission webhook that adds the
// OpenTelemetry Java agent to opted-in pods, and manages the certificate the
// API server uses to call it.
package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/collectorctrl/collectorctrl/internal/instrument"
	"github.com/collectorctrl/collectorctrl/internal/readiness"
	"github.com/collectorctrl/collectorctrl/internal/registry"
	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
)

// Path the webhook is served on.
const Path = "/mutate-pod-java"

// PodInjector handles pod CREATE admission. Every answer is "allowed": the
// webhook changes pods or records why it did not, and never blocks a start
// (the configuration also uses failurePolicy Ignore). The caller is not
// authenticated, so an answer must not contain what was looked up; see package
// instrument.
type PodInjector struct {
	// Client is the manager's cached client (Instrumentations, Pods, ConfigMaps).
	Client client.Client
	// APIReader reads objects that are not cached (Namespaces, webhook
	// configurations, the registry credentials Secret).
	APIReader client.Reader
	// OperatorNamespace holds the default profile.
	OperatorNamespace string
	// OwnWebhookName is this operator's MutatingWebhookConfiguration, left out
	// of the "another injector selects this pod" check.
	OwnWebhookName string
	// Registry reads image configuration when a profile allows it.
	Registry *registry.Reader
	// Decoder decodes admission payloads.
	Decoder admission.Decoder

	mu        sync.Mutex
	injectors []readiness.Injector
	hooksAt   time.Time
	nsCache   map[string]nsEntry
}

type nsEntry struct {
	labels, annotations map[string]string
	at                  time.Time
}

const cacheTTL = time.Minute

// The API server waits 5 seconds by default (webhook timeoutSeconds) and then
// starts the pod without a word on it. Answering earlier records the reason.
const (
	answerTimeout   = 4 * time.Second
	registryTimeout = 3 * time.Second
)

// Handle implements admission.Handler.
func (h *PodInjector) Handle(ctx context.Context, req admission.Request) admission.Response {
	ctx, cancel := context.WithTimeout(ctx, answerTimeout)
	defer cancel()
	log := logf.FromContext(ctx).WithName("java-webhook").WithValues("namespace", req.Namespace, "pod", req.Name)
	pod := &corev1.Pod{}
	if err := h.Decoder.Decode(req, pod); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if instrument.ModeOf(pod.Labels) == "" {
		return admission.Allowed("not opted in")
	}
	in := instrument.Input{Pod: pod, Namespace: req.Namespace, Workload: instrument.OwnerOf(pod), InjectorsChecked: true}
	in.WorkloadAnnotations = h.workloadAnnotations(ctx, req.Namespace, in.Workload)
	in.Profile = h.profile(ctx, req.Namespace, pod.Annotations)
	var nsRead bool
	in.NamespaceLabels, in.NamespaceAnnotations, nsRead = h.namespace(ctx, req.Namespace)
	in.Injectors, in.InjectorsChecked = h.otherInjectors(ctx)
	in.InjectorsChecked = in.InjectorsChecked && nsRead
	in.LookupAll = func(name string) (map[string]string, bool) {
		return h.configMap(ctx, req.Namespace, name)
	}
	in.Lookup = func(name, key string) (string, bool) {
		data, _ := in.LookupAll(name)
		v, ok := data[key]
		return v, ok
	}
	if in.Profile != nil && in.Profile.Spec.Registry.ReadImageConfig && h.Registry != nil {
		in.ImageEnv = h.imageEnv(ctx, in.Profile)
	}
	if in.Profile != nil && instrument.ModeOf(pod.Labels) == v1.InstrumentModeCanary {
		in.CanaryTaken = h.canaryTaken(ctx, req.Namespace, in.Workload)
	}

	res := instrument.Decide(in)
	if res.Code == instrument.CodeAlreadyInjected {
		log.V(1).Info("webhook re-invoked on an already instrumented pod; no change")
		return admission.Allowed("already instrumented")
	}
	mutated := pod.DeepCopy()
	instrument.Apply(mutated, in, res)
	raw, err := json.Marshal(mutated)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	if res.Injected {
		log.Info("java agent injected", "container", res.Container, "mode", res.Mode, "profile", in.Profile.Namespace+"/"+in.Profile.Name, "notes", res.Notes)
	} else {
		log.Info("java agent not injected", "code", res.Code, "reason", res.Reason)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, raw)
}

// profile picks the Instrumentation for a pod: the annotated one, else the
// single profile in the namespace, else "default" in the operator namespace.
//
// Profiles are read from the API server, not the cache: a revert written a
// moment ago must be seen by the very next admission, and opted-in pods are
// admitted rarely enough that one small GET per pod is cheap.
func (h *PodInjector) profile(ctx context.Context, namespace string, annotations map[string]string) *v1.Instrumentation {
	reader := client.Reader(h.Client)
	if h.APIReader != nil {
		reader = h.APIReader
	}
	ns, name := instrument.ProfileRef(annotations)
	if name != "" {
		if ns == "" {
			ns = namespace
		}
		p := &v1.Instrumentation{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, p); err != nil {
			return nil
		}
		return p
	}
	var list v1.InstrumentationList
	if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil // the default profile may be the wrong one
	}
	if len(list.Items) == 1 {
		return &list.Items[0]
	}
	if h.OperatorNamespace == "" {
		return nil
	}
	p := &v1.Instrumentation{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: h.OperatorNamespace, Name: instrument.DefaultProfileName}, p); err != nil {
		return nil
	}
	return p
}

// workloadAnnotations reads the owning workload's annotations (the console's
// "kubectl annotate deployment/..." lands there, not on the pod).
func (h *PodInjector) workloadAnnotations(ctx context.Context, namespace string, w instrument.Workload) map[string]string {
	var obj client.Object
	switch w.Kind {
	case "Deployment":
		obj = &appsv1.Deployment{}
	case "StatefulSet":
		obj = &appsv1.StatefulSet{}
	case "DaemonSet":
		obj = &appsv1.DaemonSet{}
	default:
		return nil
	}
	if err := h.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: w.Name}, obj); err != nil {
		return nil
	}
	return obj.GetAnnotations()
}

// configMap reads a ConfigMap from the cache and, when it is not there yet,
// from the API server: a chart often creates it right before the workload.
func (h *PodInjector) configMap(ctx context.Context, namespace, name string) (map[string]string, bool) {
	key := client.ObjectKey{Namespace: namespace, Name: name}
	cm := &corev1.ConfigMap{}
	err := h.Client.Get(ctx, key, cm)
	if apierrors.IsNotFound(err) && h.APIReader != nil {
		err = h.APIReader.Get(ctx, key, cm)
	}
	return cm.Data, err == nil
}

// namespace returns the labels and annotations of a namespace, refreshed once
// a minute. When it cannot be read the last known ones are used; ok is false
// when there are none.
func (h *PodInjector) namespace(ctx context.Context, name string) (labels, annotations map[string]string, ok bool) {
	h.mu.Lock()
	e, known := h.nsCache[name]
	h.mu.Unlock()
	if (known && time.Since(e.at) < cacheTTL) || h.APIReader == nil {
		return e.labels, e.annotations, known
	}
	ns := &corev1.Namespace{}
	if err := h.APIReader.Get(ctx, client.ObjectKey{Name: name}, ns); err != nil {
		return e.labels, e.annotations, known
	}
	h.mu.Lock()
	if h.nsCache == nil || len(h.nsCache) > 1024 {
		h.nsCache = map[string]nsEntry{}
	}
	h.nsCache[name] = nsEntry{labels: ns.Labels, annotations: ns.Annotations, at: time.Now()}
	h.mu.Unlock()
	return ns.Labels, ns.Annotations, true
}

// otherInjectors lists APM injector webhooks other than this operator's own,
// refreshed once a minute. When they cannot be listed the last good list is
// used; checked is false when there is none.
func (h *PodInjector) otherInjectors(ctx context.Context) ([]readiness.Injector, bool) {
	h.mu.Lock()
	last, at := h.injectors, h.hooksAt
	h.mu.Unlock()
	if time.Since(at) < cacheTTL || h.APIReader == nil {
		return last, !at.IsZero()
	}
	var hooks admissionv1.MutatingWebhookConfigurationList
	if err := h.APIReader.List(ctx, &hooks); err != nil {
		return last, !at.IsZero()
	}
	var out []readiness.Injector
	for _, inj := range readiness.ClassifyWebhooks(hooks.Items) {
		if inj.Name == h.OwnWebhookName || (h.OwnWebhookName == "" && inj.Vendor == "collectorctrl") {
			continue
		}
		out = append(out, inj)
	}
	h.mu.Lock()
	h.injectors, h.hooksAt = out, time.Now()
	h.mu.Unlock()
	return out, true
}

// canaryTaken reports whether a non-terminating instrumented pod of the same
// controller and revision already exists. The cache lags a little behind, and
// another webhook pod may have admitted the canary, so "no" is checked with
// the API server. Two pods created at the same instant can still both become
// canaries.
func (h *PodInjector) canaryTaken(ctx context.Context, namespace string, w instrument.Workload) bool {
	return canaryIn(ctx, h.Client, namespace, w) || (h.APIReader != nil && canaryIn(ctx, h.APIReader, namespace, w))
}

func canaryIn(ctx context.Context, reader client.Reader, namespace string, w instrument.Workload) bool {
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{v1.LabelInstrumented: readiness.LangJava}); err != nil {
		return false
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		o := instrument.OwnerOf(p)
		if o.OwnerUID == w.OwnerUID && (w.Revision == "" || p.Annotations[v1.AnnotationInstrumentationRevision] == w.Revision) {
			return true
		}
	}
	return false
}

// imageEnv returns a lookup into image configuration, with the profile's
// registry credentials when it names a Secret. All lookups for one pod share
// one deadline; a registry that needs longer serves the next pod.
func (h *PodInjector) imageEnv(ctx context.Context, p *v1.Instrumentation) instrument.ImageEnvLookup {
	var creds registry.CredentialSource
	if name := p.Spec.Registry.CredentialsSecret; name != "" && h.APIReader != nil {
		secret := &corev1.Secret{}
		if err := h.APIReader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: name}, secret); err == nil {
			raw := secret.Data[corev1.DockerConfigJsonKey]
			if raw == nil {
				raw = secret.Data[corev1.DockerConfigKey]
			}
			if raw != nil {
				if src, err := registry.DockerConfig(raw); err == nil {
					creds = src
				}
			}
		} else if !apierrors.IsNotFound(err) {
			logf.FromContext(ctx).Info("registry credentials secret not readable", "secret", p.Namespace+"/"+name, "error", err.Error())
		}
	}
	deadline := time.Now().Add(registryTimeout)
	return func(image, name string) (string, bool, error) {
		ctx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		cfg, err := h.Registry.Config(ctx, image, creds)
		if err != nil {
			logf.FromContext(ctx).Info("image configuration not read", "image", image, "error", err.Error())
			return "", false, err
		}
		v, ok := cfg.Lookup(name)
		if ok && cfg.Private {
			return "", true, instrument.ErrImageEnvPrivate
		}
		return v, ok, nil
	}
}

// ServiceDNSNames returns the names the serving certificate must cover.
func ServiceDNSNames(service, namespace string) []string {
	return []string{
		service,
		fmt.Sprintf("%s.%s", service, namespace),
		fmt.Sprintf("%s.%s.svc", service, namespace),
		fmt.Sprintf("%s.%s.svc.cluster.local", service, namespace),
	}
}
