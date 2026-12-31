// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package opamp

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/collectorctrl/collectorctrl/internal/readiness"
)

// Limits of the CollectorCtrl server. It rejects a whole message when a single
// value breaks one, so everything is cleaned here, per workload, before it is
// sent. Copied from the server repository, internal/collectorctrl/data:
// k8s_instrumentation_readiness.go, k8s_observation.go, k8s_cluster_inventory.go.
const (
	maxText       = 512 // bytes; maxK8sTextLength
	maxStackText  = 253
	maxOTelName   = 128
	maxOTelValue  = 2048
	maxItems      = 64 // maxK8sReadinessItems
	maxWorkloads  = 2000
	maxContainers = 32
	maxCandidates = 2000
	maxRolledPods = 100000
	maxProfiles   = 200
	maxConditions = 8

	// The server counts an injector's name and failure policy, and a launcher
	// variable's name, against maxItems together with the list itself.
	maxInjectorHooks   = maxItems - 2
	maxLauncherEntries = maxItems - 1

	maxListItems   = 200 // maxK8sListItems
	maxRoleReasons = 16

	maxReadinessBytes   = 8 << 20
	maxInventoryBytes   = 4 << 20
	maxObservationBytes = 2 << 20
)

// cleaner makes values acceptable and remembers whether anything was lost.
type cleaner struct{ cut bool }

// text puts s on one line of valid UTF-8 with at most max bytes.
func (c *cleaner) text(s *string, max int) {
	out := strings.ToValidUTF8(*s, "?")
	if strings.ContainsFunc(out, unicode.IsControl) {
		out = strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, out))
	}
	if len(out) > max {
		c.cut = true
		end := max
		for end > 0 && !utf8.RuneStart(out[end]) {
			end--
		}
		out = out[:end]
	}
	*s = out
}

func (c *cleaner) texts(list []string, maxLen int) []string {
	list = capped(c, list, maxLen)
	for i := range list {
		c.text(&list[i], maxText)
	}
	return list
}

func capped[T any](c *cleaner, list []T, max int) []T {
	if len(list) > max {
		c.cut = true
		return list[:max]
	}
	return list
}

// CleanReadiness makes a report acceptable to the server. A workload that
// breaks a limit is shortened on its own and says so in a finding; the others
// are unaffected. The report's lists are changed in place.
func CleanReadiness(rep InstrumentationReadiness) InstrumentationReadiness {
	var header cleaner
	header.text(&rep.ClusterName, maxStackText)
	rep.Injectors = capped(&header, rep.Injectors, maxItems)
	for i := range rep.Injectors {
		inj := &rep.Injectors[i]
		header.text(&inj.Name, maxText)
		header.text(&inj.FailurePolicy, maxText)
		inj.Webhooks = header.texts(inj.Webhooks, maxInjectorHooks)
	}
	if len(rep.Workloads) > maxWorkloads {
		rep.Workloads, rep.Truncated = rep.Workloads[:maxWorkloads], true
	}
	for i := range rep.Workloads {
		cleanWorkload(&rep.Workloads[i])
	}
	if ai := rep.AutoInstrumentation; ai != nil {
		ai.Profiles = capped(&header, ai.Profiles, maxProfiles)
		for i := range ai.Profiles {
			p := &ai.Profiles[i]
			for _, s := range []*string{&p.Namespace, &p.Name, &p.Endpoint, &p.Protocol} {
				header.text(s, maxText)
			}
			p.Pods = min(p.Pods, maxRolledPods)
			p.Conditions = capped(&header, p.Conditions, maxConditions)
			for j := range p.Conditions {
				c := &p.Conditions[j]
				for _, s := range []*string{&c.Type, &c.Status, &c.Reason, &c.Message} {
					header.text(s, maxText)
				}
			}
		}
	}
	fitReadiness(&rep, maxReadinessBytes)
	return rep
}

func cleanWorkload(w *ReadinessWorkload) {
	var c cleaner
	for _, s := range []*string{&w.Namespace, &w.Name, &w.UID, &w.Pod} {
		c.text(s, maxText)
	}
	c.text(&w.Stack, maxStackText)
	w.Containers = capped(&c, w.Containers, maxContainers)
	if st := w.Instrumentation; st != nil {
		c.text(&st.Profile, maxText)
		c.text(&st.Reason, maxText)
		c.text(&st.Revision, maxText)
		st.Pods = min(st.Pods, maxRolledPods)
		st.ReadyPods, st.Restarts = min(st.ReadyPods, maxRolledPods), min(st.Restarts, maxRolledPods)
		if e := st.LastExit; e != nil {
			c.text(&e.Container, maxText)
			c.text(&e.Reason, maxText)
		}
	}
	for i := range w.Containers {
		cleanContainer(&w.Containers[i])
	}
	if c.cut && len(w.Containers) > 0 {
		noteTruncated(&w.Containers[0])
	}
}

func cleanContainer(r *readiness.Container) {
	var c cleaner
	for _, s := range []*string{&r.Name, &r.Image, &r.LanguageSource} {
		c.text(s, maxText)
	}
	r.SelectedBy = c.texts(r.SelectedBy, maxItems)
	r.Agents = capped(&c, r.Agents, maxItems)
	for i := range r.Agents {
		c.text(&r.Agents[i].Mechanism, maxText)
		c.text(&r.Agents[i].Evidence, maxText)
	}
	r.Requests = capped(&c, r.Requests, maxItems)
	for i := range r.Requests {
		c.text(&r.Requests[i].Language, maxText)
		c.text(&r.Requests[i].Via, maxText)
	}
	r.Launcher = capped(&c, r.Launcher, maxItems)
	for i := range r.Launcher {
		c.text(&r.Launcher[i].Name, maxText)
		r.Launcher[i].Entries = c.texts(r.Launcher[i].Entries, maxLauncherEntries)
	}
	vars := make([]readiness.OTelVar, 0, len(r.OTelEnv))
	for _, v := range r.OTelEnv {
		if name := v.Name; len(name) > maxOTelName || strings.ContainsFunc(name, unicode.IsControl) {
			c.cut = true // a shortened name would be another variable
			continue
		}
		c.text(&v.Value, maxOTelValue)
		vars = append(vars, v)
	}
	r.OTelEnv = capped(&c, vars, maxItems)
	for i := range r.Findings {
		c.text(&r.Findings[i].Subject, maxText)
		c.text(&r.Findings[i].Message, maxText)
	}
	if len(r.Findings) > maxItems {
		c.cut = true
	}
	r.Reasons = c.texts(r.Reasons, maxItems)
	if c.cut {
		noteTruncated(r)
	}
}

// noteTruncated adds the finding that says evidence is missing, once. When the
// list is full the least severe findings make room for it.
func noteTruncated(r *readiness.Container) {
	for _, f := range r.Findings {
		if f.Code == readiness.CodeEvidenceTruncated {
			return
		}
	}
	keepFindings(r, maxItems-1)
	note := readiness.Finding{Code: readiness.CodeEvidenceTruncated, Severity: readiness.SeverityInfo,
		Message: "This container has more settings than one report can hold; some are shortened or left out"}
	r.Findings = append(r.Findings, note)
	r.Reasons = append(r.Reasons, note.Message)
}

// keepFindings keeps the n most severe findings; Reasons mirrors them.
func keepFindings(r *readiness.Container, n int) {
	if len(r.Findings) <= n && len(r.Reasons) <= n {
		return
	}
	kept := make([]readiness.Finding, 0, n+1)
	for _, severity := range []string{readiness.SeverityBlocker, readiness.SeverityWarning, readiness.SeverityInfo} {
		for _, f := range r.Findings {
			if f.Severity == severity && len(kept) < n {
				kept = append(kept, f)
			}
		}
	}
	r.Findings, r.Reasons = kept, make([]string, 0, n+1)
	for _, f := range kept {
		r.Reasons = append(r.Reasons, f.Message)
	}
}

// fitReadiness keeps the encoded report within max bytes. Only workloads
// larger than an equal share lose detail. If that is not enough, the largest
// workloads are left out, so ordinary ones stay visible.
func fitReadiness(rep *InstrumentationReadiness, max int) {
	total := encodedSize(rep)
	if total <= max {
		return
	}
	share := max / (len(rep.Workloads) + 1) / 2
	sizes := make([]int, len(rep.Workloads))
	for i := range rep.Workloads {
		w := &rep.Workloads[i]
		if sizes[i] = encodedSize(w); sizes[i] <= share {
			continue
		}
		var c cleaner
		for j := range w.Containers {
			r := &w.Containers[j]
			r.Launcher, r.OTelEnv, r.VendorEnv, r.Requests = nil, nil, nil, nil
			r.Agents, r.SelectedBy = capped(&c, r.Agents, 8), capped(&c, r.SelectedBy, 8)
			keepFindings(r, 8)
			noteTruncated(r)
		}
		total -= sizes[i]
		sizes[i] = encodedSize(w)
		total += sizes[i]
	}
	for total > max && len(rep.Workloads) > 0 {
		if !rep.Truncated {
			rep.Truncated = true
			total += len(`,"truncated":true`)
		}
		largest := 0
		for i := range sizes {
			if sizes[i] > sizes[largest] {
				largest = i
			}
		}
		total -= sizes[largest] + 1
		rep.Workloads = append(rep.Workloads[:largest], rep.Workloads[largest+1:]...)
		sizes = append(sizes[:largest], sizes[largest+1:]...)
	}
}

func encodedSize(v any) int {
	raw, _ := json.Marshal(v)
	return len(raw)
}

func cleanInventory(inv ClusterInventory) ClusterInventory {
	var c cleaner
	c.text(&inv.ClusterName, maxStackText)
	if len(inv.Collectors) > maxCandidates {
		inv.Collectors, inv.Truncated = inv.Collectors[:maxCandidates], true
	}
	for i := range inv.Collectors {
		w := &inv.Collectors[i]
		for _, s := range []*string{&w.Namespace, &w.Name, &w.UID, &w.Container, &w.Image} {
			c.text(s, maxText)
		}
		c.text(&w.Stack, maxStackText)
	}
	for encodedSize(inv) > maxInventoryBytes {
		inv.Collectors, inv.Truncated = inv.Collectors[:len(inv.Collectors)*9/10], true
	}
	return inv
}

func cleanObservation(o Observation) Observation {
	var c cleaner
	c.text(&o.Stack, maxStackText)
	c.text(&o.ConfigError, maxText)
	// Copies: these lists belong to the caller's analysis.
	o.RoleReasons = c.texts(append([]string(nil), o.RoleReasons...), maxRoleReasons)
	o.Receivers = c.texts(append([]string(nil), o.Receivers...), maxListItems)
	o.Processors = c.texts(append([]string(nil), o.Processors...), maxListItems)
	o.Exporters = c.texts(append([]string(nil), o.Exporters...), maxListItems)
	o.Exports = append([]ExportEdge(nil), capped(&c, o.Exports, maxListItems)...)
	for i := range o.Exports {
		e := &o.Exports[i]
		for _, s := range []*string{&e.Exporter, &e.Endpoint, &e.Namespace, &e.Name, &e.Service} {
			c.text(s, maxText)
		}
	}
	if o.ConfigYAML != "" && encodedSize(o) > maxObservationBytes {
		c.cut, o.ConfigYAML = true, "" // the hash still identifies the content
		msg := fmt.Sprintf("configuration content left out: the observation would exceed %d MiB", maxObservationBytes>>20)
		if o.ConfigError == "" {
			o.ConfigError = msg
		}
	}
	return o
}
