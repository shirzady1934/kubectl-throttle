// SPDX-License-Identifier: GPL-3.0-or-later

//go:build e2e

package suite

import (
	"strings"
	"testing"
	"time"
)

// Workload shapes: owners other than a Deployment, several limited
// containers, native sidecars and pod-level limits.

func busyServer(ns, kind string) Server {
	return Server{NS: ns, Name: "api", Kind: kind, Limit: "500m", Args: []string{"-cpu", "2ms"}}
}

func alwaysLoad(ns, target string, rate string) Load {
	return Load{NS: ns, Name: "load", Args: []string{"-target", target, "-rate", rate, "-conns", "4", "-always"}}
}

func TestA_StatefulSet(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "sts")
	busyServer(ns, "StatefulSet").deploy(t)
	alwaysLoad(ns, "api:80", "50").deploy(t)
	r := observe(t, ns, "sts/api", 90*time.Second).result(t)
	if p := r.port(t, "app", 8080, false); p.Requests < 1000 {
		t.Errorf("only %d requests", p.Requests)
	}
	if len(r.NotCovered) != 0 {
		t.Errorf("not covered: %v", r.NotCovered)
	}
}

func TestA_DaemonSet(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "ds")
	busyServer(ns, "DaemonSet").deploy(t)
	alwaysLoad(ns, "api:80", "50").deploy(t)
	r := observe(t, ns, "ds/api", 90*time.Second).result(t)
	if p := r.port(t, "app", 8080, false); p.Requests < 1000 {
		t.Errorf("only %d requests", p.Requests)
	}
	if len(r.NotCovered) != 0 {
		t.Errorf("not covered: %v", r.NotCovered)
	}
}

// Two containers with a CPU limit: observe reports both; trial and patch need
// --container.
func TestA_MultiContainer(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "multi")
	s := busyServer(ns, "")
	s.Second = "300m"
	s.Replicas = 4
	s.deploy(t)
	alwaysLoad(ns, "api:80", "50").deploy(t)
	Load{NS: ns, Name: "load2", Args: []string{"-target", "api:9090", "-rate", "30", "-conns", "2", "-always"}}.deploy(t)

	_, errs, err := kt(t, "-n", ns, "trial", "deploy/api", "--limit", "1", "--yes")
	if err == nil || !strings.Contains(errs, "--container") {
		t.Errorf("trial without --container: err %v, stderr %q; want a request for --container", err, errs)
	}
	r := observe(t, ns, "deploy/api", 90*time.Second).result(t)
	if p := r.port(t, "app", 8080, false); p.Requests < 1000 {
		t.Errorf("app: only %d requests", p.Requests)
	}
	if p := r.port(t, "second", 9090, false); p.Requests < 500 {
		t.Errorf("second: only %d requests", p.Requests)
	}
}

// A native sidecar with its own limit does not hide the app container.
func TestA_Sidecar(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "sidecar")
	s := busyServer(ns, "")
	s.Sidecar = "200m"
	s.deploy(t)
	alwaysLoad(ns, "api:80", "50").deploy(t)
	r := observe(t, ns, "deploy/api", 90*time.Second, "--container", "app").result(t)
	if p := r.port(t, "app", 8080, false); p.Requests < 1000 {
		t.Errorf("only %d requests", p.Requests)
	}
}

// A pod-level CPU limit: exposure only, no suggestion, trial and patch refuse.
func TestA_PodLevelLimit(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "podlevel")
	Server{NS: ns, Name: "api", Replicas: 4, PodLimit: "300m", Args: []string{"-cpu", "5ms"}}.deploy(t)
	alwaysLoad(ns, "api:80", "200").deploy(t)

	_, errs, err := kt(t, "-n", ns, "trial", "deploy/api", "--container", "app", "--limit", "1", "--yes")
	if err == nil || !strings.Contains(errs+err.Error(), "pod-level") {
		t.Errorf("trial on a pod-level limit: err %v, stderr %q; want a pod-level refusal", err, errs)
	}
	r := observe(t, ns, "deploy/api", 90*time.Second).result(t)
	if !r.PodLimit {
		t.Errorf("report does not flag the pod-level limit")
	}
	p := r.port(t, "app", 8080, false)
	if p.Suggestion != nil && p.Suggestion.Suggested != nil {
		t.Errorf("suggested %dm with a pod-level limit", p.Suggestion.Suggested.MilliCPU)
	}
	if r.TrialCmd != "" {
		t.Errorf("trial command %q with a pod-level limit", r.TrialCmd)
	}
	if ct := r.container(t, "app"); ct.Coverage.ThrottleEvents == 0 {
		t.Errorf("a pod-level throttle was not seen by the hooks (cpu.stat: %d periods)", ct.ThrottledPeriods)
	}
}
