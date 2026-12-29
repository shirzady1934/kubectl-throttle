// SPDX-License-Identifier: GPL-3.0-or-later

// Package report merges the probes' data into verdicts and prints them.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/shirzady1934/kubectl-throttle/internal/hist"
	"github.com/shirzady1934/kubectl-throttle/internal/session"
	"github.com/shirzady1934/kubectl-throttle/internal/suggest"
	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

// Port is the verdict for one container port.
type Port struct {
	Container      string          `json:"container"`
	Port           int             `json:"port"`
	TLSFirst       bool            `json:"tlsFirst,omitempty"` // first two windows of TLS connections, not in the headline
	Requests       int64           `json:"requests"`
	P50Ns          float64         `json:"p50Ns"`
	P99Ns          float64         `json:"p99Ns"`
	Share          float64         `json:"throttleShare"`
	Verdict        string          `json:"verdict"`
	Suggestion     *suggest.Result `json:"suggestion,omitempty"`
	ClampedBuckets int             `json:"clampedBuckets,omitempty"`
	// P99UpperNs is the p99 if every request left out at a hook gap (up to
	// two per gap) had been slower than all measured ones (set only when
	// there were gaps).
	P99UpperNs float64 `json:"p99UpperNs,omitempty"`
}

// Container is the per-container data.
type Container struct {
	Name             string   `json:"name"`
	ThrottledPeriods int64    `json:"throttledPeriods"`
	ThrottledUs      int64    `json:"throttledUs"`
	Runs             int64    `json:"runs"`
	MissedRuns       int64    `json:"missedRuns"`
	Coverage         Coverage `json:"coverage"`
	Restarted        []string `json:"restartedPods,omitempty"`
}

// Coverage sums the coverage counters.
type Coverage struct {
	NewConns       int64 `json:"newConns"`
	Adopted        int64 `json:"adopted"`
	HealthExcluded int64 `json:"healthExcluded"`
	TooLong        int64 `json:"tooLong"`
	NoSend         int64 `json:"noSend"`
	Corrections    int64 `json:"corrections"`
	EarlyData      int64 `json:"earlyData"`
	ThrottleEvents int64 `json:"throttleEvents"`
	HookGaps       int64 `json:"hookGaps,omitempty"` // windows dropped: a skipped hook run hid a boundary
}

// Report is the whole output.
type Report struct {
	Session      string            `json:"session"`
	Workload     string            `json:"workload"`
	Window       string            `json:"window"`
	MaxShare     float64           `json:"maxShare"`
	Ports        []Port            `json:"ports"`
	Containers   []Container       `json:"containers"`
	NotCovered   map[string]string `json:"notCovered,omitempty"`
	Skipped      []string          `json:"skipped,omitempty"`
	Warnings     []string          `json:"warnings,omitempty"`
	Approximate  bool              `json:"approximate,omitempty"`
	TrialCommand string            `json:"trialCommand,omitempty"`
	Targets      []string          `json:"targetProblems,omitempty"` // targets not found or without a quota
	PodLimit     bool              `json:"podLevelLimit,omitempty"`
	// HookMisses sums, per BPF program, the runs the kernel skipped on
	// covered nodes during the counting window.
	HookMisses map[string]uint64 `json:"hookMisses,omitempty"`

	runs map[string][]wire.Runs
}

type portKey struct {
	container string
	port      int
	tls       bool
}

// Build merges the covered nodes' final summaries. With a pod-level CPU
// limit there is no suggestion: exposure only.
func Build(nodes map[string]*session.Node, maxShare float64, podLimit bool) *Report {
	r := &Report{MaxShare: maxShare, NotCovered: map[string]string{}, PodLimit: podLimit}
	hs := map[portKey]*hist.H{}
	runs := map[string][]wire.Runs{}
	ctrs := map[string]*Container{}
	names := make([]string, 0, len(nodes))
	for n := range nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		n := nodes[name]
		if !n.Covered() {
			r.NotCovered[name] = n.Reason()
			continue
		}
		f := n.Final()
		if f == nil {
			r.NotCovered[name] = "no summary"
			continue
		}
		if n.Header != nil {
			for _, t := range n.Header.Targets {
				switch {
				case !t.Found:
					r.Targets = append(r.Targets, fmt.Sprintf("%s/%s on %s not measured: %s", t.Pod, t.Container, name, t.Error))
				case !t.Quota:
					r.Targets = append(r.Targets, fmt.Sprintf("%s/%s on %s has no quota (cpu.max is max)", t.Pod, t.Container, name))
				}
				if t.BurstUs > 0 {
					r.Warnings = append(r.Warnings, fmt.Sprintf("%s/%s has cpu.max.burst %dµs, which the suggestion ignores", t.Pod, t.Container, t.BurstUs))
				}
			}
		}
		if !f.Final {
			r.Warnings = append(r.Warnings, fmt.Sprintf("node %s: no final summary, using the last checkpoint", name))
		}
		if n.Header != nil && n.Header.LowConfidence {
			r.Warnings = append(r.Warnings, fmt.Sprintf("node %s: nohz_full CPUs on a kernel before 6.6; the suggestion is low confidence", name))
		}
		if len(n.Missing) > 0 {
			r.Warnings = append(r.Warnings, fmt.Sprintf("node %s: %d records had missing parts", name, len(n.Missing)))
		}
		if len(f.Flags) > 0 {
			r.Approximate = true
		}
		for prog, n := range f.HookMisses {
			if r.HookMisses == nil {
				r.HookMisses = map[string]uint64{}
			}
			r.HookMisses[prog] += n
		}
		if w, approx := hookWarning(name, f); w != "" {
			r.Warnings = append(r.Warnings, w)
			r.Approximate = r.Approximate || approx
		}
		for _, kh := range f.Hists {
			k := portKey{kh.Container, kh.Port, kh.TLSFirst}
			h := hs[k]
			if h == nil {
				h = &hist.H{}
				hs[k] = h
			}
			h.FromSparse(kh.Buckets)
		}
		for _, ru := range f.Runs {
			runs[ru.Container] = append(runs[ru.Container], ru)
		}
		for _, cv := range f.Coverage {
			c := ctrs[cv.Container]
			if c == nil {
				c = &Container{Name: cv.Container}
				ctrs[cv.Container] = c
			}
			c.ThrottledPeriods += cv.ThrottledPeriods
			c.ThrottledUs += cv.ThrottledUs
			c.Coverage.NewConns += cv.NewConns
			c.Coverage.Adopted += cv.Adopted
			c.Coverage.HealthExcluded += cv.HealthExcluded
			c.Coverage.TooLong += cv.TooLong
			c.Coverage.NoSend += cv.NoSend
			c.Coverage.Corrections += cv.Corrections
			c.Coverage.EarlyData += cv.EarlyData
			c.Coverage.ThrottleEvents += cv.ThrottleEvents
			c.Coverage.HookGaps += cv.HookGaps
			if cv.Restarted {
				c.Restarted = append(c.Restarted, cv.Pod)
			}
		}
	}
	for c, rs := range runs {
		ct := ctrs[c]
		if ct == nil {
			ct = &Container{Name: c}
			ctrs[c] = ct
		}
		for _, ru := range rs {
			ct.Runs += ru.Count
			ct.MissedRuns += ru.Missed
		}
	}
	keys := make([]portKey, 0, len(hs))
	for k := range hs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.container != b.container {
			return a.container < b.container
		}
		if a.port != b.port {
			return a.port < b.port
		}
		return !a.tls && b.tls
	})
	for _, k := range keys {
		h := hs[k]
		p := Port{Container: k.container, Port: k.port, TLSFirst: k.tls}
		p.ClampedBuckets = h.Clamp()
		p.Requests = h.Total()
		p.P50Ns = h.Quantile(0.50)
		p.P99Ns = h.Quantile(0.99)
		if ct := ctrs[k.container]; ct != nil && ct.Coverage.HookGaps > 0 && !k.tls {
			up := *h
			// Two requests lost back to back count as one gap.
			up.AddBucket(hist.NBuckets-1, 2*ct.Coverage.HookGaps, 0)
			p.P99UpperNs = up.Quantile(0.99)
		}
		p.Share = h.Share(0.99)
		p.Verdict = suggest.Verdict(p.Requests, p.Share, maxShare)
		if p.Verdict == suggest.Suspect && !k.tls {
			var s suggest.Result
			if podLimit {
				s = suggest.Result{CantTell: true, Reason: "pod-level CPU limit: exposure only, no suggestion"}
			} else {
				s = suggest.Suggest(p.Share, p.P99Ns, maxShare, runs[k.container])
			}
			p.Suggestion = &s
		}
		r.Ports = append(r.Ports, p)
	}
	cn := make([]string, 0, len(ctrs))
	for c := range ctrs {
		cn = append(cn, c)
	}
	sort.Strings(cn)
	for _, c := range cn {
		r.Containers = append(r.Containers, *ctrs[c])
	}
	if len(r.NotCovered) == 0 {
		r.NotCovered = nil
	}
	r.runs = runs
	return r
}

// FirstGridValue returns the smallest grid value of a suspect container
// whose suggestion is "can't tell", and the port, for a trial that probes
// the effect; 0 otherwise.
func (r *Report) FirstGridValue(container string) (int64, int) {
	if r.PodLimit {
		return 0, 0
	}
	for _, p := range r.Ports {
		if p.Container != container || p.Suggestion == nil || !p.Suggestion.CantTell {
			continue
		}
		var first int64
		for _, ru := range r.runs[container] {
			for _, g := range ru.Grid {
				if first == 0 || g.MilliCPU < first {
					first = g.MilliCPU
				}
			}
		}
		return first, p.Port
	}
	return 0, 0
}

// Suggested returns the largest per-port suggestion of a container and the
// port it came from, or 0.
func (r *Report) Suggested(container string) (int64, int) {
	var best int64
	port := 0
	for _, p := range r.Ports {
		if p.Container != container || p.Suggestion == nil || p.Suggestion.Suggested == nil {
			continue
		}
		if m := p.Suggestion.Suggested.MilliCPU; m > best {
			best, port = m, p.Port
		}
	}
	return best, port
}

func ms(ns float64) string {
	if ns == 0 {
		return "-"
	}
	d := time.Duration(ns)
	if d < time.Millisecond {
		return fmt.Sprintf("%.0fµs", ns/1e3)
	}
	return fmt.Sprintf("%.1fms", ns/1e6)
}

// Print writes the report as a table or JSON.
func (r *Report) Print(w io.Writer, format string) error {
	if format == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	fmt.Fprintf(w, "Session %s, %s, %s counted, budget %.0f%% of the tail.\n\n", r.Session, r.Workload, r.Window, r.MaxShare*100)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CONTAINER\tPORT\tREQUESTS\tP50\tP99\tTHROTTLE SHARE OF P99\tVERDICT")
	for _, p := range r.Ports {
		port := fmt.Sprint(p.Port)
		if p.TLSFirst {
			port += " (TLS first windows)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%.1f%%\t%s\n", p.Container, port, p.Requests, ms(p.P50Ns), ms(p.P99Ns), p.Share*100, p.Verdict)
	}
	_ = tw.Flush()
	for _, p := range r.Ports {
		s := p.Suggestion
		if s == nil {
			continue
		}
		fmt.Fprintf(w, "\n%s:%d is suspect: %.0f%% of its p99 tail overlaps throttled runs.\n", p.Container, p.Port, p.Share*100)
		switch {
		case s.CantTell:
			fmt.Fprintf(w, "  Suggested limit: can't tell (%s).\n", s.Reason)
		case s.Suggested != nil:
			fmt.Fprintf(w, "  Suggested limit (estimate): %dm → predicted share %.1f%%, p99 %s → %s.\n",
				s.Suggested.MilliCPU, s.Suggested.Share*100, ms(p.P99Ns), ms(s.Suggested.P99Ns))
		}
		if s.NoWaitShare > 0 {
			fmt.Fprintf(w, "  %.0f%% of the throttled time had no waiting CPU and is kept as is (conservative).\n", s.NoWaitShare*100)
		}
		if s.LowConfidence {
			fmt.Fprintln(w, "  Low confidence: nohz_full CPUs on a kernel before 6.6.")
		}
		fmt.Fprintln(w, "  Run trial to measure the effect; this is a bound, not proof.")
	}
	if r.TrialCommand != "" {
		fmt.Fprintf(w, "\nNext: %s\n", r.TrialCommand)
	}
	for _, c := range r.Containers {
		fmt.Fprintf(w, "\n%s: %d throttled periods (%s throttled), %d throttled runs (%d missed); connections %d new, %d adopted; %d health checks excluded, %d too long, %d without a response.\n",
			c.Name, c.ThrottledPeriods, time.Duration(c.ThrottledUs)*time.Microsecond, c.Runs, c.MissedRuns,
			c.Coverage.NewConns, c.Coverage.Adopted, c.Coverage.HealthExcluded, c.Coverage.TooLong, c.Coverage.NoSend)
		if len(c.Restarted) > 0 {
			fmt.Fprintf(w, "  partial: restarted in %s\n", strings.Join(c.Restarted, ", "))
		}
		if c.Coverage.HookGaps > 0 {
			fmt.Fprintf(w, "  %d requests left out at hook gaps (see the warnings).\n", c.Coverage.HookGaps)
		}
	}
	for _, p := range r.Ports {
		if p.P99UpperNs > 0 {
			fmt.Fprintf(w, "%s:%d: if every left-out request was slower than all measured ones, p99 would be %s.\n",
				p.Container, p.Port, ms(p.P99UpperNs))
		}
	}
	if r.Approximate {
		fmt.Fprintln(w, "\nTotals are approximate: see the warnings.")
	}
	for _, n := range slices.Sorted(maps.Keys(r.NotCovered)) {
		fmt.Fprintf(w, "\nNode %s not covered: %s\n", n, r.NotCovered[n])
	}
	for _, s := range r.Targets {
		fmt.Fprintf(w, "Target: %s\n", s)
	}
	for _, s := range r.Skipped {
		fmt.Fprintf(w, "Skipped: %s\n", s)
	}
	for _, s := range r.Warnings {
		fmt.Fprintf(w, "Warning: %s\n", s)
	}
	return nil
}

// hookWarning explains hook runs the kernel skipped on a node during the
// counting window, and reports whether they made the data approximate. A
// tracing program is skipped while another run of it is preempted or
// interrupted on the same CPU, which happens on crowded CPUs. A skipped
// receive or send hook would merge two requests into one window; the probe
// drops such windows instead and counts them as hook gaps. A skipped throttle
// hook can leave exposure low.
func hookWarning(node string, f *wire.Cumulative) (string, bool) {
	var sock, thr, gaps uint64
	for prog, n := range f.HookMisses {
		if throttleProgs[prog] {
			thr += n
		} else {
			sock += n
		}
	}
	for _, cv := range f.Coverage {
		gaps += uint64(cv.HookGaps)
	}
	var parts []string
	switch {
	case gaps > 0 && sock > 0:
		parts = append(parts, fmt.Sprintf("the kernel skipped %d socket hook runs (busy CPUs), so %d request windows whose start or end went unseen were left out", sock, gaps))
	case gaps > 0:
		parts = append(parts, fmt.Sprintf("%d request windows were left out because TCP state moved past what the hooks saw, with no skipped hook run counted", gaps))
	case sock > 0:
		parts = append(parts, fmt.Sprintf("the kernel skipped %d socket hook runs (busy CPUs), no measured request was found affected", sock))
	}
	if thr > 0 {
		parts = append(parts, fmt.Sprintf("it skipped %d throttle hook runs, so throttle exposure may be low", thr))
	}
	if len(parts) == 0 {
		return "", false
	}
	return fmt.Sprintf("node %s: %s", node, strings.Join(parts, "; ")), gaps > 0 || thr > 0
}

// throttleProgs are the BPF programs on the throttle path.
var throttleProgs = map[string]bool{"on_throttle_down": true, "on_unthrottle_up_exit": true, "on_unthrottle_up": true}
