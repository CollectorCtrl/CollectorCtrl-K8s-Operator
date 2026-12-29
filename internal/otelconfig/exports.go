// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package otelconfig

import (
	"net"
	"regexp"
	"strings"
)

// Endpoint is one destination an exporter sends data to. Host is empty when it
// cannot be determined without runtime information (for example an ${env:...}
// reference).
type Endpoint struct {
	Exporter string
	Raw      string // as written; can hold credentials, so it never leaves the cluster
	Address  string // scheme, host and port only; see PublicEndpoint
	Host     string
	Port     string
	// Unresolved is true when the value depends on environment expansion or
	// another runtime source the operator does not resolve.
	Unresolved bool
}

// ExportEndpoints lists the destinations of the exporters used in pipelines.
// It reads the common shapes: `endpoint`, the loadbalancing exporter's
// resolvers, and a few vendor exporters that configure a `domain`.
func (a *Analysis) ExportEndpoints() []Endpoint {
	var out []Endpoint
	for _, id := range a.Exporters {
		cfg := asMap(a.exporterCfg[id])
		var raws []string
		switch normalType(ComponentType(id)) {
		case "loadbalancing":
			resolver := asMap(cfg["resolver"])
			raws = append(raws, asStrings(asMap(resolver["static"])["hostnames"])...)
			if h := asString(asMap(resolver["dns"])["hostname"]); h != "" {
				raws = append(raws, h)
			}
			if svc := asString(asMap(resolver["k8s"])["service"]); svc != "" {
				raws = append(raws, svc)
			}
		default:
			// endpoint, per-signal endpoints (otlphttp), ingest_url (signalfx),
			// then a vendor domain. Duplicate hosts are collapsed below.
			for _, k := range []string{"endpoint", "traces_endpoint", "metrics_endpoint", "logs_endpoint", "ingest_url"} {
				if e := asString(cfg[k]); e != "" {
					raws = append(raws, e)
				}
			}
			if len(raws) == 0 {
				if d := asString(cfg["domain"]); d != "" {
					raws = append(raws, d)
				}
			}
		}
		seen := map[string]bool{}
		for _, raw := range raws {
			e := parseEndpoint(id, raw)
			if k := e.Host + ":" + e.Port; !e.Unresolved && seen[k] {
				continue
			} else {
				seen[k] = true
			}
			out = append(out, e)
		}
	}
	return out
}

// PublicEndpoint reduces an endpoint to scheme, host and port, the only parts
// that may leave the cluster: user info, path and query can carry credentials.
// References such as ${env:NAME} stay, without their default value. The result
// is empty when the value cannot be read safely.
func PublicEndpoint(raw string) string { return parseEndpoint("", raw).Address }

var (
	schemePattern    = regexp.MustCompile(`^[A-Za-z\x{E000}-\x{F8FF}][A-Za-z0-9+.\x{E000}-\x{F8FF}-]*$`)
	hostPattern      = regexp.MustCompile(`^[A-Za-z0-9._\x{E000}-\x{F8FF}-]+$`)
	portPattern      = regexp.MustCompile(`^([0-9]{0,5}|[\x{E000}-\x{F8FF}])$`)
	envReference     = regexp.MustCompile(`^\$\{((?:env:)?[A-Za-z_][A-Za-z0-9_]*)(?::-.*)?\}$`)
	bareEnvReference = regexp.MustCompile(`^\$[A-Za-z_][A-Za-z0-9_]*`)
	k8sEnvReference  = regexp.MustCompile(`^\$\([A-Za-z0-9_.-]+\)$`)
)

func parseEndpoint(exporter, raw string) Endpoint {
	e := Endpoint{Exporter: exporter, Raw: raw, Unresolved: true}
	masked, refs, ok := maskReferences(raw)
	if !ok {
		return e
	}
	scheme, rest, found := strings.Cut(masked, "://")
	if !found {
		scheme, rest = "", masked
	} else if !schemePattern.MatchString(scheme) {
		return e
	} else {
		scheme += "://"
	}
	if (scheme == "dns://" || scheme == "passthrough://") && strings.HasPrefix(rest, "/") {
		scheme, rest = scheme+"/", rest[1:] // gRPC target, dns:///host:port
	}
	if i := strings.IndexAny(rest, `/?#\`); i >= 0 {
		// user:123/4@host: "123" looks like a port but is part of a password.
		if auth := rest[:i]; strings.Contains(auth, ":") && !strings.Contains(auth, "@") && strings.Contains(rest[i:], "@") {
			return e
		}
		rest = rest[:i]
	}
	if i := strings.LastIndex(rest, "@"); i >= 0 {
		rest = rest[i+1:]
	}
	// Some exporters take several hosts. Every part must look like a host: a
	// password cut in half by an unescaped "/" does not.
	for _, part := range strings.Split(rest, ",") {
		if !isHostPort(strings.TrimSpace(part)) {
			return e
		}
	}
	e.Address = refs.Replace(scheme + rest)
	if refs.Replace(rest) != rest {
		return e
	}
	host, port, err := net.SplitHostPort(rest)
	if err != nil {
		host, port = rest, ""
	}
	e.Host, e.Port = strings.ToLower(strings.Trim(host, "[]")), port
	e.Unresolved = e.Host == ""
	return e
}

func isHostPort(s string) bool {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		host, port = strings.TrimSuffix(strings.TrimPrefix(s, "["), "]"), ""
	}
	return portPattern.MatchString(port) && (hostPattern.MatchString(host) || net.ParseIP(host) != nil)
}

// maskReferences swaps every environment reference for one private-use
// character, so that slashes, colons and at signs inside it do not confuse
// parsing. The replacer puts them back, without default values and with other
// providers (${file:...}, ${https://...}) shortened, as those can hold secrets.
func maskReferences(raw string) (string, *strings.Replacer, bool) {
	const first, last = '\uE000', '\uF8FF'
	if strings.ContainsFunc(raw, func(r rune) bool { return r >= first && r <= last }) {
		return "", nil, false
	}
	var out strings.Builder
	var pairs []string
	next := first
	mask := func(ref string) {
		pairs = append(pairs, string(next), ref)
		out.WriteRune(next)
		next++
	}
	for i := 0; i < len(raw); {
		rest := raw[i:]
		if next-first > 100 {
			return "", nil, false
		}
		if strings.HasPrefix(rest, "${") || strings.HasPrefix(rest, "$(") {
			end := closing(rest)
			if end < 0 {
				return "", nil, false
			}
			ref := rest[:end+1]
			i += len(ref)
			if m := envReference.FindStringSubmatch(ref); m != nil {
				ref = "${" + m[1] + "}"
			} else if !k8sEnvReference.MatchString(ref) {
				ref = "${...}"
			}
			mask(ref)
			continue
		}
		if ref := bareEnvReference.FindString(rest); ref != "" {
			i += len(ref)
			mask(ref)
			continue
		}
		out.WriteByte(raw[i])
		i++
	}
	return out.String(), strings.NewReplacer(pairs...), true
}

// closing returns the index of the bracket that ends the reference s starts with.
func closing(s string) int {
	open, end, depth := s[1], byte('}'), 0
	if open == '(' {
		end = ')'
	}
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case open:
			depth++
		case end:
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}
