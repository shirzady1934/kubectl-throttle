// SPDX-License-Identifier: GPL-3.0-or-later

//go:build e2e

package suite

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Phase B: trial, the only command that changes live pods. Every case checks
// that the pods end at their original limit (or the new one with --keep) and
// that no Lease is left behind.

type TrialResult struct {
	Session string `json:"session"`
	Stats   struct {
		DiDNs        float64  `json:"didNs"`
		LowNs        float64  `json:"lowNs"`
		HighNs       float64  `json:"highNs"`
		Inconclusive bool     `json:"inconclusive"`
		Reason       string   `json:"reason"`
		FewPods      bool     `json:"fewPods"`
		Requests     [4]int64 `json:"requests"`
	} `json:"stats"`
	ResizedShare float64  `json:"resizedThrottleShare"`
	ControlShare float64  `json:"controlThrottleShare"`
	Resized      []string `json:"resized"`
	Control      []string `json:"control"`
	Kept         bool     `json:"kept"`
	Notes        []string `json:"notes"`
	LeftOut      []string `json:"leftOut"`
}

// saturated is a 4-pod service that spends most of its time throttled at 300m.
func saturated(t *testing.T, ns string) {
	t.Helper()
	Server{NS: ns, Name: "api", Replicas: 4, Limit: "300m", Args: []string{"-cpu", "5ms"}}.deploy(t)
	// 260 req/s × 5 ms = 1.3 CPU against 4 × 300m: throttled. -per-conn gives
	// each connection a fixed rate and drops what its pod can't take, so no
	// backlog builds up at the old limit, and the resized pods don't draw
	// load away from the control arm (which would pull the effect to 0).
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "260", "-conns", "32", "-per-conn", "-always"}}.deploy(t)
}

// trialTimes is for cases that check what a trial does; longTimes for cases
// that check its result, which needs 10,000 requests per arm and window.
var (
	trialTimes = []string{"--baseline", "1m", "--for", "2m"}
	longTimes  = []string{"--baseline", "3m", "--for", "3m"}
)

func startTrial(t *testing.T, ns string, args ...string) (*proc, string) {
	t.Helper()
	full := append([]string{"-n", ns, "trial", "deploy/api", "--container", "app", "--yes", "-o", "json"}, args...)
	p := ktStart(t, "", full...)
	m := p.waitStderr(t, `Session (\S+) started`, 3*time.Minute)
	return p, m[1]
}

func trialResult(t *testing.T, p *proc) TrialResult {
	t.Helper()
	p.wait(t, 15*time.Minute)
	if p.err != nil {
		t.Fatalf("trial failed: %v\nstdout:\n%s\nstderr:\n%s", p.err, p.stdout.String(), p.stderrText())
	}
	var r TrialResult
	if err := json.Unmarshal(p.stdout.Bytes(), &r); err != nil {
		t.Fatalf("trial output: %v\n%s", err, p.stdout.String())
	}
	t.Logf("trial: %s", compact(p.stdout.Bytes()))
	return r
}

// waitResized waits until some pod of the workload has the new limit.
func waitResized(t *testing.T, ns, limit string, timeout time.Duration) []string {
	t.Helper()
	for end := time.Now().Add(timeout); time.Now().Before(end); time.Sleep(2 * time.Second) {
		var got []string
		for pod, l := range cpuLimits(t, ns, "api", "app") {
			if l == limit {
				got = append(got, pod)
			}
		}
		if len(got) > 0 {
			return got
		}
	}
	t.Fatalf("no pod reached limit %s within %v", limit, timeout)
	return nil
}

// allAt checks that every pod of the workload has the limit, waiting a little
// for in-flight reverts.
func allAt(t *testing.T, ns, limit string) {
	t.Helper()
	var last map[string]string
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(2 * time.Second) {
		last = cpuLimits(t, ns, "api", "app")
		ok := len(last) > 0
		for _, l := range last {
			ok = ok && l == limit
		}
		if ok {
			return
		}
	}
	t.Errorf("pods not all at %s: %v", limit, last)
}

func noLease(t *testing.T, ns string) {
	t.Helper()
	if l := leaseFor(t, ns); len(l) != 0 {
		t.Errorf("trial Leases left behind: %v", l)
	}
}

func noJobs(t *testing.T, session string) {
	t.Helper()
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(2 * time.Second) {
		if len(jobsOf(t, session)) == 0 {
			return
		}
	}
	t.Errorf("probe Jobs of session %s left behind: %v", session, jobsOf(t, session))
}

// The limit hurts the tail: raising it lowers p99, conclusively.
func TestB_Conclusive(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "trial")
	saturated(t, ns)
	p, _ := startTrial(t, ns, append([]string{"--limit", "1", "--seed", "1"}, longTimes...)...)
	r := trialResult(t, p)
	if r.Stats.Inconclusive || r.Stats.HighNs >= 0 {
		t.Errorf("want a conclusive p99 drop, got DiD %s [%s, %s] inconclusive=%v (%s)",
			ms(r.Stats.DiDNs), ms(r.Stats.LowNs), ms(r.Stats.HighNs), r.Stats.Inconclusive, r.Stats.Reason)
	}
	if r.ResizedShare >= r.ControlShare {
		t.Errorf("resized arm share %.3f not below control %.3f", r.ResizedShare, r.ControlShare)
	}
	allAt(t, ns, "300m")
	noLease(t, ns)
	if rs := restarts(t, ns, "api"); strings.Contains(rs, "=1") || strings.Contains(rs, "=2") {
		t.Errorf("containers restarted: %s", rs)
	}
}

// A/A smoke: a service that never reaches its limit, raised by 50m. The
// design allows at most 1 conclusive run in 5; with 3 runs, at most 1 may
// have an interval that excludes 0.
func TestB_AA(t *testing.T) {
	t.Parallel()
	const runs = 3
	conclusive := make(chan string, runs)
	t.Run("runs", func(t *testing.T) {
		for i := 1; i <= runs; i++ {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				ns := namespace(t, fmt.Sprintf("aa%d", i))
				Server{NS: ns, Name: "api", Replicas: 4, Limit: "1", Args: []string{"-cpu", "1ms"}}.deploy(t)
				Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "320", "-conns", "16", "-always"}}.deploy(t)
				p, _ := startTrial(t, ns, append([]string{"--limit", "1050m", "--seed", fmt.Sprint(i)}, longTimes...)...)
				r := trialResult(t, p)
				if r.Stats.LowNs > 0 || r.Stats.HighNs < 0 {
					conclusive <- fmt.Sprintf("run %d: DiD %s [%s, %s]", i, ms(r.Stats.DiDNs), ms(r.Stats.LowNs), ms(r.Stats.HighNs))
				}
				for k, n := range r.Stats.Requests {
					if n < 10000 {
						t.Errorf("window %d has only %d requests: the interval was not tested", k, n)
					}
				}
				allAt(t, ns, "1")
				noLease(t, ns)
			})
		}
	})
	close(conclusive)
	var hits []string
	for h := range conclusive {
		hits = append(hits, h)
	}
	if len(hits) > 1 {
		t.Errorf("%d of %d A/A trials excluded 0: %v", len(hits), runs, hits)
	} else if len(hits) == 1 {
		t.Logf("1 of %d A/A trials excluded 0 (allowed): %s", runs, hits[0])
	}
}

// The CLI is killed after the resize: the Lease stays and blocks a second
// trial; once it expires, cleanup reverts the pods and removes it.
func TestB_KillAfterResize(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "kill")
	saturated(t, ns)
	p, session := startTrial(t, ns, append([]string{"--limit", "1"}, trialTimes...)...)
	resized := waitResized(t, ns, "1", 8*time.Minute)
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-p.done
	if len(leaseFor(t, ns)) != 1 {
		t.Fatalf("no Lease after the CLI died")
	}
	if got := cpuLimits(t, ns, "api", "app"); got[resized[0]] != "1" {
		t.Fatalf("resized pod %s at %s", resized[0], got[resized[0]])
	}

	// A second trial on the same workload is refused while the Lease exists.
	_, errs, err := kt(t, "-n", ns, "trial", "deploy/api", "--container", "app", "--limit", "2", "--yes", "--baseline", "1m", "--for", "1m")
	if err == nil {
		t.Errorf("a second trial ran while the first one's Lease exists")
	} else if !strings.Contains(errs, "a trial is already running on this workload") {
		t.Errorf("the second trial failed, but not on the Lease:\n%s", errs)
	} else if strings.Contains(errs, "Session ") {
		t.Errorf("the refused second trial started probes:\n%s", errs)
	}

	// cleanup without --session waits for the Lease to expire, then reverts.
	out, errs, err := kt(t, "cleanup", "--yes")
	if err != nil {
		t.Fatalf("cleanup: %v\n%s\n%s", err, out, errs)
	}
	if !strings.Contains(out, "revert trial "+session) {
		t.Errorf("cleanup did not revert trial %s:\n%s", session, out)
	}
	// Other cases' trials run alongside; they renew their Leases until they
	// have reverted, so cleanup must not touch them.
	if n := strings.Count(out, "revert trial "); n != 1 {
		t.Errorf("cleanup reverted %d trials, want only %s:\n%s", n, session, out)
	}
	allAt(t, ns, "300m")
	noLease(t, ns)

	// The probe Jobs run to their end; cleanup --session removes them.
	out, errs, err = kt(t, "cleanup", "--session", session, "--yes")
	if err != nil {
		t.Fatalf("cleanup --session: %v\n%s\n%s", err, out, errs)
	}
	noJobs(t, session)
}

// Ctrl-C before the resize: nothing was changed, the Lease and Jobs go.
func TestB_InterruptBaseline(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "intbase")
	saturated(t, ns)
	p, session := startTrial(t, ns, append([]string{"--limit", "1"}, trialTimes...)...)
	time.Sleep(30 * time.Second)
	_ = p.cmd.Process.Signal(os.Interrupt)
	p.wait(t, 2*time.Minute)
	if p.err == nil {
		t.Errorf("an interrupted trial exited 0")
	}
	allAt(t, ns, "300m")
	noLease(t, ns)
	noJobs(t, session)
}

// Ctrl-C after the resize: the CLI reverts before it exits.
func TestB_InterruptAfterResize(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "intresize")
	saturated(t, ns)
	p, session := startTrial(t, ns, append([]string{"--limit", "1"}, trialTimes...)...)
	waitResized(t, ns, "1", 8*time.Minute)
	_ = p.cmd.Process.Signal(os.Interrupt)
	p.wait(t, 3*time.Minute)
	if p.err == nil {
		t.Errorf("an interrupted trial exited 0")
	}
	allAt(t, ns, "300m")
	noLease(t, ns)
	noJobs(t, session)
}

// A resize no node can fit (Guaranteed, request raised to 64 CPUs) aborts at
// once and reverts.
func TestB_Infeasible(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "infeasible")
	Server{NS: ns, Name: "api", Replicas: 4, Limit: "200m", Guaranteed: true, Args: []string{"-cpu", "5ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "100", "-conns", "16", "-always"}}.deploy(t)
	p, _ := startTrial(t, ns, append([]string{"--limit", "64"}, trialTimes...)...)
	p.wait(t, 10*time.Minute)
	if p.err == nil {
		t.Errorf("an infeasible trial exited 0:\n%s", p.stdout.String())
	}
	// Since 1.36 the API server refuses a resize no node can fit at once;
	// older kubelets mark it Infeasible.
	if e := p.stderrText(); !strings.Contains(e, "Infeasible") && !strings.Contains(e, "enough allocatable") {
		t.Errorf("the abort does not say the resize cannot fit:\n%s", e)
	}
	allAt(t, ns, "200m")
	noLease(t, ns)
}

// A rollout replaces the pods mid-trial: the result is inconclusive, and the
// new pods keep the template's limit.
func TestB_RolloutDuringTrial(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "rollout")
	saturated(t, ns)
	p, _ := startTrial(t, ns, append([]string{"--limit", "1"}, trialTimes...)...)
	waitResized(t, ns, "1", 8*time.Minute)
	kubectl(t, "-n", ns, "rollout", "restart", "deployment/api")
	rollout(t, ns, "deployment/api")
	p.wait(t, 12*time.Minute)
	if p.err == nil {
		var r TrialResult
		if err := json.Unmarshal(p.stdout.Bytes(), &r); err != nil {
			t.Errorf("trial exited 0 without a JSON result: %v: %s", err, p.stdout.String())
		} else if !r.Stats.Inconclusive {
			t.Errorf("trial conclusive although every pod was replaced: %s", compact(p.stdout.Bytes()))
		}
	} else if !strings.Contains(p.stderrText(), "replaced") && !strings.Contains(p.stderrText(), "replica") {
		t.Errorf("trial failed, but not on the rollout: %v\n%s", p.err, p.stderrText())
	}
	t.Logf("exit %v; stdout %s", p.err, p.stdout.String())
	allAt(t, ns, "300m")
	noLease(t, ns)
}

// A container restart in the resized arm makes the trial inconclusive.
func TestB_ContainerRestart(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "restart")
	saturated(t, ns)
	p, _ := startTrial(t, ns, append([]string{"--limit", "1"}, trialTimes...)...)
	resized := waitResized(t, ns, "1", 8*time.Minute)
	time.Sleep(20 * time.Second)
	restartContainer(t, ns, resized[0], "app")
	r := trialResult(t, p)
	if !r.Stats.Inconclusive {
		t.Errorf("trial conclusive although resized pod %s restarted: %+v", resized[0], r.Stats)
	}
	allAt(t, ns, "300m")
	noLease(t, ns)
}

// restartContainer kills a container's process on its node; the kubelet
// starts it again. (crictl stop times out on a busy node.)
func restartContainer(t *testing.T, ns, pod, container string) {
	t.Helper()
	node := kubectl(t, "-n", ns, "get", "pod", pod, "-o", "jsonpath={.spec.nodeName}")
	id := kubectl(t, "-n", ns, "get", "pod", pod, "-o",
		fmt.Sprintf(`jsonpath={.status.containerStatuses[?(@.name=="%s")].containerID}`, container))
	id = strings.TrimPrefix(id, "containerd://")
	pid := strings.TrimSpace(nodeExec(t, node, "crictl", "inspect", "--output", "go-template", "--template", "{{.info.pid}}", id))
	if pid == "" || pid == "0" {
		t.Fatalf("no pid for container %s", id)
	}
	before := restarts(t, ns, "api")
	nodeExec(t, node, "kill", "-9", pid)
	cid := func() string {
		out, _ := kubectlErr("-n", ns, "get", "pod", pod, "-o",
			fmt.Sprintf(`jsonpath={.status.containerStatuses[?(@.name=="%s")].containerID}`, container))
		return strings.TrimPrefix(out, "containerd://")
	}
	for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); time.Sleep(time.Second) {
		if restarts(t, ns, "api") != before || cid() != id {
			t.Logf("killed %s/%s (pid %s) on %s", pod, container, pid, node)
			return
		}
	}
	t.Logf("restarts before %q, after %q; container %s now %s", before, restarts(t, ns, "api"), id, cid())
	t.Fatalf("container %s/%s did not restart", pod, container)
}

// --keep leaves the new limit on the resized pods and removes the Lease.
func TestB_Keep(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "keep")
	saturated(t, ns)
	p, _ := startTrial(t, ns, append([]string{"--limit", "1", "--keep"}, longTimes...)...)
	r := trialResult(t, p)
	if !r.Kept {
		t.Errorf("result not marked kept")
	}
	got := cpuLimits(t, ns, "api", "app")
	for _, pod := range r.Resized {
		if got[pod] != "1" {
			t.Errorf("kept pod %s at %s", pod, got[pod])
		}
	}
	for _, pod := range r.Control {
		if got[pod] != "300m" {
			t.Errorf("control pod %s at %s", pod, got[pod])
		}
	}
	noLease(t, ns)
}

// Refusals happen before anything is created.
func TestB_Refusals(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "refuse")
	Server{NS: ns, Name: "api", Replicas: 4, Limit: "300m"}.deploy(t)
	Server{NS: ns, Name: "three", Replicas: 3, Limit: "300m"}.deploy(t)
	Server{NS: ns, Name: "restart", Replicas: 4, Limit: "300m", RestartResize: true}.deploy(t)
	Server{NS: ns, Name: "gua", Replicas: 4, Limit: "300m", Guaranteed: true}.deploy(t)
	apply(t, fmt.Sprintf(`apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata: {name: gua, namespace: %s}
spec:
  scaleTargetRef: {apiVersion: apps/v1, kind: Deployment, name: gua}
  minReplicas: 4
  maxReplicas: 8
  metrics: [{type: Resource, resource: {name: cpu, target: {type: Utilization, averageUtilization: 80}}}]
`, ns))
	cases := []struct {
		name, workload, limit, want string
	}{
		{"three pods", "deploy/three", "1", "≥ 4 ready pods"},
		{"limit not above", "deploy/api", "200m", "not above the current limit"},
		{"limit equal", "deploy/api", "300m", "not above the current limit"},
		{"restart on resize", "deploy/restart", "1", "RestartContainer"},
		{"hpa on cpu, guaranteed", "deploy/gua", "1", "HPA"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, errs, err := kt(t, "-n", ns, "trial", c.workload, "--container", "app", "--limit", c.limit, "--yes",
				"--baseline", "1m", "--for", "1m")
			if err == nil {
				t.Fatalf("not refused:\n%s\n%s", out, errs)
			}
			if !regexp.MustCompile(regexp.QuoteMeta(c.want)).MatchString(errs + out) {
				t.Errorf("refusal does not say %q:\n%s", c.want, errs)
			}
			if strings.Contains(errs, "Session ") {
				t.Errorf("refused trial started probes")
			}
		})
	}
	noLease(t, ns)
}
