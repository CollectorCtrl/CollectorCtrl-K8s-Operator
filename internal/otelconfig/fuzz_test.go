// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package otelconfig

import (
	"strings"
	"testing"
)

// FuzzAnalyse feeds arbitrary text through the whole analysis path. Collector
// YAML comes from ConfigMaps the operator does not control, so parsing,
// role inference and endpoint extraction must never panic, whatever the input.
// Run longer with: go test ./internal/otelconfig -fuzz FuzzAnalyse -fuzztime 60s
func FuzzAnalyse(f *testing.F) {
	for _, seed := range []string{
		"",
		"receivers: {otlp: {protocols: {grpc: {}}}}\nexporters: {otlp: {endpoint: gw:4317}}\nservice: {pipelines: {traces: {receivers: [otlp], exporters: [otlp]}}}",
		"exporters: {loadbalancing: {resolver: {dns: {hostname: x}, static: {hostnames: [a, b]}, k8s: {service: s.ns}}}}\nservice: {pipelines: {traces: {exporters: [loadbalancing]}}}",
		"receivers: {filelog: {include: [/var/log/pods/*]}}\nservice: {pipelines: {logs: {receivers: [filelog]}}}",
		"service: {pipelines: {metrics: {receivers: [k8s_cluster], exporters: [otlphttp/x]}}}\nexporters: {otlphttp/x: {endpoint: 'https://[::1]:4318', traces_endpoint: '${env:X}'}}",
		"service: [1, 2]", "a: &a [*a]", "- - - -", "receivers: null",
	} {
		f.Add(seed, "DaemonSet")
	}
	f.Fuzz(func(t *testing.T, body, kind string) {
		a, err := Parse(body)
		if err != nil {
			return
		}
		_ = InferRole(a, kind)
		for _, e := range a.ExportEndpoints() {
			_ = e.Host
		}
	})
}

// FuzzPublicEndpoint: a credential in the user info, path or query must never
// survive, whatever surrounds it.
func FuzzPublicEndpoint(f *testing.F) {
	const secret = "S3cretValue9"
	f.Add("https://", "user:", "h:4317", "/x/")
	f.Add("dns:///", "a:1/", "[::1]:1", "?k=")
	f.Fuzz(func(t *testing.T, scheme, user, host, path string) {
		if strings.ContainsAny(user+host+path+scheme, "@$") || strings.Contains(scheme+user+host+path, secret) {
			t.Skip()
		}
		for _, raw := range []string{"https://" + user + ":" + secret + "@" + host, "https://" + host + "/" + path + secret, scheme + host + "/?" + path + secret} {
			if got := PublicEndpoint(raw); strings.Contains(got, secret) {
				t.Fatalf("%q -> %q", raw, got)
			}
		}
	})
}
