// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/collectorctrl/collectorctrl/internal/readiness"
	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
	"github.com/collectorctrl/collectorctrl/pkg/opamp"
)

// What the server accepts, copied from its repository, file
// internal/collectorctrl/data/k8s_instrumentation_readiness.go (enums and
// limits) and k8s_observation.go (text length, kinds, stack sources). A report
// that breaks one of these is rejected as a whole. Keep in step with it.
const (
	srvReportBytes = 8 << 20
	srvText        = 512
	srvItems       = 64
	srvWorkloads   = 2000
	srvContainers  = 32
	srvStack       = 253
	srvProfiles    = 200
	srvConditions  = 8
	srvLabels      = 10
	srvLabelKey    = 317 // prefix/name
	srvLabelText   = 63
)

func srvSet(values ...string) map[string]bool {
	out := map[string]bool{}
	for _, v := range values {
		out[v] = true
	}
	return out
}

var (
	srvVerdicts    = srvSet("conflict", "review", "ready", "unknown", "unsupported", "instrumented")
	srvLanguages   = srvSet("java", "nodejs", "python", "dotnet", "go", "native", "unknown")
	srvVendors     = srvSet("opentelemetry", "splunk", "datadog", "newrelic", "appdynamics", "dynatrace", "elastic", "instana", "unknown", "collectorctrl")
	srvStates      = srvSet("pending", "canary", "rolled-out", "reverted", "skipped")
	srvRequests    = srvSet("", "all", "canary")
	srvSources     = srvSet("literal", "configmap", "secret", "field", "resource", "envfrom-configmap", "envfrom-secret")
	srvModes       = srvSet("request", "selector")
	srvSeverities  = srvSet("blocker", "warning", "info")
	srvKinds       = srvSet("DaemonSet", "Deployment", "StatefulSet")
	srvStackSource = srvSet("", "annotation", "otel-operator", "helm-release", "argocd-app", "standalone")
	srvStatus      = srvSet("True", "False", "Unknown")
	srvCode        = regexp.MustCompile(`^[a-z_]{1,64}$`)
)

func checkServerContract(t *testing.T, rep opamp.InstrumentationReadiness) {
	t.Helper()
	bad := func(ok bool, format string, args ...any) {
		t.Helper()
		if !ok {
			t.Errorf("the server rejects this report: "+format, args...)
		}
	}
	texts := func(where string, max int, values ...string) {
		t.Helper()
		bad(len(values) <= max, "%s: %d values", where, len(values))
		for _, v := range values {
			bad(len(v) <= srvText, "%s: %d bytes", where, len(v))
		}
	}
	oneLine := func(s string) bool { return !strings.ContainsAny(s, "\r\n") }

	// Measure what is really sent, after JSON encoding replaced invalid UTF-8.
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	bad(len(raw) <= srvReportBytes, "%d bytes", len(raw))
	rep = opamp.InstrumentationReadiness{}
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	bad(rep.Source == "kubernetes-api" && rep.ClusterID != "" && !rep.ObservedAt.IsZero() && len(rep.ClusterName) <= 253, "provenance")
	bad(len(rep.Workloads) <= srvWorkloads && len(rep.Injectors) <= srvItems, "%d workloads, %d injectors", len(rep.Workloads), len(rep.Injectors))
	for k, n := range rep.Summary {
		bad(srvVerdicts[k] && n >= 0, "summary %s=%d", k, n)
	}
	for _, inj := range rep.Injectors {
		bad(inj.Name != "" && srvVendors[inj.Vendor] && srvModes[inj.Mode], "injector %s", inj.Vendor)
		texts("injector", srvItems, append([]string{inj.Name, inj.FailurePolicy}, inj.Webhooks...)...)
	}
	if ai := rep.AutoInstrumentation; ai != nil {
		bad(len(ai.Profiles) <= srvProfiles && ai.ProfileCount >= len(ai.Profiles), "%d of %d profiles", len(ai.Profiles), ai.ProfileCount)
		for _, p := range ai.Profiles {
			bad(p.Namespace != "" && p.Name != "" && len(p.Conditions) <= srvConditions && p.Pods >= 0, "profile %+v", p)
			texts("profile", 4, p.Namespace, p.Name, p.Endpoint, p.Protocol)
			for _, c := range p.Conditions {
				bad(c.Type != "" && srvStatus[c.Status] && oneLine(c.Message), "condition %+v", c)
				texts("condition", 3, c.Type, c.Reason, c.Message)
			}
		}
	}
	for ns, labels := range rep.NamespaceLabels {
		bad(ns != "" && len(labels) <= srvLabels, "labels of %q: %d", ns, len(labels))
		for k, v := range labels {
			bad(k != "" && len(k) <= srvLabelKey && len(v) <= srvLabelText, "label %s=%s", k, v)
		}
	}
	for _, w := range rep.Workloads {
		bad(w.Namespace != "" && w.Name != "" && srvKinds[w.Kind] && srvStackSource[w.StackSource] && srvVerdicts[w.Verdict], "workload %+v", w)
		bad(len(w.Stack) <= srvStack && len(w.Containers) > 0 && len(w.Containers) <= srvContainers, "workload %s: stack %d, containers %d", w.Name, len(w.Stack), len(w.Containers))
		texts("workload", 4, w.Namespace, w.Name, w.UID, w.Pod)
		if in := w.Instrumentation; in != nil {
			bad(in.ReadyPods >= 0 && in.Restarts >= 0 && in.Restarts <= 100000 && len(in.Revision) <= srvText, "evidence %+v", in)
			if e := in.LastExit; e != nil {
				bad(e.Container != "", "exit %+v", e)
				texts("exit", 2, e.Container, e.Reason)
			}
			bad(srvStates[in.State] && srvRequests[in.Requested] && in.Pods >= 0 && in.Pods <= 100000 && oneLine(in.Reason), "instrumentation %+v", in)
			texts("instrumentation", 2, in.Profile, in.Reason)
		}
		for _, c := range w.Containers {
			bad(c.Name != "" && srvLanguages[c.Language] && srvVerdicts[c.Verdict], "container %s", c.Name)
			texts("container", 3, c.Name, c.Image, c.LanguageSource)
			texts("reasons", srvItems, c.Reasons...)
			texts("selected_by", srvItems, c.SelectedBy...)
			bad(len(c.Agents) <= srvItems && len(c.Requests) <= srvItems && len(c.Launcher) <= srvItems && len(c.VendorEnv) <= 16 &&
				len(c.Findings) <= srvItems && len(c.OTelEnv) <= srvItems, "container %s: list length", c.Name)
			for _, f := range c.Findings {
				bad(srvCode.MatchString(f.Code) && srvSeverities[f.Severity], "finding %+v", f)
				texts("finding", 2, f.Subject, f.Message)
			}
			for _, a := range c.Agents {
				bad(srvVendors[a.Vendor] && srvLanguages[a.Language], "agent %+v", a)
				texts("agent", 2, a.Mechanism, a.Evidence)
			}
			for _, r := range c.Requests {
				bad(srvVendors[r.Vendor], "request %+v", r)
				texts("request", 2, r.Language, r.Via)
			}
			for _, v := range c.Launcher {
				bad(v.Name != "" && srvSources[v.Source] && v.OtherFlags >= 0, "launcher %+v", v)
				texts("launcher", srvItems, append([]string{v.Name}, v.Entries...)...)
				for _, e := range v.Entries {
					bad(oneLine(e), "launcher entry %q", e)
				}
			}
			for _, e := range c.VendorEnv {
				bad(srvVendors[e.Vendor] && len(e.Prefix) <= 32 && e.Count >= 0, "vendor env %+v", e)
			}
			for _, v := range c.OTelEnv {
				bad(strings.HasPrefix(v.Name, "OTEL_") && len(v.Name) <= 128 && srvSources[v.Source] && len(v.Value) <= 2048 && oneLine(v.Name+v.Value) &&
					(!v.Redacted || v.Value == "") && (v.Resolved || v.Value == ""), "otel variable %+v", v)
			}
		}
	}
}

// SERV-1: whatever one workload contains, the report stays acceptable and the
// other workloads in it are complete.
func TestReadinessContractWithAdversarialWorkloads(t *testing.T) {
	long := strings.Repeat("ä", 3000)
	java := func(edit func(*corev1.Container)) corev1.Container {
		c := corev1.Container{Name: "app", Image: "acme/app:1", Command: []string{"java", "-jar", "app.jar"}}
		if edit != nil {
			edit(&c)
		}
		return c
	}
	vars := func(prefix string, n int, value string) (out []corev1.EnvVar) {
		for i := range n {
			out = append(out, corev1.EnvVar{Name: fmt.Sprintf("%s%04d", prefix, i), Value: value})
		}
		return out
	}
	bad := map[string]client.Object{
		"line-break": appDeployment("shop", "line-break", java(func(c *corev1.Container) {
			c.Env = []corev1.EnvVar{{Name: "OTEL_RESOURCE_ATTRIBUTES", Value: "team=pay,\r\nenv=prod\n"}, {Name: "OTEL_X\nY", Value: "1"}}
		})),
		"many-otel":  appDeployment("shop", "many-otel", java(func(c *corev1.Container) { c.Env = vars("OTEL_V", 500, long) })),
		"long-names": appDeployment("shop", "long-names", java(func(c *corev1.Container) { c.Env = vars("OTEL_"+strings.Repeat("N", 200), 3, "x"); c.Image = long })),
		"python-path": appDeployment("shop", "python-path", java(func(c *corev1.Container) {
			c.Env = []corev1.EnvVar{{Name: "PYTHONPATH", Value: strings.Repeat("/lib:", 200) + "/" + long}, {Name: "LD_PRELOAD", Value: "/a\n/b"}}
		})),
		"agent-path": appDeployment("shop", "agent-path", java(func(c *corev1.Container) {
			c.Env = []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Value: "-javaagent:/opentelemetry/" + long}}
		})),
		"secrets": appDeployment("shop", "secrets", java(func(c *corev1.Container) {
			for i := range 200 {
				c.EnvFrom = append(c.EnvFrom, corev1.EnvFromSource{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: fmt.Sprintf("s%d", i)}}})
			}
		})),
		"bad-utf8": appDeployment("shop", "bad-utf8", java(func(c *corev1.Container) {
			c.Env = []corev1.EnvVar{{Name: "OTEL_SERVICE_NAME", Value: strings.Repeat("\xff", 1024)}}
		})),
	}
	stack := appDeployment("shop", "stack", java(nil))
	stack.Annotations = map[string]string{AnnStack: long}
	stack.Spec.Template.Labels[v1.LabelInstrumentJava] = "true"
	bad["stack"] = stack
	containers := appDeployment("shop", "containers", java(nil))
	for i := range 100 {
		containers.Spec.Template.Spec.Containers = append(containers.Spec.Template.Spec.Containers, corev1.Container{Name: fmt.Sprintf("c%d", i), Image: "acme/x"})
	}
	bad["containers"] = containers
	annotated := appDeployment("shop", "annotated", java(nil))
	annotated.Spec.Template.Annotations = map[string]string{}
	for i := range 200 {
		annotated.Spec.Template.Annotations[fmt.Sprintf("instrumentation.opentelemetry.io/inject-l%d", i)] = "true"
	}
	bad["annotated"] = annotated

	good := appDeployment("shop", "good", java(func(c *corev1.Container) { c.Env = []corev1.EnvVar{{Name: "OTEL_SERVICE_NAME", Value: "good"}} }))
	objects := []client.Object{good}
	for _, o := range bad {
		objects = append(objects, o)
	}
	hook := &admissionv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "instana"}}
	for i := range 100 {
		hook.Webhooks = append(hook.Webhooks, admissionv1.MutatingWebhook{Name: fmt.Sprintf("h%d.instana.io", i),
			Rules: []admissionv1.RuleWithOperations{{Operations: []admissionv1.OperationType{admissionv1.Create}, Rule: admissionv1.Rule{Resources: []string{"pods"}}}}})
	}
	objects = append(objects, hook)
	for i := range 250 {
		objects = append(objects, &v1.Instrumentation{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: fmt.Sprintf("ns%d", i)},
			Spec:   v1.InstrumentationSpec{Exporter: v1.ExporterSpec{Endpoint: "http://gw:4318"}},
			Status: v1.InstrumentationStatus{Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "PodsNotCreated", Message: "line\nbreak " + long}}}})
	}

	o := readinessFixture(t, true, objects...)
	o.InstrumentationEnabled = true
	o.ClusterName = long
	rep, err := o.Readiness(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rep = opamp.CleanReadiness(rep)
	checkServerContract(t, rep)

	if ai := rep.AutoInstrumentation; ai.ProfileCount != 250 || len(ai.Profiles) != srvProfiles {
		t.Errorf("%d of %d profiles reported", len(ai.Profiles), ai.ProfileCount)
	}
	if len(rep.Workloads) != len(bad)+1 || rep.Truncated {
		t.Fatalf("%d of %d workloads reported", len(rep.Workloads), len(bad)+1)
	}
	for _, w := range rep.Workloads {
		noted := findingOf(w, readiness.CodeEvidenceTruncated) != nil
		switch w.Name {
		case "good":
			if noted || len(w.Containers[0].OTelEnv) != 1 {
				t.Errorf("an ordinary workload was changed: %+v", w)
			}
		case "bad-utf8":
		default:
			if !noted {
				t.Errorf("%s: nothing says that evidence is missing", w.Name)
			}
		}
	}
}

// Workloads that are too large together lose detail; ordinary ones do not.
func TestReadinessContractWithHugeReport(t *testing.T) {
	big := func(name string) opamp.ReadinessWorkload {
		w := opamp.ReadinessWorkload{Namespace: "shop", Kind: "Deployment", Name: name, UID: name, Verdict: "review"}
		for i := range 32 {
			c := readiness.Container{Name: fmt.Sprintf("c%d", i), Image: strings.Repeat("i", 600), Language: "java", Verdict: "review"}
			for j := range 100 {
				text := strings.Repeat("<", 600)
				c.OTelEnv = append(c.OTelEnv, readiness.OTelVar{Name: fmt.Sprintf("OTEL_%d", j), Source: "literal", Resolved: true, Value: strings.Repeat("\"", 3000)})
				c.Findings = append(c.Findings, readiness.Finding{Code: "launcher_set", Severity: "info", Subject: text, Message: text})
				c.Agents = append(c.Agents, readiness.Agent{Vendor: "unknown", Language: "java", Mechanism: text, Evidence: text})
			}
			w.Containers = append(w.Containers, c)
		}
		return w
	}
	rep := opamp.InstrumentationReadiness{Source: "kubernetes-api", ClusterID: "c", ObservedAt: metav1.Now().Time}
	for i := range 5 {
		rep.Workloads = append(rep.Workloads, big(fmt.Sprintf("big%d", i)))
	}
	for i := range 1000 {
		rep.Workloads = append(rep.Workloads, opamp.ReadinessWorkload{Namespace: "shop", Kind: "Deployment", Name: fmt.Sprintf("app%d", i), UID: "u", Verdict: "ready",
			Containers: []readiness.Container{{Name: "app", Image: "acme/app", Language: "java", Verdict: "ready", OTelEnv: []readiness.OTelVar{{Name: "OTEL_SERVICE_NAME", Value: "x", Source: "literal", Resolved: true}}}}})
	}
	rep = opamp.CleanReadiness(rep)
	checkServerContract(t, rep)
	ordinary := 0
	for _, w := range rep.Workloads {
		if strings.HasPrefix(w.Name, "app") && len(w.Containers[0].OTelEnv) == 1 {
			ordinary++
		}
	}
	if ordinary != 1000 {
		t.Errorf("only %d of 1000 ordinary workloads are complete", ordinary)
	}
}
