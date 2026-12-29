// SPDX-License-Identifier: GPL-3.0-or-later

//go:build e2e

package suite

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Phase D: accuracy against measured truth, overhead and scale. Run alone:
// -run '^TestD' -parallel 1.

func setLimit(t *testing.T, ns, deploy, limit string) {
	t.Helper()
	kubectl(t, "-n", ns, "set", "resources", "deployment/"+deploy, "-c", "app", "--limits=cpu="+limit+",memory=128Mi")
	kubectl(t, "-n", ns, "set", "env", "deployment/"+deploy, "-c", "app", "GOMAXPROCS=4")
	rollout(t, ns, "deployment/"+deploy)
	time.Sleep(15 * time.Second) // old pods gone, load steady
}

type truthRun struct {
	limit          string
	p99, share     float64
	clientP99      float64
	requests       int64
	suggestedMilli int64
	predictedP99   float64
}

// The ground-truth check of the design (v0.1 and v0.2 done criteria): a
// service with about 4 ms of CPU per request and periodic CPU bursts, so a
// minority of requests overlap throttling at 500m.
//   - v0.1: throttle share × p99 at 500m is within 25% of the measured truth,
//     p99(500m) − p99(4 CPU).
//   - v0.2: the predicted p99 reduction at the suggested limit is within 30%
//     of the reduction measured there.
func TestD_GroundTruth(t *testing.T) {
	ns := namespace(t, "truth")
	runs := 3
	// GOMAXPROCS fixed: Go sizes it from the CPU limit, which would change
	// the scheduling between the limits compared.
	Server{NS: ns, Name: "gt", Replicas: 2, Limit: "500m", Env: map[string]string{"GOMAXPROCS": "4"},
		Args: []string{"-cpu", "4ms", "-burst-every", "2s", "-burst-threads", "2", "-burst-cpu", "60ms"}}.deploy(t)
	// 100 req/s over a 3-minute count: above the 10,000 requests a verdict
	// (and so a suggestion) needs.
	Load{NS: ns, Name: "load", Args: []string{"-target", "gt:80", "-rate", "100", "-conns", "16"}}.deploy(t)

	measure := func(limit string) []truthRun {
		setLimit(t, ns, "gt", limit)
		var out []truthRun
		for i := 0; i < runs; i++ {
			o := observe(t, ns, "deploy/gt", 3*time.Minute+30*time.Second)
			loadInside(t, ns, "load", o)
			r := o.result(t)
			c := loadReport(t, ns, "load")
			p := r.port(t, "app", 8080, false)
			tr := truthRun{limit: limit, p99: p.P99Ns, share: p.Share, clientP99: c.P99Ns, requests: p.Requests}
			if p.Suggestion != nil && p.Suggestion.Suggested != nil {
				tr.suggestedMilli = p.Suggestion.Suggested.MilliCPU
				tr.predictedP99 = p.Suggestion.Suggested.P99Ns
			}
			t.Logf("limit %s run %d: %d requests, p99 %s (client %s), share %.3f, verdict %s, suggestion %+v",
				limit, i+1, p.Requests, ms(p.P99Ns), ms(c.P99Ns), p.Share, p.Verdict, p.Suggestion)
			out = append(out, tr)
		}
		return out
	}
	mean := func(rs []truthRun, f func(truthRun) float64) float64 {
		s := 0.0
		for _, r := range rs {
			s += f(r)
		}
		return s / float64(len(rs))
	}

	at500 := measure("500m")
	at4 := measure("4")
	// The truth comes from the client, not from the tool being checked.
	c500, c4 := mean(at500, func(r truthRun) float64 { return r.clientP99 }), mean(at4, func(r truthRun) float64 { return r.clientP99 })
	p500, p4 := mean(at500, func(r truthRun) float64 { return r.p99 }), mean(at4, func(r truthRun) float64 { return r.p99 })
	truth := c500 - c4
	est := mean(at500, func(r truthRun) float64 { return r.share * r.p99 })
	t.Logf("v0.1: client p99 at 500m %s, at 4 CPU %s, truth %s (tool's own p99s %s and %s); share × p99 %s (%+.0f%%)",
		ms(c500), ms(c4), ms(truth), ms(p500), ms(p4), ms(est), 100*(est-truth)/truth)
	if !within(est, truth, 0.25) {
		t.Errorf("v0.1: share × p99 %s is not within 25%% of the truth %s", ms(est), ms(truth))
	}
	for _, r := range at4 {
		if r.share > 0.01 {
			t.Errorf("at 4 CPU the share is %.3f, want about 0", r.share)
		}
	}

	// v0.2 at the most common suggestion.
	counts := map[int64]int{}
	var sugg int64
	for _, r := range at500 {
		if r.suggestedMilli > 0 {
			counts[r.suggestedMilli]++
			if counts[r.suggestedMilli] > counts[sugg] {
				sugg = r.suggestedMilli
			}
		}
	}
	if sugg == 0 {
		t.Fatalf("no suggestion at 500m in %d runs", runs)
	}
	var predicted []float64
	for _, r := range at500 {
		if r.suggestedMilli == sugg {
			predicted = append(predicted, r.predictedP99)
		}
	}
	pred := 0.0
	for _, v := range predicted {
		pred += v
	}
	pred /= float64(len(predicted))
	atL := measure(fmt.Sprintf("%dm", sugg))
	pL := mean(atL, func(r truthRun) float64 { return r.clientP99 })
	predRed, measRed := p500-pred, c500-pL
	t.Logf("v0.2: suggested %dm; predicted p99 %s (reduction %s), measured %s (reduction %s, %+.0f%%)",
		sugg, ms(pred), ms(predRed), ms(pL), ms(measRed), 100*(predRed-measRed)/measRed)
	if !within(predRed, measRed, 0.30) {
		t.Errorf("v0.2: predicted reduction %s is not within 30%% of the measured %s", ms(predRed), ms(measRed))
	}
}

type summary struct {
	Pods []struct {
		PodRef struct {
			Name, Namespace string
		} `json:"podRef"`
		CPU struct {
			UsageCoreNanoSeconds uint64 `json:"usageCoreNanoSeconds"`
		} `json:"cpu"`
		Memory struct {
			WorkingSetBytes uint64 `json:"workingSetBytes"`
		} `json:"memory"`
	} `json:"pods"`
}

// probeUsage returns the CPU time and working set of a session's probe on a
// node, from the kubelet's summary API.
func probeUsage(t *testing.T, node, session string) (cpuNs, mem uint64) {
	t.Helper()
	out := kubectl(t, "get", "--raw", "/api/v1/nodes/"+node+"/proxy/stats/summary")
	var s summary
	if err := json.Unmarshal([]byte(out), &s); err != nil {
		t.Fatal(err)
	}
	for _, p := range s.Pods {
		if p.PodRef.Namespace == "kubectl-throttle" && strings.Contains(p.PodRef.Name, "kt-"+session) {
			return p.CPU.UsageCoreNanoSeconds, p.Memory.WorkingSetBytes
		}
	}
	return 0, 0
}

// The cost of the probe on a busy node: an unlimited server at a fixed rate,
// with and without a probe on its node.
func TestD_Overhead(t *testing.T) {
	ns := namespace(t, "overhead")
	// The measured service itself, with a limit it never reaches, so every
	// request takes the probe's full per-request path.
	Server{NS: ns, Name: "ng", Replicas: 1, Node: worker, Limit: "8", Args: []string{"-cpu", "0"}}.deploy(t)
	Load{NS: ns, Name: "load", Node: worker2, Args: []string{"-target", "ng:80", "-rate", "3000", "-conns", "64"}}.deploy(t)
	const span = 90 * time.Second

	run := func() LoadResult {
		from := time.Now().Add(3 * time.Second)
		loadRun(t, ns, "load", from, from.Add(span))
		return loadReport(t, ns, "load")
	}
	before := run()
	o := observe(t, ns, "deploy/ng", 3*time.Minute)
	time.Sleep(time.Until(o.Start))
	cpu0, _ := probeUsage(t, worker, o.Session)
	with := run()
	cpu1, mem := probeUsage(t, worker, o.Session)
	o.result(t)
	after := run()
	base := (before.P99Ns + after.P99Ns) / 2
	t.Logf("3000 req/s on the probe's node: p50 %s → %s, p99 %s/%s → %s (%+.0f%%); requests %d/%d → %d; probe CPU %.1f%% of one core, working set %d MiB",
		ms((before.P50Ns+after.P50Ns)/2), ms(with.P50Ns), ms(before.P99Ns), ms(after.P99Ns), ms(with.P99Ns),
		100*(with.P99Ns-base)/base, before.Requests, after.Requests, with.Requests,
		100*float64(cpu1-cpu0)/float64(span.Nanoseconds()), mem>>20)
	if with.P99Ns > 2*base+1e6 {
		t.Errorf("p99 with the probe %s, without %s", ms(with.P99Ns), ms(base))
	}
	if with.Errors > 0 || with.Requests < before.Requests*95/100 {
		t.Errorf("throughput with the probe: %d requests, %d errors (without: %d)", with.Requests, with.Errors, before.Requests)
	}
}

// Many targets per node: every pod is found, the probe stays inside its
// memory limit.
func TestD_Scale(t *testing.T) {
	ns := namespace(t, "scale")
	Server{NS: ns, Name: "api", Replicas: 40, Limit: "100m", Args: []string{"-cpu", "1ms"}}.deploy(t)
	alwaysLoad(ns, "api:80", "400").deploy(t)
	o := observe(t, ns, "deploy/api", 2*time.Minute)
	time.Sleep(time.Until(o.Start.Add(time.Minute)))
	_, m1 := probeUsage(t, worker, o.Session)
	_, m2 := probeUsage(t, worker2, o.Session)
	r := o.result(t)
	t.Logf("probe working set with ~20 targets per node: %d MiB and %d MiB", m1>>20, m2>>20)
	if len(r.NotCovered) != 0 || len(r.Targets) != 0 {
		t.Errorf("not covered %v, target problems %v", r.NotCovered, r.Targets)
	}
	if p := r.port(t, "app", 8080, false); p.Requests < 10000 {
		t.Errorf("only %d requests", p.Requests)
	}
	out := kubectl(t, "-n", "kubectl-throttle", "get", "pods", "-l", "kubectl-throttle/session="+o.Session, "-o",
		"jsonpath={range .items[*]}{.status.containerStatuses[0].state.terminated.reason} {end}")
	if strings.Contains(out, "OOMKilled") {
		t.Errorf("a probe was OOM-killed: %s", out)
	}
}
