// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package instrument

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
)

// Samplers and propagators the upstream agent knows. Distributions may bring
// more, so other names are accepted with an own agent image. Keep in step with
// the CRD.
var (
	knownSamplers    = []string{"always_on", "always_off", "traceidratio", "parentbased_always_on", "parentbased_always_off", "parentbased_traceidratio", "jaeger_remote", "parentbased_jaeger_remote"}
	knownPropagators = []string{"tracecontext", "baggage", "b3", "b3multi", "jaeger", "ottrace", "xray", "xray-lambda", "none"}
)

var (
	imagePattern = regexp.MustCompile(`^(([a-zA-Z0-9.-]+|\[[0-9a-fA-F:]+\])(:[0-9]+)?/)?[a-z0-9]+([._-]+[a-z0-9]+)*(/[a-z0-9]+([._-]+[a-z0-9]+)*)*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@[a-z0-9]+:[a-f0-9]{32,128})?$`)
	namePattern  = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	fieldPattern = regexp.MustCompile(`^(metadata\.(name|namespace|uid|labels\['[^']+'\]|annotations\['[^']+'\])|spec\.(nodeName|serviceAccountName)|status\.(hostIP|hostIPs|podIP|podIPs))$`)
	resourceRefs = []string{"limits.cpu", "limits.memory", "limits.ephemeral-storage", "requests.cpu", "requests.memory", "requests.ephemeral-storage"}
)

// ValidateProfile reports what in a profile would make the API server reject a
// pod, keep it from starting or keep the agent from starting; nil when nothing
// would. The CRD schema rejects most of it, but not on objects stored before
// the schema had the rule. Messages name fields and never repeat values,
// because the webhook puts them on the pod.
func ValidateProfile(p *v1.Instrumentation) error {
	var errs []string
	bad := func(field, rule string) { errs = append(errs, field+" "+rule) }
	spec := &p.Spec
	if spec.DecodeError != "" {
		bad(spec.DecodeError, "cannot be read")
	}

	endpoint, err := url.Parse(spec.Exporter.Endpoint)
	switch {
	case err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Host == "" || strings.ContainsAny(spec.Exporter.Endpoint, " \t\r\n"):
		bad("spec.exporter.endpoint", "must be an http:// or https:// URL (the agent does not accept grpc://; set protocol: grpc instead)")
	case endpoint.RawQuery != "" || endpoint.Fragment != "":
		bad("spec.exporter.endpoint", "must not have a query or fragment")
	case spec.Exporter.Protocol == "grpc" && endpoint.Path != "" && endpoint.Path != "/":
		bad("spec.exporter.endpoint", "must not have a path with protocol grpc")
	}
	if !slices.Contains([]string{"", "grpc", "http/protobuf"}, spec.Exporter.Protocol) {
		bad("spec.exporter.protocol", "must be grpc or http/protobuf")
	}

	ownImage := spec.Java.Image != ""
	for i, name := range spec.Propagators {
		if !slices.Contains(knownPropagators, name) && (!ownImage || !namePattern.MatchString(name)) {
			bad(fmt.Sprintf("spec.propagators[%d]", i), "is not a propagator the agent knows")
		}
	}
	if s := spec.Sampler; s != nil {
		if !slices.Contains(knownSamplers, s.Type) && (!ownImage || !namePattern.MatchString(s.Type)) {
			bad("spec.sampler.type", "is not a sampler the agent knows")
		}
		if strings.HasSuffix(s.Type, "traceidratio") && s.Argument != "" {
			if ratio, err := strconv.ParseFloat(s.Argument, 64); err != nil || !(ratio >= 0 && ratio <= 1) {
				bad("spec.sampler.argument", "must be a ratio from 0 to 1")
			}
		}
	}
	for k, v := range spec.ResourceAttributes {
		if k == "" || strings.ContainsAny(k, ",= \t\r\n") || strings.TrimSpace(v) == "" || strings.ContainsAny(v, ",\r\n") {
			bad("spec.resourceAttributes", "needs keys without comma, equals sign or space, and values that are not empty and have no comma or line break")
			break
		}
	}
	for i := range spec.Env {
		if rule := invalidEnv(&spec.Env[i]); rule != "" {
			bad(fmt.Sprintf("spec.env[%d]", i), rule)
		}
	}
	if ownImage && !imagePattern.MatchString(spec.Java.Image) {
		bad("spec.java.image", "is not an image reference")
	}
	if rule := invalidResources(spec.Java.Resources); rule != "" {
		bad("spec.java.resources", rule)
	}
	if len(errs) == 0 {
		return nil
	}
	return errors.New(strings.Join(errs, "; "))
}

// invalidEnv applies the API server's rules for one env entry.
func invalidEnv(e *corev1.EnvVar) string {
	if len(validation.IsEnvVarName(e.Name)) > 0 {
		return "needs a valid variable name"
	}
	src := e.ValueFrom
	if src == nil {
		return ""
	}
	if e.Value != "" {
		return "must not have both value and valueFrom"
	}
	const one = "must name exactly one of fieldRef, resourceFieldRef, configMapKeyRef and secretKeyRef in valueFrom, completely"
	n, ok := 0, true
	if r := src.FieldRef; r != nil {
		n++
		ok = ok && fieldPattern.MatchString(r.FieldPath) && (r.APIVersion == "" || r.APIVersion == "v1")
	}
	if r := src.ResourceFieldRef; r != nil {
		n++
		// The container is the instrumented one; another name is unknown in most pods.
		ok = ok && r.ContainerName == "" && slices.Contains(resourceRefs, r.Resource) && validDivisor(r.Resource, r.Divisor)
	}
	if r := src.ConfigMapKeyRef; r != nil {
		n++
		ok = ok && validKeyRef(r.Name, r.Key)
	}
	if r := src.SecretKeyRef; r != nil {
		n++
		ok = ok && validKeyRef(r.Name, r.Key)
	}
	if n != 1 || !ok {
		return one
	}
	return ""
}

func validKeyRef(name, key string) bool {
	return len(validation.IsDNS1123Subdomain(name)) == 0 && len(validation.IsConfigMapKey(key)) == 0
}

func validDivisor(name string, divisor resource.Quantity) bool {
	allowed := []string{"0", "1", "1k", "1M", "1G", "1T", "1P", "1E", "1Ki", "1Mi", "1Gi", "1Ti", "1Pi", "1Ei"}
	if strings.HasSuffix(name, ".cpu") {
		allowed = []string{"0", "1", "1m"}
	}
	return slices.Contains(allowed, divisor.String())
}

func invalidResources(r corev1.ResourceRequirements) string {
	for _, list := range []corev1.ResourceList{r.Requests, r.Limits} {
		for name, q := range list {
			if !slices.Contains(initResourceNames, name) {
				return "may set cpu, memory and ephemeral-storage only"
			}
			if q.Sign() < 0 {
				return "must not be negative"
			}
		}
	}
	for name, limit := range r.Limits {
		if request, ok := r.Requests[name]; ok && request.Cmp(limit) > 0 {
			return "must not request more than the limit"
		}
	}
	return ""
}

// DefaultProfileName is the profile in the operator namespace that applies
// when neither the pod nor its namespace chooses one.
const DefaultProfileName = "default"

// ProfileFor names the profile ("namespace/name") that new pods with these
// template annotations get: the one they name, else the only one in their
// namespace, else the default. profiles may hold those of other namespaces.
// It does not say whether the named or the default profile exists.
func ProfileFor(annotations map[string]string, namespace, operatorNamespace string, profiles []v1.Instrumentation) string {
	if ns, name := ProfileRef(annotations); name != "" {
		if ns == "" {
			ns = namespace
		}
		return ns + "/" + name
	}
	local := ""
	for i := range profiles {
		if profiles[i].Namespace != namespace {
			continue
		}
		if local != "" { // more than one: none of them is meant
			local = ""
			break
		}
		local = namespace + "/" + profiles[i].Name
	}
	if local != "" {
		return local
	}
	return operatorNamespace + "/" + DefaultProfileName
}
