// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

// Package hack tests the parts of the repository that are not Go code: the
// Helm chart's guards, the documented commands and claims, and the release
// workflow.
package hack

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const chart = "../helm-charts/collectorctrl-operator"

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// helmTemplate renders the chart. Helm is required in CI and optional locally.
func helmTemplate(t *testing.T, set string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is not installed")
		}
		t.Skip("helm is not installed")
	}
	out, err := exec.Command("helm", "template", "ci", chart, "--set", "opamp.enrollmentSecret=x", "--set", set).CombinedOutput()
	return string(out), err
}

func TestChartRefusesUnsafeInstrumentationValues(t *testing.T) {
	const profile = "instrumentation.enabled=true,instrumentation.defaultProfile.create=true,"
	for name, tc := range map[string]struct {
		set  string
		want string // part of the error; empty means the chart must render
	}{
		"defaults":                 {"", ""},
		"enabled":                  {"instrumentation.enabled=true", ""},
		"namespace-scoped only":    {"rbac.clusterScoped=false,clusterID=ci", ""},
		"namespace-scoped enabled": {"rbac.clusterScoped=false,clusterID=ci,instrumentation.enabled=true", "needs rbac.clusterScoped=true"},
		// What --reuse-values leaves of the values after an upgrade from 0.8.
		"defaults missing":        {"instrumentation=null", "--reset-then-reuse-values"},
		"misspelled section":      {"instrumention.enabled=true", "instrumention"},
		"misspelled key":          {"instrumentation.enabld=true", "enabld"},
		"not a boolean":           {"instrumentation.enabled=yes", "want boolean"},
		"timeout too long":        {"instrumentation.webhook.timeoutSeconds=60", "timeoutSeconds"},
		"endpoint without scheme": {profile + "instrumentation.defaultProfile.exporterEndpoint=otel:4318", "exporterEndpoint"},
		"valid profile": {profile + "instrumentation.defaultProfile.exporterEndpoint=http://otel:4318," +
			"instrumentation.defaultProfile.sampler.type=parentbased_traceidratio,instrumentation.defaultProfile.sampler.argument=0.25", ""},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := helmTemplate(t, tc.set)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("chart does not render: %s", out)
				}
				return
			}
			if err == nil || !strings.Contains(out, tc.want) {
				t.Fatalf("want an error with %q, got err=%v: %.400s", tc.want, err, out)
			}
		})
	}
}

// The former 256Mi limit was exceeded at about 2,000 pods.
func TestDefaultMemoryLimit(t *testing.T) {
	var values struct {
		Resources struct{ Limits struct{ Memory string } }
	}
	if err := yaml.Unmarshal([]byte(read(t, chart+"/values.yaml")), &values); err != nil {
		t.Fatal(err)
	}
	if values.Resources.Limits.Memory != "1Gi" {
		t.Errorf("chart default memory limit is %q", values.Resources.Limits.Memory)
	}
	if !strings.Contains(read(t, "../deploy/deployment.yaml"), "memory: 1Gi") {
		t.Error("deploy/deployment.yaml does not mirror the chart's memory limit")
	}
}

func TestDocumentation(t *testing.T) {
	docs, err := filepath.Glob("../docs/*.md")
	if err != nil {
		t.Fatal(err)
	}
	reuse := regexp.MustCompile(`(?m)^\s*(helm|--).*--reuse-values`)
	for _, path := range append(docs, "../README.md", "../SECURITY.md", "../deploy/README.md") {
		text := read(t, path)
		if reuse.MatchString(text) {
			t.Errorf("%s: --reuse-values drops the new chart's defaults; use --reset-then-reuse-values", path)
		}
		if strings.Contains(text, "never block a pod start") {
			t.Errorf("%s promises that a pod start is never blocked; an agent image that cannot be pulled does", path)
		}
	}
	for path, wants := range map[string][]string{
		"../SECURITY.md":                  {"| 0.9.x | Yes |", "**Deletes** a failing canary pod", "their names and values are sent", "Image registries, only when"},
		"../docs/auto-instrumentation.md": {"## Turn it off", "## What can still stop a pod"},
		"../docs/installation.md":         {"## Sizing", "instrumentations.collectorctrl.io"},
	} {
		text := read(t, path)
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
	}
}

func TestReleaseWaitsForCI(t *testing.T) {
	type workflow struct {
		On   map[string]any
		Jobs map[string]struct {
			Needs any
			Uses  string
			If    string
		}
	}
	load := func(name string) (w workflow) {
		if err := yaml.Unmarshal([]byte(read(t, "../.github/workflows/"+name)), &w); err != nil {
			t.Fatal(err)
		}
		return w
	}
	release := load("release.yml")
	if _, ok := release.On["workflow_call"]; !ok || len(release.On) != 1 {
		t.Errorf("release.yml must only be called by CI, triggers: %v", release.On)
	}
	job := load("build-operator.yml").Jobs["release"]
	if job.Uses != "./.github/workflows/release.yml" || job.Needs != "image" || !strings.Contains(job.If, "refs/tags/v") {
		t.Errorf("CI must call release.yml for tags after the image job: %+v", job)
	}
}

// Minimum versions without the advisories of 0.9.0 that govulncheck reported
// as reachable (GO-2026-6859, -7037, -7039, -7049, -7051, -7052).
func TestPatchedDependencies(t *testing.T) {
	mod := read(t, "../go.mod")
	for pattern, minimum := range map[string][3]int{
		`(?m)^toolchain go(\d+)\.(\d+)\.(\d+)$`:          {1, 26, 12},
		`(?m)^\s*golang\.org/x/net v(\d+)\.(\d+)\.(\d+)`: {0, 64, 0},
	} {
		m := regexp.MustCompile(pattern).FindStringSubmatch(mod)
		if m == nil {
			t.Errorf("go.mod has no line matching %s", pattern)
			continue
		}
		for i, least := range minimum {
			got, _ := strconv.Atoi(m[i+1])
			if got > least {
				break
			}
			if got < least {
				t.Errorf("%s is older than %v", strings.TrimSpace(m[0]), minimum)
				break
			}
		}
	}
}
