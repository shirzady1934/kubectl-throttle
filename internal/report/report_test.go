// SPDX-License-Identifier: GPL-3.0-or-later

package report

import (
	"bytes"
	"strings"
	"testing"

	"github.com/shirzady1934/kubectl-throttle/internal/hist"
	"github.com/shirzady1934/kubectl-throttle/internal/session"
	"github.com/shirzady1934/kubectl-throttle/internal/suggest"
	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

func summary(reqs int64, expFrac float64) *wire.Cumulative {
	var h hist.H
	h.AddBucket(hist.Bucket(1e6), reqs, 0)
	h.AddBucket(hist.Bucket(100e6), reqs/50, int64(float64(reqs/50)*100e6*expFrac))
	return &wire.Cumulative{Final: true,
		Hists: []wire.KeyHist{{Key: wire.Key{Pod: "p", Container: "app", Port: 80}, Buckets: h.Sparse()}},
		Runs: []wire.Runs{{Pod: "p", Container: "app", Count: 3, SumDNs: 1000,
			Grid: []wire.GridEntry{{MilliCPU: 600, SumDNs: 500}, {MilliCPU: 1000, SumDNs: 0}}}},
		Coverage: []wire.Coverage{{Pod: "p", Container: "app", ThrottledPeriods: 9}},
	}
}

func TestBuildMergesAndSkipsUncovered(t *testing.T) {
	nodes := map[string]*session.Node{
		"n1": {Name: "n1", Header: &wire.Header{}, Summary: summary(10000, 0.5)},
		"n2": {Name: "n2", Header: &wire.Header{}, Summary: summary(10000, 0.5)},
		"n3": {Name: "n3", Err: "probe pod failed"},
	}
	r := Build(nodes, 0.10, false)
	if len(r.Ports) != 1 || r.Ports[0].Requests != 20400 {
		t.Fatalf("%+v", r.Ports)
	}
	p := r.Ports[0]
	if p.Verdict != suggest.Suspect || p.Suggestion == nil || p.Suggestion.Suggested == nil || p.Suggestion.Suggested.MilliCPU != 1000 {
		t.Fatalf("%+v %+v", p, p.Suggestion)
	}
	if r.NotCovered["n3"] == "" || r.Containers[0].ThrottledPeriods != 18 {
		t.Fatalf("%+v", r)
	}
	if m, port := r.Suggested("app"); m != 1000 || port != 80 {
		t.Fatal("suggested")
	}
	var b bytes.Buffer
	if err := r.Print(&b, "table"); err != nil || !strings.Contains(b.String(), "suspect") {
		t.Fatalf("%s", b.String())
	}
	b.Reset()
	if err := r.Print(&b, "json"); err != nil || !strings.Contains(b.String(), `"throttleShare"`) {
		t.Fatal("json")
	}
}

func TestNotCoveredBySelfCheck(t *testing.T) {
	s := summary(10000, 0)
	s.NotCovered = "hooks missed throttles"
	r := Build(map[string]*session.Node{"n1": {Name: "n1", Header: &wire.Header{}, Summary: s}}, 0.1, false)
	if len(r.Ports) != 0 || r.NotCovered["n1"] == "" {
		t.Fatalf("%+v", r)
	}
}

func TestHookGapsMakeTheReportApproximate(t *testing.T) {
	s := summary(10000, 0)
	s.HookMisses = map[string]uint64{"on_sendmsg_locked": 14, "on_rcv_established": 3}
	s.Coverage[0].HookGaps = 2
	r := Build(map[string]*session.Node{"n1": {Name: "n1", Header: &wire.Header{}, Summary: s}}, 0.10, false)
	if !r.Approximate || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "skipped 17 socket hook runs") ||
		!strings.Contains(r.Warnings[0], "2 request windows") {
		t.Fatalf("approximate %v, warnings %q", r.Approximate, r.Warnings)
	}
	if r.Containers[0].Coverage.HookGaps != 2 || r.HookMisses["on_sendmsg_locked"] != 14 {
		t.Fatalf("hook gaps %d, misses %v", r.Containers[0].Coverage.HookGaps, r.HookMisses)
	}
	// Two gaps on 10200 requests put at the top move p99 only if they reach it.
	if p := r.Ports[0]; p.P99UpperNs < p.P99Ns {
		t.Fatalf("p99 upper %v below p99 %v", p.P99UpperNs, p.P99Ns)
	}

	// 2% left out, all put at the top, push p99 there.
	s = summary(10000, 0)
	s.Coverage[0].HookGaps = 200
	r = Build(map[string]*session.Node{"n1": {Name: "n1", Header: &wire.Header{}, Summary: s}}, 0.10, false)
	if p := r.Ports[0]; p.P99UpperNs <= p.P99Ns {
		t.Fatalf("p99 upper %v not above p99 %v with 2%% left out", p.P99UpperNs, p.P99Ns)
	}

	// 60 gaps can hide 120 requests, over 1% of 10060: the bound must reach the top.
	s = summary(10000, 0)
	s.Coverage[0].HookGaps = 60
	r = Build(map[string]*session.Node{"n1": {Name: "n1", Header: &wire.Header{}, Summary: s}}, 0.10, false)
	if p := r.Ports[0]; p.P99UpperNs <= p.P99Ns {
		t.Fatalf("p99 upper %v not above p99 %v with 60 gaps (up to 120 left out)", p.P99UpperNs, p.P99Ns)
	}

	// Skips with no request lost leave the totals exact.
	s = summary(10000, 0)
	s.HookMisses = map[string]uint64{"on_sendmsg_locked": 5}
	r = Build(map[string]*session.Node{"n1": {Name: "n1", Header: &wire.Header{}, Summary: s}}, 0.10, false)
	if r.Approximate || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "no measured request was found affected") {
		t.Fatalf("approximate %v, warnings %q", r.Approximate, r.Warnings)
	}

	// A skipped throttle hook makes exposure approximate.
	s = summary(10000, 0)
	s.HookMisses = map[string]uint64{"on_throttle_down": 1}
	r = Build(map[string]*session.Node{"n1": {Name: "n1", Header: &wire.Header{}, Summary: s}}, 0.10, false)
	if !r.Approximate || !strings.Contains(r.Warnings[0], "throttle exposure may be low") {
		t.Fatalf("approximate %v, warnings %q", r.Approximate, r.Warnings)
	}

	// Gaps with no counted skip say so.
	s = summary(10000, 0)
	s.Coverage[0].HookGaps = 3
	r = Build(map[string]*session.Node{"n1": {Name: "n1", Header: &wire.Header{}, Summary: s}}, 0.10, false)
	if !strings.Contains(r.Warnings[0], "with no skipped hook run counted") {
		t.Fatalf("warnings %q", r.Warnings)
	}

	clean := Build(map[string]*session.Node{"n1": {Name: "n1", Header: &wire.Header{}, Summary: summary(10000, 0)}}, 0.10, false)
	if clean.Approximate || len(clean.Warnings) != 0 || clean.Ports[0].P99UpperNs != 0 {
		t.Fatalf("no misses but approximate %v, warnings %q", clean.Approximate, clean.Warnings)
	}
}

func TestThrottledTimeFormat(t *testing.T) {
	if got := throttled(420).String(); got != "420µs" {
		t.Errorf("under a second: %s, want 420µs", got)
	}
	if got := throttled(147548638).String(); got != "2m27.549s" {
		t.Errorf("over a second: %s, want 2m27.549s", got)
	}
}

// The trial command prints once, unwrapped, outside the boxes; a reason why
// no trial is possible prints as is.
func TestNextIsPrintedOnce(t *testing.T) {
	cmd := "kubectl throttle -n " + strings.Repeat("n", 80) + " trial deployment/api --container app --limit 2 --port 8080"
	r := &Report{TrialCommand: cmd, Ports: []Port{
		{Container: "a", Port: 1, Verdict: "suspect", Suggestion: &suggest.Result{}},
		{Container: "b", Port: 2, Verdict: "suspect", Suggestion: &suggest.Result{}}}}
	var b bytes.Buffer
	_ = r.Print(&b, "table")
	if n := strings.Count(b.String(), "kubectl throttle -n"); n != 1 {
		t.Errorf("command printed %d times", n)
	}
	if !strings.Contains(b.String(), "\n  "+cmd+"\n") {
		t.Errorf("command not on one line:\n%s", b.String())
	}
	r.TrialCommand = "trial not possible: trial needs ≥ 4 ready pods"
	b.Reset()
	_ = r.Print(&b, "table")
	if !strings.Contains(b.String(), "\nNext: trial not possible") || strings.Contains(b.String(), "measure the suggested") {
		t.Errorf("reason printed as a command:\n%s", b.String())
	}
}
