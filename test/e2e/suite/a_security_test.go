// SPDX-License-Identifier: GPL-3.0-or-later

//go:build e2e

package suite

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The admission policy admits the probe pod and nothing else in the tool
// namespace. Every variant is created with a server-side dry run, which runs
// admission without creating anything.
func TestA_Policy(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "policy")
	busyServer(ns, "").deploy(t)
	o := observe(t, ns, "deploy/api", time.Minute)

	// The probe pod as the Job controller created it.
	var pods struct {
		Items []map[string]any `json:"items"`
	}
	for end := time.Now().Add(time.Minute); time.Now().Before(end) && len(pods.Items) == 0; time.Sleep(time.Second) {
		out := kubectl(t, "-n", "kubectl-throttle", "get", "pods", "-l", "kubectl-throttle/session="+o.Session, "-o", "json")
		if err := json.Unmarshal([]byte(out), &pods); err != nil {
			t.Fatal(err)
		}
	}
	if len(pods.Items) == 0 {
		t.Fatalf("no probe pod for session %s", o.Session)
	}
	live := pods.Items[0]
	liveName := live["metadata"].(map[string]any)["name"].(string)

	// First, while the probe pod surely still runs (the observe lasts a
	// minute): checks on a running pod.
	// An in-place resize of a running probe pod is held to the same limits.
	// 21m is just above the policy's 20m and fits any node, so only the
	// policy can refuse it.
	_, err := kubectlErr("-n", "kubectl-throttle", "patch", "pod", liveName, "--subresource", "resize", "--dry-run=server",
		"--type", "merge", "-p", `{"spec":{"containers":[{"name":"probe","resources":{"requests":{"cpu":"21m","memory":"64Mi"},"limits":{"memory":"128Mi"}}}]}}`)
	if err == nil {
		t.Errorf("a resize of probe pod %s to a 21m CPU request was admitted", liveName)
	} else if !strings.Contains(err.Error(), "kubectl-throttle-probe") {
		t.Errorf("resize denied, but not by the policy: %v", err)
	}

	// Ephemeral containers are refused on a running probe pod.
	_, err = kubectlErr("-n", "kubectl-throttle", "debug", liveName, "--image", probeImage, "--target", "probe", "--", "/probe")
	if err == nil {
		t.Errorf("an ephemeral container was added to probe pod %s", liveName)
	} else if !strings.Contains(err.Error(), "ephemeral containers are not allowed") {
		t.Errorf("ephemeral container denied, but not by the policy: %v", err)
	}
	base := func() map[string]any {
		b, _ := json.Marshal(live)
		var p map[string]any
		_ = json.Unmarshal(b, &p)
		md := p["metadata"].(map[string]any)
		p["metadata"] = map[string]any{"generateName": "kt-policy-", "namespace": "kubectl-throttle", "labels": md["labels"]}
		delete(p, "status")
		// The service-account token volume is not added: automount is off.
		return p
	}
	c0 := func(p map[string]any) map[string]any {
		return p["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	}
	sc := func(p map[string]any) map[string]any { return c0(p)["securityContext"].(map[string]any) }
	res := func(p map[string]any) map[string]any { return c0(p)["resources"].(map[string]any) }
	spec := func(p map[string]any) map[string]any { return p["spec"].(map[string]any) }
	renamed := func(c map[string]any) map[string]any { c["name"] = "extra"; return c }

	dry := func(p map[string]any) error {
		b, _ := json.Marshal(p)
		_, err := shIn(string(b), "", "kubectl", "--context", kctx, "create", "--dry-run=server", "-f", "-")
		return err
	}
	if err := dry(base()); err != nil {
		t.Fatalf("the probe pod itself is denied: %v", err)
	}

	deny := map[string]func(p map[string]any){
		"other image":           func(p map[string]any) { c0(p)["image"] = wlImage },
		"tag instead of digest": func(p map[string]any) { c0(p)["image"] = registry + "/kt-probe:e2e" },
		"privileged":            func(p map[string]any) { sc(p)["privileged"] = true; sc(p)["allowPrivilegeEscalation"] = true },
		"extra capability": func(p map[string]any) {
			sc(p)["capabilities"].(map[string]any)["add"] = []any{"BPF", "PERFMON", "SYS_ADMIN"}
		},
		"capability swapped":   func(p map[string]any) { sc(p)["capabilities"].(map[string]any)["add"] = []any{"BPF", "SYS_ADMIN"} },
		"no drop ALL":          func(p map[string]any) { delete(sc(p)["capabilities"].(map[string]any), "drop") },
		"privilege escalation": func(p map[string]any) { sc(p)["allowPrivilegeEscalation"] = true },
		"writable root fs":     func(p map[string]any) { sc(p)["readOnlyRootFilesystem"] = false },
		"proc mount unmasked":  func(p map[string]any) { sc(p)["procMount"] = "Unmasked"; spec(p)["hostUsers"] = false },
		"selinux level":        func(p map[string]any) { sc(p)["seLinuxOptions"] = map[string]any{"type": "spc_t", "level": "s0:c1"} },
		"selinux other type":   func(p map[string]any) { sc(p)["seLinuxOptions"] = map[string]any{"type": "unconfined_t"} },
		"hostPID":              func(p map[string]any) { spec(p)["hostPID"] = true },
		"hostNetwork":          func(p map[string]any) { spec(p)["hostNetwork"] = true },
		"hostIPC":              func(p map[string]any) { spec(p)["hostIPC"] = true },
		"hostUsers":            func(p map[string]any) { spec(p)["hostUsers"] = false },
		"token automount":      func(p map[string]any) { spec(p)["automountServiceAccountToken"] = true },
		"sysctls": func(p map[string]any) {
			spec(p)["securityContext"] = map[string]any{"sysctls": []any{map[string]any{"name": "kernel.shm_rmid_forced", "value": "1"}}}
		},
		"other command": func(p map[string]any) { c0(p)["command"] = []any{"/bin/sh"} },
		"args":          func(p map[string]any) { c0(p)["args"] = []any{"x"} },
		"extra env": func(p map[string]any) {
			c0(p)["env"] = append(c0(p)["env"].([]any), map[string]any{"name": "X", "value": "1"})
		},
		"env from secret": func(p map[string]any) {
			c0(p)["env"] = []any{map[string]any{"name": "KT_CONFIG", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "s", "key": "k"}}}}
		},
		"envFrom": func(p map[string]any) {
			c0(p)["envFrom"] = []any{map[string]any{"configMapRef": map[string]any{"name": "probe-images"}}}
		},
		"second container": func(p map[string]any) {
			spec(p)["containers"] = append(spec(p)["containers"].([]any), renamed(c0(base())))
		},
		"init container": func(p map[string]any) { spec(p)["initContainers"] = []any{renamed(c0(base()))} },
		"host root volume": func(p map[string]any) {
			spec(p)["volumes"].([]any)[0].(map[string]any)["hostPath"] = map[string]any{"path": "/"}
		},
		"extra volume": func(p map[string]any) {
			spec(p)["volumes"] = append(spec(p)["volumes"].([]any), map[string]any{"name": "x", "emptyDir": map[string]any{}})
		},
		"writable mount": func(p map[string]any) { c0(p)["volumeMounts"].([]any)[0].(map[string]any)["readOnly"] = false },
		"mount propagation": func(p map[string]any) {
			c0(p)["volumeMounts"].([]any)[0].(map[string]any)["mountPropagation"] = "HostToContainer"
		},
		"mounted elsewhere":       func(p map[string]any) { c0(p)["volumeMounts"].([]any)[0].(map[string]any)["mountPath"] = "/etc" },
		"host port":               func(p map[string]any) { c0(p)["ports"] = []any{map[string]any{"containerPort": 80, "hostPort": 80}} },
		"seccomp runtime default": func(p map[string]any) { sc(p)["seccompProfile"] = map[string]any{"type": "RuntimeDefault"} },
		"lifecycle exec": func(p map[string]any) {
			c0(p)["lifecycle"] = map[string]any{"postStart": map[string]any{"exec": map[string]any{"command": []any{"/probe"}}}}
		},
		"lifecycle httpGet to any host": func(p map[string]any) {
			c0(p)["lifecycle"] = map[string]any{"postStart": map[string]any{"httpGet": map[string]any{"host": "10.0.0.1", "port": 80}}}
		},
		"readiness httpGet": func(p map[string]any) {
			c0(p)["readinessProbe"] = map[string]any{"httpGet": map[string]any{"host": "10.0.0.1", "port": 80}}
		},
		"runtime class": func(p map[string]any) { spec(p)["runtimeClassName"] = "kt-e2e-runc" },
		"resource claim": func(p map[string]any) {
			spec(p)["resourceClaims"] = []any{map[string]any{"name": "gpu", "resourceClaimName": "x"}}
		},
		"run as non-root user": func(p map[string]any) { sc(p)["runAsUser"] = 1000 },
		// The kubelet evicts pods to admit a system-critical pod with nodeName.
		"system priority": func(p map[string]any) {
			delete(spec(p), "priority")
			spec(p)["priorityClassName"] = "system-node-critical"
		},
		"large cpu request": func(p map[string]any) {
			res(p)["requests"] = map[string]any{"cpu": "64", "memory": "64Mi"}
		},
		"large memory limit": func(p map[string]any) {
			res(p)["limits"] = map[string]any{"memory": "64Gi"}
		},
		"pod-level resources": func(p map[string]any) {
			spec(p)["resources"] = map[string]any{"requests": map[string]any{"cpu": "1", "memory": "1Gi"}}
		},
		"extended resource": func(p map[string]any) {
			res(p)["requests"] = map[string]any{"cpu": "20m", "memory": "64Mi", "hugepages-2Mi": "2Mi"}
			res(p)["limits"] = map[string]any{"memory": "128Mi", "hugepages-2Mi": "2Mi"}
		},
	}
	for name, mutate := range deny {
		p := base()
		mutate(p)
		err := dry(p)
		if err == nil {
			t.Errorf("policy admitted %q", name)
		} else if !strings.Contains(err.Error(), "kubectl-throttle-probe") {
			t.Errorf("%s: denied, but not by the policy, so the policy rule is untested: %v", name, err)
		}
	}

	// Pod-level security fields that the container's own settings override.
	for name, mutate := range map[string]func(p map[string]any){
		"pod-level selinux user": func(p map[string]any) {
			spec(p)["securityContext"] = map[string]any{"seLinuxOptions": map[string]any{"user": "system_u"}}
		},
	} {
		p := base()
		mutate(p)
		if err := dry(p); err == nil {
			t.Logf("NOTE policy admits %q (overridden by the container's seLinuxOptions)", name)
		}
	}

	o.result(t)
}

// The observe role can observe but not trial; the trial role adds trial.
func TestA_RBAC(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "rbac")
	busyServer(ns, "").deploy(t)
	alwaysLoad(ns, "api:80", "50").deploy(t)

	sa := "observer-" + runID
	apply(t, fmt.Sprintf(`
apiVersion: v1
kind: ServiceAccount
metadata: {name: %[1]s, namespace: %[2]s}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: kt-e2e-%[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: kubectl-throttle-observe}
subjects: [{kind: ServiceAccount, name: %[1]s, namespace: %[2]s}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: kt-e2e-%[1]s, namespace: kubectl-throttle}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: kubectl-throttle-observe}
subjects: [{kind: ServiceAccount, name: %[1]s, namespace: %[2]s}]
`, sa, ns))
	kc := saKubeconfig(t, ns, sa)
	conn := []string{"--kubeconfig", kc}

	// trial is refused at preflight, before anything is created.
	p := ktStartAs(t, "", conn, "-n", ns, "trial", "deploy/api", "--container", "app", "--limit", "1", "--yes")
	p.wait(t, 2*time.Minute)
	if p.err == nil {
		t.Errorf("trial ran with the observe role:\n%s", p.stderrText())
	} else if !strings.Contains(p.stderrText(), "pods/resize") && !strings.Contains(p.stderrText(), "leases") {
		t.Errorf("trial refusal does not name the missing permission:\n%s", p.stderrText())
	}
	if l := leaseFor(t, ns); len(l) != 0 {
		t.Errorf("a refused trial left Leases %v", l)
	}

	// observe works with only the observe role.
	p = ktStartAs(t, "", conn, "-n", ns, "observe", "deploy/api", "--for", "1m", "-o", "json")
	p.wait(t, 6*time.Minute)
	if p.err != nil {
		t.Fatalf("observe with the observe role: %v\n%s", p.err, p.stderrText())
	}
	var r Report
	if err := json.Unmarshal(p.stdout.Bytes(), &r); err != nil {
		t.Fatalf("observe output: %v", err)
	}
	if pt := r.port(t, "app", 8080, false); pt.Requests == 0 {
		t.Errorf("no requests measured")
	}

	// Without the tool-namespace Role, observe is refused before any Job.
	sa2 := "nobody-" + runID
	apply(t, fmt.Sprintf(`
apiVersion: v1
kind: ServiceAccount
metadata: {name: %[1]s, namespace: %[2]s}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: kt-e2e-%[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: kubectl-throttle-observe}
subjects: [{kind: ServiceAccount, name: %[1]s, namespace: %[2]s}]
`, sa2, ns))
	p = ktStartAs(t, "", []string{"--kubeconfig", saKubeconfig(t, ns, sa2)}, "-n", ns, "observe", "deploy/api", "--for", "1m")
	p.wait(t, 2*time.Minute)
	if p.err == nil {
		t.Errorf("observe ran without the tool-namespace role")
	}
	if strings.Contains(p.stderrText(), "Session ") {
		t.Errorf("probes started without the tool-namespace role")
	}
}

// saKubeconfig writes a kubeconfig that holds only the service account's
// token, so no other credential can leak into the run.
func saKubeconfig(t *testing.T, ns, sa string) string {
	t.Helper()
	tok := strings.TrimSpace(kubectl(t, "-n", ns, "create", "token", sa, "--duration", "1h"))
	server := kubectl(t, "config", "view", "--minify", "-o", "jsonpath={.clusters[0].cluster.server}")
	ca := kubectl(t, "config", "view", "--raw", "--minify", "-o", "jsonpath={.clusters[0].cluster.certificate-authority-data}")
	kc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters: [{name: kind, cluster: {server: %q, certificate-authority-data: %q}}]
users: [{name: sa, user: {token: %q}}]
contexts: [{name: sa, context: {cluster: kind, user: sa, namespace: %s}}]
current-context: sa
`, server, ca, tok, ns)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(kc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// install and uninstall as a cluster-admin runs them, without changing the
// shared test cluster: --print needs no cluster, --dry-run reaches the API
// server and its admission, and uninstall --dry-run names every object.
func TestA_InstallCommands(t *testing.T) {
	t.Parallel()
	out, _, err := kt(t, "install", "--print", "--bind-group", "sre")
	if err != nil {
		t.Fatalf("install --print: %v", err)
	}
	for _, want := range []string{"kind: ValidatingAdmissionPolicy", "  allowed: \"" + probeImage + "\"",
		"kind: ClusterRoleBinding", "name: sre"} {
		if !strings.Contains(out, want) {
			t.Errorf("install --print lacks %q", want)
		}
	}
	// Without a kubeconfig too.
	cmd := exec.Command(bin, "install", "--print", "--image", probeImage)
	cmd.Env = append(os.Environ(), "KUBECONFIG=/nonexistent")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("install --print without a cluster: %v\n%s", err, b)
	}

	out, _, err = kt(t, "install", "--dry-run")
	if err != nil {
		t.Fatalf("install --dry-run: %v", err)
	}
	if strings.Count(out, "applied (dry run)") < 8 {
		t.Errorf("install --dry-run applied too little:\n%s", out)
	}

	out, _, err = kt(t, "uninstall", "--dry-run")
	if err != nil {
		t.Fatalf("uninstall --dry-run: %v", err)
	}
	for _, want := range []string{"Namespace kubectl-throttle deleted (dry run)", "ValidatingAdmissionPolicy kubectl-throttle-probe deleted (dry run)"} {
		if !strings.Contains(out, want) {
			t.Errorf("uninstall --dry-run lacks %q:\n%s", want, out)
		}
	}
	if _, err := kubectlErr("get", "namespace", "kubectl-throttle"); err != nil {
		t.Errorf("a dry run deleted the namespace: %v", err)
	}
}
