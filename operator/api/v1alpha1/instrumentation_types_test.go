// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package v1alpha1

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"sigs.k8s.io/yaml"
)

// PACK-02: one stored object with a value the Go types reject must not fail
// the list, or the operator's cache never syncs and the operator exits.
func TestUndecodableProfileDoesNotFailTheList(t *testing.T) {
	s := runtime.NewScheme()
	if err := AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"apiVersion":"collectorctrl.io/v1alpha1","kind":"InstrumentationList","metadata":{"resourceVersion":"1"},"items":[
	 {"metadata":{"name":"bad","namespace":"a"},"spec":{"exporter":{"endpoint":"http://gw:4318"},"canary":{"maxRestarts":7,"autoRevert":false},
	  "java":{"resources":{"limits":{"memory":"128 MB"}}},"env":[{"name":"A","valueFrom":{"fieldRef":"x"}}]},
	  "status":{"workloads":[{"namespace":"a","kind":"Deployment","name":"w","revision":"r","mode":"canary","state":"reverted","pods":0}]}},
	 {"metadata":{"name":"good","namespace":"a"},"spec":{"exporter":{"endpoint":"http://gw:4318"},"java":{"resources":{"limits":{"memory":"128Mi"}}}}}]}`)
	obj, _, err := serializer.NewCodecFactory(s).UniversalDeserializer().Decode(raw, nil, nil)
	if err != nil {
		t.Fatalf("list not decodable: %v", err)
	}
	items := obj.(*InstrumentationList).Items
	bad, good := items[0], items[1]
	if bad.Spec.DecodeError != "spec.env, spec.java" {
		t.Errorf("DecodeError = %q", bad.Spec.DecodeError)
	}
	// The canary settings and reverts of its running pods still count.
	if bad.AutoRevertEnabled() || bad.MaxRestartsOrDefault() != 7 || bad.Spec.Exporter.Endpoint == "" {
		t.Errorf("readable fields lost: %+v", bad.Spec)
	}
	if _, ok := bad.Reverted("a", "Deployment", "w", "r"); !ok {
		t.Error("status lost")
	}
	if good.Spec.DecodeError != "" || good.Spec.Java.Resources.Limits.Memory().String() != "128Mi" {
		t.Errorf("good profile: %+v", good.Spec)
	}
}

// LIVE-5: the schema rejects what the pod or the agent would choke on.
func TestInstrumentationSchemaPatterns(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "crd-instrumentation.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(raw, &crd); err != nil {
		t.Fatal(err)
	}
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	java := spec.Properties["java"]
	resources := java.Properties["resources"]
	limits := resources.Properties["limits"]
	env := spec.Properties["env"].Items.Schema
	attributes := spec.Properties["resourceAttributes"]
	for name, tc := range map[string]struct {
		pattern   string
		good, bad []string
	}{
		"endpoint": {spec.Properties["exporter"].Properties["endpoint"].Pattern,
			[]string{"http://otel-agent.observability:4318", "https://a/otlp", "http://$(NODE_IP):4318", "http://[::1]:4318"},
			[]string{"grpc://gw:4317", "http://x y z", "http://", "http://a?b", "gw:4318"}},
		"quantity": {limits.AdditionalProperties.Schema.Pattern, []string{"128Mi", "0.5", "100m", "1e3", "2"}, []string{"128 MB", "-1", "", "1x"}},
		"image": {java.Properties["image"].Pattern,
			[]string{"", "ghcr.io/open-telemetry/opentelemetry-operator/autoinstrumentation-java:2.33.1", "localhost:5000/a_b/c-d"}, []string{"Bad Image!!", "a:b:c", "x@sha256:12"}},
		"env name":  {env.Properties["name"].Pattern, []string{"OTEL_X"}, []string{"", "1X", "A B", "A=B"}},
		"attribute": {attributes.AdditionalProperties.Schema.Pattern, []string{"prod", "a b=c"}, []string{"", " ", "x,service.name=evil", "a\nb"}},
	} {
		re, err := regexp.Compile(tc.pattern)
		if err != nil || tc.pattern == "" {
			t.Fatalf("%s: pattern %q: %v", name, tc.pattern, err)
		}
		for _, v := range tc.good {
			if !re.MatchString(v) {
				t.Errorf("%s: %q rejected", name, v)
			}
		}
		for _, v := range tc.bad {
			if re.MatchString(v) {
				t.Errorf("%s: %q accepted", name, v)
			}
		}
	}
	if len(resources.XValidations) == 0 || len(spec.XValidations) != 2 || resources.XPreserveUnknownFields != nil {
		t.Error("rules for request against limit, sampler or propagators are missing")
	}
}
