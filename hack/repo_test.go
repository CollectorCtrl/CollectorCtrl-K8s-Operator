// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

// Package hack tests the parts of the repository that are not Go code: the
// Helm chart's guards, the documented commands and claims, and the release
// workflow.
package hack

import (
	"errors"
	"io"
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
		"no webhook replicas":     {"instrumentation.enabled=true,instrumentation.webhook.replicas=0", "replicas"},
		"two observers":           {"replicaCount=2", "instrumentation.webhook.replicas"},
		"timeout too long":        {"instrumentation.webhook.timeoutSeconds=60", "timeoutSeconds"},
		"endpoint without scheme": {profile + "instrumentation.defaultProfile.exporterEndpoint=otel:4318", "exporterEndpoint"},
		// The Java agent does not start with it, and the CRD refuses it.
		"grpc endpoint": {profile + "instrumentation.defaultProfile.exporterEndpoint=grpc://otel:4317", "exporterEndpoint"},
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

// A sampler argument of 0 means "no traces"; without it the SDK samples all.
func TestDefaultProfileSamplerArgument(t *testing.T) {
	for set, want := range map[string]string{"argument=0": `argument: "0"`, "argument=0.25": `argument: "0.25"`, "argument=": "", "type=always_on": ""} {
		out, err := helmTemplate(t, "instrumentation.enabled=true,instrumentation.defaultProfile.create=true,"+
			"instrumentation.defaultProfile.exporterEndpoint=http://otel:4318,"+
			"instrumentation.defaultProfile.sampler.type=parentbased_traceidratio,instrumentation.defaultProfile.sampler."+set)
		if err != nil {
			t.Fatalf("%s: %s", set, out)
		}
		if got := regexp.MustCompile(`argument: .*`).FindString(out); got != want {
			t.Errorf("%s renders %q, want %q", set, got, want)
		}
	}
}

// The keys reach the operator as one variable; the default sends none, also
// when an upgrade with --reuse-values knows no such value.
func TestNamespaceLabelsValue(t *testing.T) {
	for set, want := range map[string]string{"": `value: ""`, "readiness.namespaceLabels=null": `value: ""`,
		`readiness.namespaceLabels={team,acme.io/domain}`: `value: "team,acme.io/domain"`} {
		out, err := helmTemplate(t, set)
		if err != nil {
			t.Fatalf("%s: %s", set, out)
		}
		if _, rest, _ := strings.Cut(out, "name: READINESS_NAMESPACE_LABELS\n"); !strings.HasPrefix(strings.TrimSpace(rest), want) {
			t.Errorf("%q renders %.60q, want %s", set, strings.TrimSpace(rest), want)
		}
	}
}

// clusterPermissions lists what the ClusterRoles in a manifest grant.
func clusterPermissions(t *testing.T, manifest string) map[string]bool {
	t.Helper()
	granted := map[string]bool{}
	for dec := yaml.NewDecoder(strings.NewReader(manifest)); ; {
		var role struct {
			Kind  string
			Rules []struct {
				APIGroups     []string `yaml:"apiGroups"`
				Resources     []string
				ResourceNames []string `yaml:"resourceNames"`
				Verbs         []string
			}
		}
		if err := dec.Decode(&role); errors.Is(err, io.EOF) {
			return granted
		} else if err != nil {
			t.Fatal(err)
		}
		if role.Kind != "ClusterRole" {
			continue
		}
		for _, r := range role.Rules {
			for _, group := range r.APIGroups {
				for _, resource := range r.Resources {
					for _, verb := range r.Verbs {
						granted[strings.TrimSpace(verb+" "+group+"/"+resource+" "+strings.Join(r.ResourceNames, ","))] = true
					}
				}
			}
		}
	}
}

// Pods that serve the webhook come and go without a gap, and the observer,
// which holds the credentials, does not get the rights to change pods.
func TestInjectorIsApartFromTheObserver(t *testing.T) {
	type object struct {
		Kind     string
		Metadata struct{ Name string }
		Spec     struct {
			Replicas int
			Strategy struct {
				RollingUpdate struct {
					MaxUnavailable *int `yaml:"maxUnavailable"`
				} `yaml:"rollingUpdate"`
			}
			Selector struct {
				MatchLabels map[string]string `yaml:"matchLabels"`
			}
			Template struct {
				Metadata struct{ Labels map[string]string }
				Spec     struct {
					ServiceAccountName string `yaml:"serviceAccountName"`
					Volumes            []map[string]any
					Containers         []struct {
						Env []struct{ Name string }
					}
				}
			}
		}
		Rules []struct{ Resources, Verbs []string }
	}
	rendered, err := helmTemplate(t, "instrumentation.enabled=true,fullnameOverride=collectorctrl-operator")
	if err != nil {
		t.Fatal(rendered)
	}
	for name, manifest := range map[string]string{
		"chart":   rendered,
		"deploy/": read(t, "../deploy/rbac.yaml") + "\n---\n" + read(t, "../deploy/webhook.yaml") + "\n---\n" + read(t, "../deploy/deployment.yaml"),
	} {
		found := map[string]object{}
		for dec := yaml.NewDecoder(strings.NewReader(manifest)); ; {
			var o object
			var node yaml.Node
			if err := dec.Decode(&node); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			_ = node.Decode(&o) // other kinds have other shapes
			found[o.Kind+"/"+o.Metadata.Name] = o
		}
		observer, injector := found["Deployment/collectorctrl-operator"].Spec, found["Deployment/collectorctrl-operator-injector"].Spec
		if injector.Replicas < 2 || injector.Strategy.RollingUpdate.MaxUnavailable == nil || *injector.Strategy.RollingUpdate.MaxUnavailable != 0 {
			t.Errorf("%s: the injector is not highly available: %+v", name, injector.Strategy)
		}
		if _, ok := found["PodDisruptionBudget/collectorctrl-operator-injector"]; !ok {
			t.Errorf("%s: no disruption budget", name)
		}
		matches := true
		for k, v := range observer.Selector.MatchLabels {
			matches = matches && injector.Template.Metadata.Labels[k] == v
		}
		if matches || len(observer.Selector.MatchLabels) == 0 {
			t.Errorf("%s: the observer selects the injector's pods", name)
		}
		for _, v := range injector.Template.Spec.Volumes {
			if v["persistentVolumeClaim"] != nil || v["secret"] != nil {
				t.Errorf("%s: the injector mounts credentials: %v", name, v)
			}
		}
		for _, e := range injector.Template.Spec.Containers[0].Env {
			if strings.HasPrefix(e.Name, "OPAMP") {
				t.Errorf("%s: the injector gets %s", name, e.Name)
			}
		}
		if injector.Template.Spec.ServiceAccountName == observer.Template.Spec.ServiceAccountName {
			t.Errorf("%s: both use one service account", name)
		}
		for _, role := range []string{"ClusterRole/collectorctrl-operator", "ClusterRole/collectorctrl-operator-instrumentation"} {
			for _, r := range found[role].Rules {
				for _, verb := range r.Verbs {
					if r.Resources[0] != "collectormonitors/status" && verb != "get" && verb != "list" && verb != "watch" {
						t.Errorf("%s: the observer may %s %v", name, verb, r.Resources)
					}
				}
			}
		}
	}
}

func TestRawManifestsGrantWhatTheChartGrants(t *testing.T) {
	raw := clusterPermissions(t, read(t, "../deploy/rbac.yaml")+"\n---\n"+read(t, "../deploy/webhook.yaml"))
	// Without it a reverted canary that is Ready is never removed.
	if !raw["create /pods/eviction"] {
		t.Error("deploy/webhook.yaml does not grant create on pods/eviction")
	}
	rendered, err := helmTemplate(t, "instrumentation.enabled=true,fullnameOverride=collectorctrl-operator")
	if err != nil {
		t.Fatal(rendered)
	}
	want := clusterPermissions(t, rendered)
	if len(want) == 0 {
		t.Fatal("the chart renders no ClusterRole")
	}
	for p := range want {
		if !raw[p] {
			t.Errorf("deploy/ lacks a permission of the chart: %s", p)
		}
	}
}

// The operator logs a revert again on every pass until it sees the deletion.
func TestE2ECountsRevertedPodsOnce(t *testing.T) {
	def := regexp.MustCompile(`(?m)^reverted_pods\(\).*$`).FindString(read(t, "e2e-kind.sh"))
	if def == "" {
		t.Fatal("e2e-kind.sh has no reverted_pods function")
	}
	line := func(pod string) string {
		return "2026-12-29T18:00:00Z\tINFO\tinstrumentation\tcanary reverted\t" +
			`{"controller": "instrumentation", "workload": "Deployment/flaky", "namespace": "shop", "pod": "` + pod +
			`", "reason": "canary pod ` + pod + `: agent init container is crash-looping", "deletePod": true}` + "\n"
	}
	cmd := exec.Command("bash", "-c", def+"\nreverted_pods")
	cmd.Stdin = strings.NewReader(line("flaky-1-a") + "INFO\tstarting manager\n" + line("flaky-1-a") + line("flaky-1-b"))
	out, err := cmd.Output()
	if err != nil || string(out) != "flaky-1-a\nflaky-1-b\n" {
		t.Errorf("reverted_pods printed %q, %v", out, err)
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
		"../SECURITY.md":                  {"| 0.9.x | Yes |", "**Evicts** a failing canary pod", "`create` on `pods/eviction`", "their names and values are sent", "Image registries, only when"},
		"../docs/auto-instrumentation.md": {"## Turn it off", "## What can still stop a pod", "`pods/eviction`"},
		"../docs/installation.md":         {"## Sizing", "instrumentations.collectorctrl.io", "**the operator may be down**"},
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
