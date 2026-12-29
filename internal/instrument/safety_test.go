// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package instrument

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/collectorctrl/collectorctrl/internal/readiness"
	v1 "github.com/collectorctrl/collectorctrl/operator/api/v1alpha1"
)

type configMaps map[string]map[string]string

func (m configMaps) lookupAll(name string) (map[string]string, bool) { d, ok := m[name]; return d, ok }
func (m configMaps) lookup(name, key string) (string, bool)          { v, ok := m[name][key]; return v, ok }

// kubeletEnv builds a container's environment like the kubelet does
// (makeEnvironmentVariables and third_party/forked/golang/expansion).
func kubeletEnv(t *testing.T, c corev1.Container, cms configMaps) map[string]string {
	t.Helper()
	env := map[string]string{}
	for _, src := range c.EnvFrom {
		if src.ConfigMapRef == nil {
			continue
		}
		data, ok := cms[src.ConfigMapRef.Name]
		if !ok && (src.ConfigMapRef.Optional == nil || !*src.ConfigMapRef.Optional) {
			t.Fatalf("container would not start: ConfigMap %s missing", src.ConfigMapRef.Name)
		}
		for k, v := range data {
			env[src.Prefix+k] = v
		}
	}
	for _, e := range c.Env {
		switch {
		case e.Value != "":
			env[e.Name] = kubeletExpand(e.Value, env)
		case e.ValueFrom == nil:
			env[e.Name] = ""
		case e.ValueFrom.ConfigMapKeyRef != nil:
			ref := e.ValueFrom.ConfigMapKeyRef
			v, ok := cms[ref.Name][ref.Key]
			if !ok {
				if ref.Optional != nil && *ref.Optional {
					continue
				}
				t.Fatalf("container would not start: ConfigMap %s key %s missing", ref.Name, ref.Key)
			}
			env[e.Name] = v
		case e.ValueFrom.SecretKeyRef != nil:
			env[e.Name] = "secret:" + e.ValueFrom.SecretKeyRef.Name
		case e.ValueFrom.FieldRef != nil:
			env[e.Name] = "field:" + e.ValueFrom.FieldRef.FieldPath
		}
	}
	return env
}

func kubeletExpand(input string, env map[string]string) string {
	read := func(in string) (string, bool, int) {
		switch in[0] {
		case '$':
			return in[0:1], false, 1
		case '(':
			for i := 1; i < len(in); i++ {
				if in[i] == ')' {
					return in[1:i], true, i + 1
				}
			}
			return "$(", false, 1
		default:
			return "$" + in[0:1], false, 1
		}
	}
	var buf strings.Builder
	checkpoint := 0
	for cursor := 0; cursor < len(input); cursor++ {
		if input[cursor] == '$' && cursor+1 < len(input) {
			buf.WriteString(input[checkpoint:cursor])
			name, isVar, advance := read(input[cursor+1:])
			if v, ok := env[name]; isVar && ok {
				buf.WriteString(v)
			} else if isVar {
				buf.WriteString("$(" + name + ")")
			} else {
				buf.WriteString(name)
			}
			cursor += advance
			checkpoint = cursor + 1
		}
	}
	return buf.String() + input[checkpoint:]
}

func cmRef(name, key string, opt *bool) *corev1.EnvVarSource {
	return &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key, Optional: opt}}
}

func secretRef(name string) *corev1.EnvVarSource {
	return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: "k"}}
}

func fromCM(name, prefix string, opt *bool) corev1.EnvFromSource {
	return corev1.EnvFromSource{Prefix: prefix, ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Optional: opt}}
}

func fromSecret(name, prefix string) corev1.EnvFromSource {
	return corev1.EnvFromSource{Prefix: prefix, SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}
}

func withCMs(pod *corev1.Pod, cms configMaps) Input {
	in := input(pod)
	in.Lookup, in.LookupAll = cms.lookup, cms.lookupAll
	return in
}

const agentFlag = "-javaagent:" + AgentJar

// The process must see exactly the flags it had, plus the agent, however
// JAVA_TOOL_OPTIONS is set (SECU-1, LIVE-9), also when a ConfigMap changes
// between admission and a container restart.
func TestLauncherKeepsTheValueTheProcessHad(t *testing.T) {
	jto := func(src *corev1.EnvVarSource) corev1.EnvVar {
		return corev1.EnvVar{Name: "JAVA_TOOL_OPTIONS", ValueFrom: src}
	}
	lit := func(name, v string) corev1.EnvVar { return corev1.EnvVar{Name: name, Value: v} }
	yes := ptr(true)
	for name, tc := range map[string]struct {
		env     []corev1.EnvVar
		envFrom []corev1.EnvFromSource
		cms     configMaps
		later   configMaps // what the container finds when it starts; nil: unchanged
		image   string
		want    string // without the agent flag
	}{
		"literal":                        {env: []corev1.EnvVar{lit("JAVA_TOOL_OPTIONS", "-Xmx1g")}, want: "-Xmx1g"},
		"literal with reference":         {env: []corev1.EnvVar{lit("HEAP", "-Xmx1g"), lit("JAVA_TOOL_OPTIONS", "$(HEAP) -Da=$$(HEAP) $(NOPE)"), lit("HEAP", "-Xmx2g")}, want: "-Xmx1g -Da=$(HEAP) $(NOPE)"},
		"configMapKeyRef":                {env: []corev1.EnvVar{jto(cmRef("jvm", "o", nil))}, cms: configMaps{"jvm": {"o": "-Xmx1g"}}, want: "-Xmx1g"},
		"values are not expanded":        {env: []corev1.EnvVar{lit("HEAP", "x"), jto(cmRef("jvm", "o", nil))}, cms: configMaps{"jvm": {"o": "-Da=$(HEAP) -Db=$$c"}}, want: "-Da=$(HEAP) -Db=$$c"},
		"optional key present":           {env: []corev1.EnvVar{jto(cmRef("jvm", "o", yes))}, cms: configMaps{"jvm": {"o": "-Xmx1g"}}, want: "-Xmx1g"},
		"optional key missing":           {env: []corev1.EnvVar{jto(cmRef("jvm", "o", yes))}, cms: configMaps{"jvm": {}}, want: ""},
		"optional map missing":           {env: []corev1.EnvVar{jto(cmRef("jvm", "o", yes))}, want: ""},
		"optional removed later":         {env: []corev1.EnvVar{jto(cmRef("jvm", "o", yes))}, cms: configMaps{"jvm": {"o": "-Xmx1g"}}, later: configMaps{}, want: ""},
		"optional missing, envFrom set":  {env: []corev1.EnvVar{jto(cmRef("jvm", "o", yes))}, envFrom: []corev1.EnvFromSource{fromCM("all", "", nil)}, cms: configMaps{"all": {"JAVA_TOOL_OPTIONS": "-Xall"}}, want: "-Xall"},
		"envFrom":                        {envFrom: []corev1.EnvFromSource{fromCM("jvm", "", nil)}, cms: configMaps{"jvm": {"JAVA_TOOL_OPTIONS": "-Xmx1g"}}, want: "-Xmx1g"},
		"envFrom last wins":              {envFrom: []corev1.EnvFromSource{fromCM("a", "", nil), fromCM("b", "", nil)}, cms: configMaps{"a": {"JAVA_TOOL_OPTIONS": "-Xfirst"}, "b": {"JAVA_TOOL_OPTIONS": "-Xsecond"}}, want: "-Xsecond"},
		"envFrom last without the key":   {envFrom: []corev1.EnvFromSource{fromCM("a", "", nil), fromCM("b", "", nil)}, cms: configMaps{"a": {"JAVA_TOOL_OPTIONS": "-Xfirst"}, "b": {"X": "y"}}, want: "-Xfirst"},
		"envFrom prefix":                 {envFrom: []corev1.EnvFromSource{fromCM("jvm", "JAVA_", nil)}, cms: configMaps{"jvm": {"TOOL_OPTIONS": "-Xprefixed", "JAVA_TOOL_OPTIONS": "-Xno"}}, want: "-Xprefixed"},
		"envFrom other prefix":           {envFrom: []corev1.EnvFromSource{fromCM("jvm", "APP_", nil)}, cms: configMaps{"jvm": {"JAVA_TOOL_OPTIONS": "-Xno"}}, want: ""},
		"envFrom optional map missing":   {envFrom: []corev1.EnvFromSource{fromCM("jvm", "", yes)}, want: ""},
		"envFrom optional appears later": {envFrom: []corev1.EnvFromSource{fromCM("jvm", "", yes)}, later: configMaps{"jvm": {"JAVA_TOOL_OPTIONS": "-Xlate"}}, want: "-Xlate"},
		"envFrom key removed later":      {envFrom: []corev1.EnvFromSource{fromCM("jvm", "", nil)}, cms: configMaps{"jvm": {"JAVA_TOOL_OPTIONS": "-Xmx1g"}}, later: configMaps{"jvm": {}}, want: ""},
		"explicit beats envFrom":         {env: []corev1.EnvVar{lit("JAVA_TOOL_OPTIONS", "-Xown")}, envFrom: []corev1.EnvFromSource{fromCM("jvm", "", nil)}, cms: configMaps{"jvm": {"JAVA_TOOL_OPTIONS": "-Xno"}}, want: "-Xown"},
		"image":                          {image: "-Da=$(HEAP) -Db=$$c", env: []corev1.EnvVar{lit("HEAP", "x")}, want: "-Da=$(HEAP) -Db=$$c"},
		"image behind envFrom":           {image: "-Ximage", envFrom: []corev1.EnvFromSource{fromCM("jvm", "", yes)}, want: "-Ximage"},
		"image, envFrom appears later":   {image: "-Ximage", envFrom: []corev1.EnvFromSource{fromCM("jvm", "", yes)}, later: configMaps{"jvm": {"JAVA_TOOL_OPTIONS": "-Xlate"}}, want: "-Xlate"},
	} {
		t.Run(name, func(t *testing.T) {
			pod := javaPod(tc.env...)
			pod.Spec.Containers[0].EnvFrom = tc.envFrom
			original := pod.Spec.Containers[0].DeepCopy()
			in := withCMs(pod, tc.cms)
			in.ImageEnv = func(string, string) (string, bool, error) { return tc.image, tc.image != "", nil }
			res := Decide(in)
			if !res.Injected {
				t.Fatalf("%+v", res)
			}
			Apply(pod, in, res)
			later := tc.later
			if later == nil {
				later = tc.cms
			}
			got := kubeletEnv(t, pod.Spec.Containers[0], later)
			if strings.TrimSpace(got["JAVA_TOOL_OPTIONS"]) != strings.TrimSpace(tc.want+" "+agentFlag) {
				t.Errorf("JAVA_TOOL_OPTIONS = %q, want %q and the agent", got["JAVA_TOOL_OPTIONS"], tc.want)
			}
			// Every other variable keeps its value.
			for k, v := range kubeletEnv(t, *original, later) {
				if k != "JAVA_TOOL_OPTIONS" && got[k] != v {
					t.Errorf("%s changed from %q to %q", k, v, got[k])
				}
			}
		})
	}
}

// SECU-1: a forged admission request gets a decision, never content.
func TestNoLookedUpValueLeavesTheOperator(t *testing.T) {
	const marker = "S3cr3t"
	cms := configMaps{"victim": {
		"url": "postgres://datadog:" + marker + "@db/x", "guid": marker, "on": "1", "agent": "-javaagent:/opt/" + marker + "/newrelic.jar",
		"attrs": "service.name=" + marker, "JAVA_TOOL_OPTIONS": "-D" + marker, "OTEL_SERVICE_NAME": marker, "OTEL_RESOURCE_ATTRIBUTES": "x=" + marker,
	}}
	from := func(name, key string) corev1.EnvVar {
		return corev1.EnvVar{Name: name, ValueFrom: cmRef("victim", key, nil)}
	}
	for name, tc := range map[string]struct {
		env     []corev1.EnvVar
		envFrom []corev1.EnvFromSource
		code    string
	}{
		"launcher":           {env: []corev1.EnvVar{from("JAVA_TOOL_OPTIONS", "url")}, code: CodeInjected},
		"envFrom":            {envFrom: []corev1.EnvFromSource{fromCM("victim", "", nil)}, code: CodeInjected},
		"attributes":         {env: []corev1.EnvVar{from("OTEL_RESOURCE_ATTRIBUTES", "attrs")}, code: CodeInjected},
		"java agent":         {env: []corev1.EnvVar{from("JAVA_TOOL_OPTIONS", "agent")}, code: CodeAgentPresent},
		"expanded agent":     {env: []corev1.EnvVar{from("A", "agent"), {Name: "JAVA_TOOL_OPTIONS", Value: "-Xmx1g $(A)"}}, code: CodeAgentPresent},
		"python path":        {env: []corev1.EnvVar{from("PYTHONPATH", "url")}, code: CodeAgentPresent},
		"preload":            {env: []corev1.EnvVar{from("LD_PRELOAD", "url")}, code: CodeAgentPresent},
		"any value as clr":   {env: []corev1.EnvVar{{Name: "CORECLR_ENABLE_PROFILING", Value: "1"}, from("CORECLR_PROFILER", "guid")}, code: CodeAgentPresent},
		"clr flag looked up": {env: []corev1.EnvVar{from("CORECLR_ENABLE_PROFILING", "on"), from("CORECLR_PROFILER", "guid")}, code: CodeAgentPresent},
	} {
		t.Run(name, func(t *testing.T) {
			pod := javaPod(tc.env...)
			pod.Spec.Containers[0].EnvFrom = tc.envFrom
			in := withCMs(pod, cms)
			res := Decide(in)
			Apply(pod, in, res)
			raw, _ := json.Marshal(pod)
			for _, secret := range []string{marker, "newrelic", "datadog"} {
				if strings.Contains(string(raw), secret) || strings.Contains(res.Reason, secret) {
					t.Errorf("%q leaked: %s", secret, raw)
				}
			}
			if res.Code != tc.code {
				t.Errorf("code %s, want %s (%s)", res.Code, tc.code, res.Reason)
			}
		})
	}

	// The same for an image only readable with the profile's credentials.
	pod := javaPod()
	in := input(pod)
	in.ImageEnv = func(string, string) (string, bool, error) { return "", true, ErrImageEnvPrivate }
	if res := Decide(in); res.Injected || res.Code != CodeLauncherUnreadable || !strings.Contains(res.Reason, "pod template") {
		t.Errorf("private image: %+v", res)
	}
	in.ImageEnv = func(string, string) (string, bool, error) { return "-javaagent:/dd.jar", true, nil }
	if res := Decide(in); res.Injected || res.Code != CodeAgentPresent {
		t.Errorf("agent in the image: %+v", res)
	}
}

// LIVE-9: what cannot be read may hold flags, unless the pod says it does not.
func TestUnreadableLauncherSourcesSkip(t *testing.T) {
	yes := ptr(true)
	for name, tc := range map[string]struct {
		env     []corev1.EnvVar
		envFrom []corev1.EnvFromSource
		want    string
		force   string // note when forced; "" when force does not help
	}{
		"required envFrom map":   {envFrom: []corev1.EnvFromSource{fromCM("gone", "", nil)}, want: CodeLauncherUnreadable, force: NoteConfigMapForced},
		"optional envFrom map":   {envFrom: []corev1.EnvFromSource{fromCM("gone", "", yes)}, want: CodeInjected, force: NoteImageEnvNotChecked},
		"unrelated prefix":       {envFrom: []corev1.EnvFromSource{fromCM("gone", "DB_", nil), fromSecret("db", "DB_")}, want: CodeInjected, force: NoteImageEnvNotChecked},
		"required key":           {env: []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", ValueFrom: cmRef("gone", "o", nil)}}, want: CodeLauncherUnreadable, force: NoteConfigMapForced},
		"envFrom Secret":         {envFrom: []corev1.EnvFromSource{fromSecret("s", "")}, want: CodeLauncherUnreadable, force: NoteEnvFromSecretForce},
		"Secret behind optional": {env: []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", ValueFrom: cmRef("gone", "o", yes)}}, envFrom: []corev1.EnvFromSource{fromSecret("s", "")}, want: CodeLauncherUnreadable, force: NoteEnvFromSecretForce},
		"Secret behind literal":  {env: []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Value: "-Xmx1g"}}, envFrom: []corev1.EnvFromSource{fromSecret("s", "")}, want: CodeInjected, force: NoteEnvFromSecretOTel},
		"defined twice":          {env: []corev1.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Value: "-Xa"}, {Name: "JAVA_TOOL_OPTIONS", Value: "-Xb"}}, want: CodeLauncherUnreadable},
		// A password from a Secret inside the options is common and expands as before.
		"Secret reference inside": {env: []corev1.EnvVar{{Name: "PW", ValueFrom: secretRef("tls")}, {Name: "JAVA_TOOL_OPTIONS", Value: "-Dpw=$(PW)"}}, want: CodeInjected, force: ""},
	} {
		t.Run(name, func(t *testing.T) {
			pod := javaPod(tc.env...)
			pod.Spec.Containers[0].EnvFrom = tc.envFrom
			in := withCMs(pod, configMaps{})
			if res := Decide(in); res.Code != tc.want {
				t.Fatalf("%+v", res)
			}
			pod.Annotations = map[string]string{AnnotationForce: "true"}
			if res := Decide(in); tc.force != "" && (!res.Injected || !contains(res.Notes, tc.force)) {
				t.Fatalf("forced: %+v", res)
			}
		})
	}
}

// LIVE-7, LIVE-8, V1-25: the application's OTEL_* settings win wherever they
// come from, and its resource attributes are merged, not replaced.
func TestApplicationOTelSettingsWin(t *testing.T) {
	const pod0 = "k8s.namespace.name=shop,k8s.pod.name=field:metadata.name,k8s.container.name=app,k8s.deployment.name=orders,deployment.environment=prod"
	for name, tc := range map[string]struct {
		env     []corev1.EnvVar
		envFrom []corev1.EnvFromSource
		cms     configMaps
		want    map[string]string // "" means not set
		note    string
	}{
		"nothing set": {want: map[string]string{"OTEL_SERVICE_NAME": "orders", "OTEL_RESOURCE_ATTRIBUTES": pod0, "OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf"}},
		"envFrom": {envFrom: []corev1.EnvFromSource{fromCM("otel", "", nil)},
			cms: configMaps{"otel": {"OTEL_SERVICE_NAME": "payments", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://team-gw:4317", "OTEL_TRACES_SAMPLER": "always_on"}},
			// Protocol, headers and sampler argument belong to the profile's own endpoint and sampler.
			want: map[string]string{"OTEL_SERVICE_NAME": "payments", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://team-gw:4317", "OTEL_EXPORTER_OTLP_PROTOCOL": "",
				"OTEL_EXPORTER_OTLP_HEADERS": "", "OTEL_TRACES_SAMPLER": "always_on", "OTEL_TRACES_SAMPLER_ARG": "", "OTEL_LOGS_EXPORTER": "none"}},
		"envFrom with prefix": {envFrom: []corev1.EnvFromSource{fromCM("otel", "OTEL_", nil)}, cms: configMaps{"otel": {"SERVICE_NAME": "payments"}},
			want: map[string]string{"OTEL_SERVICE_NAME": "payments"}},
		"service.name in literal attributes": {env: []corev1.EnvVar{{Name: "OTEL_RESOURCE_ATTRIBUTES", Value: "service.name=checkout, team=pay ,k8s.container.name=mine"}},
			want: map[string]string{"OTEL_SERVICE_NAME": "", "OTEL_RESOURCE_ATTRIBUTES": strings.Replace(pod0, "k8s.container.name=app,", "", 1) + ",service.name=checkout, team=pay ,k8s.container.name=mine"}},
		"attributes without service.name": {env: []corev1.EnvVar{{Name: "NODE", ValueFrom: secretRef("n")}, {Name: "OTEL_RESOURCE_ATTRIBUTES", Value: "team=pay,node=$(NODE),"}},
			want: map[string]string{"OTEL_SERVICE_NAME": "orders", "OTEL_RESOURCE_ATTRIBUTES": pod0 + ",team=pay,node=secret:n"}},
		"attributes from a ConfigMap key": {env: []corev1.EnvVar{{Name: "OTEL_RESOURCE_ATTRIBUTES", ValueFrom: cmRef("otel", "a", nil)}}, cms: configMaps{"otel": {"a": "service.name=checkout"}},
			want: map[string]string{"OTEL_SERVICE_NAME": "", "OTEL_RESOURCE_ATTRIBUTES": pod0 + ",service.name=checkout"}},
		"attributes from envFrom": {envFrom: []corev1.EnvFromSource{fromCM("otel", "", nil)}, cms: configMaps{"otel": {"OTEL_RESOURCE_ATTRIBUTES": "team=pay"}},
			want: map[string]string{"OTEL_SERVICE_NAME": "orders", "OTEL_RESOURCE_ATTRIBUTES": pod0 + ",team=pay"}},
		"optional attributes missing": {env: []corev1.EnvVar{{Name: "OTEL_RESOURCE_ATTRIBUTES", ValueFrom: cmRef("otel", "a", ptr(true))}},
			want: map[string]string{"OTEL_SERVICE_NAME": "orders", "OTEL_RESOURCE_ATTRIBUTES": pod0 + ","}},
		"attributes from a Secret": {env: []corev1.EnvVar{{Name: "OTEL_RESOURCE_ATTRIBUTES", ValueFrom: secretRef("otel")}}, note: NoteServiceNameUnread,
			want: map[string]string{"OTEL_SERVICE_NAME": "", "OTEL_RESOURCE_ATTRIBUTES": pod0 + ",secret:otel"}},
	} {
		t.Run(name, func(t *testing.T) {
			pod := javaPod(tc.env...)
			pod.Spec.Containers[0].EnvFrom = tc.envFrom
			in := withCMs(pod, tc.cms)
			in.Profile.Spec.Env = append(in.Profile.Spec.Env, corev1.EnvVar{Name: "OTEL_EXPORTER_OTLP_HEADERS", ValueFrom: secretRef("backend")})
			res := Decide(in)
			if !res.Injected || (tc.note != "" && !contains(res.Notes, tc.note)) {
				t.Fatalf("%+v", res)
			}
			Apply(pod, in, res)
			got := kubeletEnv(t, pod.Spec.Containers[0], tc.cms)
			for k, want := range tc.want {
				if got[k] != want {
					t.Errorf("%s = %q, want %q", k, got[k], want)
				}
			}
		})
	}
}

// PACK-03: a Secret the profile names need not exist in the pod's namespace.
func TestProfileReferencesAreOptionalInThePod(t *testing.T) {
	pod := javaPod()
	in := input(pod)
	in.Profile.Spec.Env = []corev1.EnvVar{{Name: "OTEL_EXPORTER_OTLP_HEADERS", ValueFrom: secretRef("backend")}}
	Apply(pod, in, Decide(in))
	for _, e := range pod.Spec.Containers[0].Env {
		if e.Name == "OTEL_EXPORTER_OTLP_HEADERS" && (e.Value != "" || e.ValueFrom.SecretKeyRef.Optional == nil || !*e.ValueFrom.SecretKeyRef.Optional) {
			t.Fatalf("%+v", e)
		}
	}
	if in.Profile.Spec.Env[0].ValueFrom.SecretKeyRef.Optional != nil {
		t.Fatal("the profile itself was changed")
	}
}

func resources(cpuReq, memReq, cpuLim, memLim string) corev1.ResourceRequirements {
	list := func(cpu, mem string) corev1.ResourceList {
		l := corev1.ResourceList{}
		if cpu != "" {
			l[corev1.ResourceCPU] = resource.MustParse(cpu)
		}
		if mem != "" {
			l[corev1.ResourceMemory] = resource.MustParse(mem)
		}
		return l
	}
	return corev1.ResourceRequirements{Requests: list(cpuReq, memReq), Limits: list(cpuLim, memLim)}
}

// LIVE-1, PACK-19, LIVE-11: the init container complies with what the
// application complies with, and does not change the quality of service class.
func TestInitContainerResourcesFollowTheApplication(t *testing.T) {
	inject := func(app, profile corev1.ResourceRequirements) corev1.ResourceRequirements {
		pod := javaPod()
		pod.Spec.Containers[0].Resources = app
		in := input(pod)
		in.Profile.Spec.Java.Resources = profile
		res := Decide(in)
		if !res.Injected {
			t.Fatalf("%+v", res)
		}
		Apply(pod, in, res)
		return pod.Spec.InitContainers[0].Resources
	}
	equal := func(a, b corev1.ResourceRequirements) bool {
		eq := func(x, y corev1.ResourceList) bool {
			return maps.EqualFunc(x, y, func(p, q resource.Quantity) bool { return p.Cmp(q) == 0 })
		}
		return eq(a.Requests, b.Requests) && eq(a.Limits, b.Limits)
	}
	guaranteed := resources("2", "4Gi", "2", "4Gi")
	guaranteed.Limits["nvidia.com/gpu"] = resource.MustParse("1")
	if got := inject(guaranteed, resources("10m", "32Mi", "200m", "128Mi")); !equal(got, resources("2", "4Gi", "2", "4Gi")) {
		t.Errorf("guaranteed: %+v", got)
	}
	if got := inject(resources("100m", "64Mi", "200m", ""), corev1.ResourceRequirements{}); !equal(got, resources("100m", "64Mi", "200m", "")) {
		t.Errorf("burstable: %+v", got)
	}
	if got := inject(corev1.ResourceRequirements{}, corev1.ResourceRequirements{}); len(got.Requests)+len(got.Limits) != 0 {
		t.Errorf("best effort: %+v", got)
	}
	if got := inject(corev1.ResourceRequirements{}, resources("10m", "32Mi", "", "")); !equal(got, resources("10m", "32Mi", "", "")) {
		t.Errorf("profile: %+v", got)
	}
}

// VSEC-1, LIVE-15: the init container starts where the application starts and
// has none of its rights.
func TestInitContainerSecurityContext(t *testing.T) {
	inject := func(podSC *corev1.PodSecurityContext, app *corev1.SecurityContext, ns, ann map[string]string) *corev1.SecurityContext {
		pod := javaPod()
		pod.Annotations = ann
		pod.Spec.SecurityContext = podSC
		pod.Spec.Containers[0].SecurityContext = app
		in := input(pod)
		in.NamespaceAnnotations = ns
		Apply(pod, in, Decide(in))
		sc := pod.Spec.InitContainers[0].SecurityContext
		if sc == nil || sc.Privileged == nil || *sc.Privileged || *sc.AllowPrivilegeEscalation || !*sc.ReadOnlyRootFilesystem ||
			len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" || len(sc.Capabilities.Add) != 0 {
			t.Fatalf("rights of the init container: %+v", sc)
		}
		return sc
	}
	priv := inject(nil, &corev1.SecurityContext{Privileged: ptr(true), Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_ADMIN"}}}, nil, nil)
	if priv.RunAsUser != nil {
		t.Errorf("privileged application: user %d", *priv.RunAsUser)
	}
	if sc := inject(&corev1.PodSecurityContext{RunAsNonRoot: ptr(true)}, nil, nil, nil); sc.RunAsUser == nil || *sc.RunAsUser == 0 {
		t.Errorf("runAsNonRoot on the pod, no user: %+v", sc)
	}
	if sc := inject(nil, &corev1.SecurityContext{RunAsNonRoot: ptr(true)}, nil, nil); sc.RunAsUser == nil || *sc.RunAsUser == 0 {
		t.Errorf("runAsNonRoot on the container, no user: %+v", sc)
	}
	if sc := inject(&corev1.PodSecurityContext{RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(1000))}, nil, nil, nil); sc.RunAsUser != nil {
		t.Errorf("the pod's user must apply: %d", *sc.RunAsUser)
	}
	profile := &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	if sc := inject(nil, &corev1.SecurityContext{RunAsUser: ptr(int64(1000650000)), RunAsGroup: ptr(int64(7)), RunAsNonRoot: ptr(true), SeccompProfile: profile}, nil, nil); *sc.RunAsUser != 1000650000 || *sc.RunAsGroup != 7 || !*sc.RunAsNonRoot || sc.SeccompProfile.Type != profile.Type {
		t.Errorf("application's user not kept: %+v", sc)
	}
	uidRange := map[string]string{openShiftUIDRange: "1000650000/10000"}
	if sc := inject(nil, &corev1.SecurityContext{RunAsNonRoot: ptr(true)}, uidRange, nil); sc.RunAsUser != nil {
		t.Errorf("OpenShift assigns the user, got %d", *sc.RunAsUser)
	}
	// This SCC has been applied and assigns no user; the image's own is root.
	for _, ns := range []map[string]string{nil, uidRange} {
		if sc := inject(nil, &corev1.SecurityContext{RunAsNonRoot: ptr(true)}, ns, map[string]string{openShiftSCC: "nonroot-v2"}); sc.RunAsUser == nil || *sc.RunAsUser != agentUser {
			t.Errorf("SCC without a user: %+v", sc)
		}
	}
	if sc := inject(nil, &corev1.SecurityContext{RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(1000650000))}, uidRange, map[string]string{openShiftSCC: "restricted-v2"}); *sc.RunAsUser != 1000650000 {
		t.Errorf("user assigned by OpenShift not kept: %d", *sc.RunAsUser)
	}
}

// LIVE-1: names the injection needs are taken.
func TestNameCollisionsSkip(t *testing.T) {
	mount := func(path string) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "x", MountPath: path}}
		}
	}
	for name, tc := range map[string]struct {
		change func(*corev1.Pod)
		want   string
	}{
		"mount path":        {mount("/collectorctrl/java"), CodeNameCollision},
		"mount path, slash": {mount("/collectorctrl/java/"), CodeNameCollision},
		"mount above":       {mount("/collectorctrl"), CodeNameCollision},
		"mount below":       {mount("/collectorctrl/java/lib"), CodeNameCollision},
		"mount next to it":  {mount("/collectorctrl/javascript"), CodeInjected},
		"device path": {func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeDevices = []corev1.VolumeDevice{{Name: "x", DevicePath: MountPath}}
		}, CodeNameCollision},
		"volume": {func(p *corev1.Pod) { p.Spec.Volumes = []corev1.Volume{{Name: VolumeName}} }, CodeNameCollision},
		"container": {func(p *corev1.Pod) {
			p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: InitContainerName, Image: "nginx"})
		}, CodeNameCollision},
		"variable": {func(p *corev1.Pod) {
			p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: launcherHelper, Value: "x"}}
		}, CodeNameCollision},
		"windows": {func(p *corev1.Pod) { p.Spec.OS = &corev1.PodOS{Name: corev1.Windows} }, CodeUnsupportedOS},
	} {
		t.Run(name, func(t *testing.T) {
			pod := javaPod()
			tc.change(pod)
			if res := Decide(input(pod)); res.Code != tc.want {
				t.Fatalf("%+v", res)
			}
		})
	}
}

// LIVE-5, PACK-03: a stored profile the CRD would reject today.
func TestInvalidProfileSkips(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*v1.InstrumentationSpec)
		field  string
	}{
		"request above limit": {func(s *v1.InstrumentationSpec) { s.Java.Resources = resources("", "1Gi", "", "1Mi") }, "spec.java.resources"},
		"unknown resource": {func(s *v1.InstrumentationSpec) {
			s.Java.Resources.Limits = corev1.ResourceList{"memroy": resource.MustParse("1")}
		}, "spec.java.resources"},
		"image":           {func(s *v1.InstrumentationSpec) { s.Java.Image = "Bad Image!!" }, "spec.java.image"},
		"grpc scheme":     {func(s *v1.InstrumentationSpec) { s.Exporter.Endpoint = "grpc://gw:4317" }, "spec.exporter.endpoint"},
		"endpoint spaces": {func(s *v1.InstrumentationSpec) { s.Exporter.Endpoint = "http://x y z" }, "spec.exporter.endpoint"},
		"grpc path": {func(s *v1.InstrumentationSpec) {
			s.Exporter.Endpoint, s.Exporter.Protocol = "http://gw:4317/v1", "grpc"
		}, "spec.exporter.endpoint"},
		"sampler":         {func(s *v1.InstrumentationSpec) { s.Sampler.Type = "banana" }, "spec.sampler.type"},
		"ratio":           {func(s *v1.InstrumentationSpec) { s.Sampler.Argument = "7" }, "spec.sampler.argument"},
		"ratio NaN":       {func(s *v1.InstrumentationSpec) { s.Sampler.Argument = "NaN" }, "spec.sampler.argument"},
		"propagator":      {func(s *v1.InstrumentationSpec) { s.Propagators = []string{"tracecontext", "zzz"} }, "spec.propagators[1]"},
		"attribute":       {func(s *v1.InstrumentationSpec) { s.ResourceAttributes = map[string]string{"a": "x,service.name=evil"} }, "spec.resourceAttributes"},
		"attribute empty": {func(s *v1.InstrumentationSpec) { s.ResourceAttributes = map[string]string{"a": ""} }, "spec.resourceAttributes"},
		"env name":        {func(s *v1.InstrumentationSpec) { s.Env[0].Name = "1 X" }, "spec.env[0]"},
		"env empty source": {func(s *v1.InstrumentationSpec) {
			s.Env[0] = corev1.EnvVar{Name: "A", ValueFrom: &corev1.EnvVarSource{}}
		}, "spec.env[0]"},
		"env two sources": {func(s *v1.InstrumentationSpec) { s.Env[0].ValueFrom = secretRef("s") }, "spec.env[0]"},
		"env field": {func(s *v1.InstrumentationSpec) {
			s.Env[0] = corev1.EnvVar{Name: "A", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.x"}}}
		}, "spec.env[0]"},
		"env incomplete key": {func(s *v1.InstrumentationSpec) { s.Env[0] = corev1.EnvVar{Name: "A", ValueFrom: cmRef("cm", "", nil)} }, "spec.env[0]"},
		"undecodable":        {func(s *v1.InstrumentationSpec) { s.DecodeError = "spec.java" }, "spec.java"},
	} {
		t.Run(name, func(t *testing.T) {
			pod := javaPod()
			in := input(pod)
			tc.change(&in.Profile.Spec)
			res := Decide(in)
			if res.Code != CodeProfileInvalid || !strings.Contains(res.Reason, tc.field) {
				t.Fatalf("%+v", res)
			}
			for _, value := range []string{"evil", "Bad Image", "banana", "x y z"} {
				if strings.Contains(res.Reason, value) {
					t.Errorf("reason repeats the value: %s", res.Reason)
				}
			}
			Apply(pod, in, res)
			if len(pod.Spec.InitContainers) != 0 || len(pod.Spec.Volumes) != 0 {
				t.Error("skipped pod was changed")
			}
		})
	}
	// What works today stays valid.
	for _, change := range []func(*v1.InstrumentationSpec){
		func(s *v1.InstrumentationSpec) {},
		func(s *v1.InstrumentationSpec) { s.Exporter.Endpoint = "http://$(NODE_IP):4318" },
		func(s *v1.InstrumentationSpec) { s.Exporter.Endpoint = "https://ingest.example.com/otlp" },
		func(s *v1.InstrumentationSpec) { s.Java.Resources = resources("10m", "32Mi", "200m", "128Mi") },
		func(s *v1.InstrumentationSpec) { s.Java.Image = "registry.corp:5000/otel/java_agent:2.33.1" },
		func(s *v1.InstrumentationSpec) {
			s.Java.Image = DefaultJavaImage + "@sha256:" + strings.Repeat("a", 64)
		},
		func(s *v1.InstrumentationSpec) { // a distribution with an own sampler
			s.Java.Image, s.Sampler.Type, s.Sampler.Argument = "splunk/java:2", "internal_root_off", ""
		},
	} {
		p := profile()
		change(&p.Spec)
		if err := ValidateProfile(p); err != nil {
			t.Errorf("%v", err)
		}
	}
}

// V1-27: without the list of injectors nobody knows whether another agent is added.
func TestUnknownInjectorsSkipWhenAnotherAgentIsRequested(t *testing.T) {
	pod := javaPod()
	in := input(pod)
	in.InjectorsChecked = false
	if res := Decide(in); !res.Injected || !contains(res.Notes, NoteInjectorsNotChecked) {
		t.Fatalf("no other request: %+v", res)
	}
	pod.Annotations = map[string]string{"instrumentation.opentelemetry.io/inject-java": "true"}
	if res := Decide(in); res.Injected || res.Code != CodeInjectorsUnknown {
		t.Fatalf("pod asks another injector: %+v", res)
	}
	pod.Annotations = nil
	in.NamespaceAnnotations = map[string]string{"instrumentation.opentelemetry.io/inject-java": "true"}
	if res := Decide(in); res.Injected || res.Code != CodeInjectorsUnknown {
		t.Fatalf("namespace asks another injector: %+v", res)
	}
	in.Injectors = []readiness.Injector{dynatraceInjector()}
	if res := Decide(in); res.Code != CodeInjectorPresent {
		t.Fatalf("a known injector still counts: %+v", res)
	}
}

func TestReasonFitsTheServer(t *testing.T) {
	pod := javaPod()
	pod.Annotations = map[string]string{v1.AnnotationInstrumentContainer: strings.Repeat("ä\n", 600)}
	in := input(pod)
	Apply(pod, in, Decide(in))
	if r := pod.Annotations[v1.AnnotationInstrumentationReason]; len(r) > 512 || strings.ContainsAny(r, "\r\n") || !strings.HasPrefix(r, CodeContainerNotFound) {
		t.Fatalf("%d bytes: %s", len(r), r)
	}
}

func TestExpandFollowsTheKubelet(t *testing.T) {
	env := map[string]string{"A": "1", "B": "$(A)"}
	known := map[string]resolved{}
	for k, v := range env {
		known[k] = resolved{text: v, known: true}
	}
	for _, s := range []string{"", "$", "a$", "$(A)", "$$(A)", "$$$(A)", "$(B)", "$(C)", "$(A", "$(", "$()", "$x$(A)", "$$", "$$$", "$(A)$(B)$$"} {
		if got, want := expand(s, known).text, kubeletExpand(s, env); got != want {
			t.Errorf("expand(%q) = %q, want %q", s, got, want)
		}
		if got := kubeletExpand(escape(s)+" x", env); got != s+" x" {
			t.Errorf("escape(%q) reads back as %q", s, got)
		}
	}
}
