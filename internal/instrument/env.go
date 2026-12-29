// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package instrument

import (
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/collectorctrl/collectorctrl/internal/readiness"
)

// The kubelet builds a container's environment as follows, and the functions
// here follow it: envFrom sources in order, then env entries in order, later
// values replacing earlier ones. An optional reference that does not resolve
// is left out, so an earlier value of the same name stays. $(NAME) is expanded
// in literal env values only, from what is defined so far; an undefined name
// stays as written and "$$" stands for "$". Values that come from a reference
// are never expanded.

// resolved is a variable as the container will see it. known is false when the
// value, or a part of it, comes from a source the operator does not read; text
// then holds the part that is known.
type resolved struct {
	text  string
	known bool
}

func resolveEnv(c corev1.Container, lookup readiness.Lookup, lookupAll readiness.LookupAll) map[string]resolved {
	env := map[string]resolved{}
	for _, src := range c.EnvFrom {
		if src.ConfigMapRef == nil || lookupAll == nil {
			continue
		}
		data, _ := lookupAll(src.ConfigMapRef.Name)
		for k, v := range data {
			env[src.Prefix+k] = resolved{text: v, known: true}
		}
	}
	for _, e := range c.Env {
		switch {
		case e.ValueFrom == nil:
			env[e.Name] = expand(e.Value, env)
		case e.ValueFrom.ConfigMapKeyRef != nil:
			ref := e.ValueFrom.ConfigMapKeyRef
			if lookup != nil {
				if v, ok := lookup(ref.Name, ref.Key); ok {
					env[e.Name] = resolved{text: v, known: true}
					continue
				}
			}
			if !optional(e.ValueFrom) {
				env[e.Name] = resolved{}
			}
		default:
			env[e.Name] = resolved{}
		}
	}
	return env
}

// expand resolves $(NAME) references. References to a variable whose value is
// not known stay as written.
func expand(s string, env map[string]resolved) resolved {
	out := resolved{known: true}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case '$':
			b.WriteByte('$')
			i++
		case '(':
			end := strings.IndexByte(s[i:], ')')
			if end < 0 {
				b.WriteString("$(")
				i++
				continue
			}
			v, ok := env[s[i+2:i+end]]
			if ok && v.known {
				b.WriteString(v.text)
			} else {
				b.WriteString(s[i : i+end+1])
				out.known = out.known && !ok
			}
			i += end
		default:
			b.WriteByte('$')
		}
	}
	out.text = b.String()
	return out
}

// escape protects a value that Kubernetes must not expand.
func escape(s string) string { return strings.ReplaceAll(s, "$", "$$") }

func optional(src *corev1.EnvVarSource) bool {
	var o *bool
	switch {
	case src.ConfigMapKeyRef != nil:
		o = src.ConfigMapKeyRef.Optional
	case src.SecretKeyRef != nil:
		o = src.SecretKeyRef.Optional
	}
	return o != nil && *o
}

// envEntry returns the last env entry of that name, the one that counts, and
// how many there are.
func envEntry(c corev1.Container, name string) (*corev1.EnvVar, int) {
	var last *corev1.EnvVar
	n := 0
	for i := range c.Env {
		if c.Env[i].Name == name {
			last = &c.Env[i]
			n++
		}
	}
	return last, n
}

// envFromKey returns the key that sets name through an envFrom source with
// this prefix, or "" when no key can.
func envFromKey(prefix, name string) string {
	key, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return ""
	}
	return key
}

// carry returns an expression that stands for the value a variable has
// without the operator, so the variable can be extended without the admission
// response containing what a ConfigMap or Secret holds: references move to a
// helper variable, which the kubelet expands. The entries define the helper
// and must come directly before the variable. fallback is used when nothing
// sets the variable.
//
// An unresolved $(helper) would reach the application as text, so a helper fed
// by optional references starts with an entry that always resolves. Repeating
// a name in env is valid and the last entry that resolves wins.
func carry(c corev1.Container, name, helper, fallback string) ([]corev1.EnvVar, string) {
	entry, _ := envEntry(c, name)
	if entry != nil && entry.ValueFrom == nil {
		return nil, entry.Value
	}
	if entry != nil && !optional(entry.ValueFrom) {
		return []corev1.EnvVar{{Name: helper, ValueFrom: entry.ValueFrom.DeepCopy()}}, "$(" + helper + ")"
	}
	yes := true
	chain := []corev1.EnvVar{{Name: helper, Value: fallback}}
	for _, src := range c.EnvFrom {
		if src.ConfigMapRef == nil {
			continue
		}
		if key := envFromKey(src.Prefix, name); key != "" {
			chain = append(chain, corev1.EnvVar{Name: helper, ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: src.ConfigMapRef.LocalObjectReference, Key: key, Optional: &yes}}})
		}
	}
	if entry != nil {
		chain = append(chain, corev1.EnvVar{Name: helper, ValueFrom: entry.ValueFrom.DeepCopy()})
	}
	if len(chain) == 1 {
		return nil, fallback
	}
	return chain, "$(" + helper + ")"
}

// setEnv sets a variable in place, or appends it, with the given entries
// directly before it. Order matters: a reference only sees earlier entries.
func setEnv(c *corev1.Container, name, value string, before ...corev1.EnvVar) {
	entries := append(append([]corev1.EnvVar(nil), before...), corev1.EnvVar{Name: name, Value: value})
	at, end := len(c.Env), len(c.Env)
	for i := range c.Env {
		if c.Env[i].Name == name {
			at, end = i, i+1
		}
	}
	c.Env = append(append(append([]corev1.EnvVar(nil), c.Env[:at]...), entries...), c.Env[end:]...)
}

// hasAgentFlag reports whether JVM options load an agent.
func hasAgentFlag(options string) bool {
	for _, tok := range strings.Fields(options) {
		tok = strings.TrimLeft(tok, `"'`)
		if strings.HasPrefix(tok, "-javaagent:") || strings.HasPrefix(tok, "-agentpath:") {
			return true
		}
	}
	return false
}

// attributeKeys lists the keys of an OTEL_RESOURCE_ATTRIBUTES value. complete
// is false when the value has parts whose keys cannot be known.
func attributeKeys(v resolved) (keys map[string]bool, complete bool) {
	keys, complete = map[string]bool{}, v.known || v.text != ""
	for _, pair := range strings.Split(v.text, ",") {
		k, _, ok := strings.Cut(pair, "=")
		if strings.Contains(k, "$(") {
			complete = false
		} else if ok {
			keys[strings.TrimSpace(k)] = true
		}
	}
	return keys, complete
}
