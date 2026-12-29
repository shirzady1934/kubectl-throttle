// SPDX-License-Identifier: GPL-3.0-or-later

//go:build e2e

package suite

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Phase C: cases that change a node (kubelet restarts and configuration,
// taints). Run them alone, one at a time: -run '^TestC' -parallel 1.

// The kind node containers of the cluster under test: kind names them
// <cluster>-worker, <cluster>-worker2.
var (
	worker  = strings.TrimPrefix(kctx, "kind-") + "-worker"
	worker2 = strings.TrimPrefix(kctx, "kind-") + "-worker2"
)

func nodeExec(t *testing.T, node string, args ...string) string {
	t.Helper()
	out, err := sh("", "docker", append([]string{"exec", node}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func waitNodeReady(t *testing.T, node string) {
	t.Helper()
	kubectl(t, "wait", "--for=condition=Ready", "node/"+node, "--timeout=180s")
}

// kubeletConfig appends lines to a node's kubelet config, restarts the
// kubelet, and restores the original when the case ends.
func kubeletConfig(t *testing.T, node, extra string) {
	t.Helper()
	const path = "/var/lib/kubelet/config.yaml"
	orig := nodeExec(t, node, "cat", path)
	// A backup on the node lets the next run restore it if this one is killed.
	nodeExec(t, node, "cp", "-n", path, kubeletBackup)
	restore := func() {
		if _, err := shIn(orig, "", "docker", "exec", "-i", node, "sh", "-c", "cat > "+path+" && rm -f "+kubeletBackup); err != nil {
			t.Error(err)
		}
		_, _ = sh("", "docker", "exec", node, "systemctl", "restart", "kubelet")
		waitNodeReady(t, node)
	}
	t.Cleanup(restore)
	if _, err := shIn(orig+extra, "", "docker", "exec", "-i", node, "sh", "-c", "cat > "+path); err != nil {
		t.Fatal(err)
	}
	nodeExec(t, node, "systemctl", "restart", "kubelet")
	time.Sleep(5 * time.Second)
	waitNodeReady(t, node)
}

// The kubelets restart mid-session: the log streams drop and the CLI
// reconnects without losing or double-counting a line.
func TestC_KubeletRestart(t *testing.T) {
	ns := namespace(t, "kubelet")
	Server{NS: ns, Name: "api", Limit: "2", Args: []string{"-cpu", "1ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "100", "-conns", "8"}}.deploy(t)
	o := observe(t, ns, "deploy/api", obsFor)
	loadInside(t, ns, "load", o)
	time.Sleep(time.Until(o.Start.Add(time.Minute)))
	for _, n := range []string{worker, worker2} {
		nodeExec(t, n, "systemctl", "restart", "kubelet")
	}
	time.Sleep(20 * time.Second)
	for _, n := range []string{worker, worker2} {
		nodeExec(t, n, "systemctl", "restart", "kubelet")
	}
	r := o.result(t)
	c := loadReport(t, ns, "load")
	p := r.port(t, "app", 8080, false)
	exact(t, r, p, r.container(t, "app"), c.Requests, c)
	out, errs, err := kt(t, "observe", "--session", r.Session, "-o", "json")
	if err != nil {
		t.Fatalf("rebuild: %v\n%s", err, errs)
	}
	var rb Report
	_ = json.Unmarshal([]byte(out), &rb)
	if got := rb.port(t, "app", 8080, false); got.Requests != p.Requests {
		t.Errorf("rebuild counted %d, live %d", got.Requests, p.Requests)
	}
}

// A target container restarts mid-session: the report says so.
func TestC_ContainerRestartObserve(t *testing.T) {
	ns := namespace(t, "ctrrestart")
	Server{NS: ns, Name: "api", Limit: "500m", Args: []string{"-cpu", "2ms"}}.deploy(t)
	alwaysLoad(ns, "api:80", "50").deploy(t)
	o := observe(t, ns, "deploy/api", 2*time.Minute)
	time.Sleep(time.Until(o.Start.Add(30 * time.Second)))
	pod := podNames(t, ns, "api")[0]
	restartContainer(t, ns, pod, "app")
	r := o.result(t)
	ct := r.container(t, "app")
	if !strings.Contains(strings.Join(ct.Restarted, " "), pod) {
		t.Errorf("restarted pod %s not reported (restartedPods %v)", pod, ct.Restarted)
	}
}

// A node with CFS quota off: "no quota" for its pods, and the report covers
// the pods that do have one.
func TestC_NoQuota(t *testing.T) {
	ns := namespace(t, "noquota")
	kubeletConfig(t, worker2, "cpuCFSQuota: false\n")
	s := Server{NS: ns, Name: "api", Replicas: 1, Limit: "300m", Node: worker2, Args: []string{"-cpu", "5ms"}}
	s.deploy(t)
	alwaysLoad(ns, "api:80", "100").deploy(t)
	out, errs, err := kt(t, "-n", ns, "observe", "deploy/api", "--for", "1m")
	if err != nil {
		t.Fatalf("exit %v, want 0\n%s", err, errs)
	}
	if !strings.Contains(out, "No quota, so no throttling") {
		t.Errorf("stdout does not say no quota:\n%s", out)
	}

	// Mixed: two pods spread over both workers, one with a quota.
	Server{NS: ns, Name: "mixed", Replicas: 2, Limit: "300m", Args: []string{"-cpu", "5ms"}}.deploy(t)
	nodes := kubectl(t, "-n", ns, "get", "pods", "-l", "app=mixed", "-o", "jsonpath={.items[*].spec.nodeName}")
	if !strings.Contains(nodes, worker+" ") && !strings.HasSuffix(nodes, worker) || !strings.Contains(nodes, worker2) {
		t.Skipf("the two pods did not spread over both workers: %q", nodes)
	}
	Load{NS: ns, Name: "load2", Args: []string{"-target", "mixed:80", "-rate", "100", "-conns", "8", "-always"}}.deploy(t)
	r := observe(t, ns, "deploy/mixed", time.Minute).result(t)
	if len(r.Targets) == 0 {
		t.Errorf("the pod without a quota is not listed as a target problem: %+v", r)
	}
	if p := r.port(t, "app", 8080, false); p.Requests == 0 {
		t.Errorf("the pod with a quota was not measured")
	}
}

// TCP Fast Open and TCP_DEFER_ACCEPT, each on its own server so each early
// path is checked: requests whose data arrives before the connection is
// established are counted. One replica each, since a TFO cookie is only
// valid at the backend that issued it.
func TestC_EarlyData(t *testing.T) {
	ns := namespace(t, "early")
	for _, n := range []string{worker, worker2} {
		kubeletConfig(t, n, "allowedUnsafeSysctls: [\"net.ipv4.tcp_fastopen\"]\n")
	}
	for _, c := range []struct{ name, flag, value string }{{"tfo", "-tfo", "256"}, {"defer", "-defer-accept", "5"}} {
		t.Run(c.name, func(t *testing.T) {
			Server{NS: ns, Name: c.name, Replicas: 1, Limit: "2", Sysctls: true, Args: []string{"-cpu", "1ms", c.flag, c.value}}.deploy(t)
			args := []string{"-target", c.name + ":80", "-rate", "40", "-conns", "8", "-new-conn"}
			if c.name == "tfo" {
				args = append(args, "-tfo")
			}
			Load{NS: ns, Name: c.name + "-load", Sysctls: true, Args: args}.deploy(t)
			o := observe(t, ns, "deploy/"+c.name, obsFor)
			loadInside(t, ns, c.name+"-load", o)
			r := o.result(t)
			l := loadReport(t, ns, c.name+"-load")
			p := r.port(t, "app", 8080, false)
			ct := r.container(t, "app")
			exact(t, r, p, ct, l.Requests, l)
			if ct.Coverage.EarlyData < l.Requests/2 {
				t.Errorf("%s: %d early-data requests of %d", c.name, ct.Coverage.EarlyData, l.Requests)
			}
		})
	}
}

// A tainted node: the probe pod tolerates every taint. NoExecute evicts any
// pod without a toleration, nodeName or not, so this checks the tolerations.
func TestC_TaintedNode(t *testing.T) {
	ns := namespace(t, "taint")
	busyServer(ns, "").deploy(t)
	alwaysLoad(ns, "api:80", "50").deploy(t)
	// The target pods tolerate the taint; the probe must too.
	kubectl(t, "-n", ns, "patch", "deployment/api", "--type=json", "-p",
		`[{"op":"add","path":"/spec/template/spec/tolerations","value":[{"key":"kt-e2e","operator":"Exists"}]}]`)
	rollout(t, ns, "deployment/api")
	nodes := kubectl(t, "-n", ns, "get", "pods", "-l", "app=api", "-o", "jsonpath={.items[*].spec.nodeName}")
	if !strings.Contains(nodes, worker2) {
		t.Skipf("no target pod on %s (%q)", worker2, nodes)
	}
	kubectl(t, "taint", "node", worker2, "kt-e2e=1:NoExecute")
	t.Cleanup(func() { _, _ = kubectlErr("taint", "node", worker2, "kt-e2e-") })
	r := observe(t, ns, "deploy/api", time.Minute).result(t)
	if len(r.NotCovered) != 0 || len(r.Targets) != 0 {
		t.Errorf("tainted node not covered: %v %v", r.NotCovered, r.Targets)
	}
	probeNodes := kubectl(t, "-n", "kubectl-throttle", "get", "pods", "-l", "kubectl-throttle/session="+r.Session,
		"-o", "jsonpath={.items[*].spec.nodeName}")
	if !strings.Contains(probeNodes, worker2) {
		t.Errorf("no probe ran on the tainted node (probes on %q)", probeNodes)
	}
}
