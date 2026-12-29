// SPDX-License-Identifier: GPL-3.0-or-later

//go:build e2e

// Package suite is the end-to-end suite. It runs only against a kind cluster
// (context "kind-*"), builds and pushes the probe and workload images to the
// local registry, installs the policy, and runs each case in its own
// namespace with a unique name, so runs never share state.
//
//	test/e2e/cluster.sh
//	go test -tags e2e ./test/e2e/suite -run '^TestA' -v -timeout 2h -parallel 4
//
// CI runs phase A on every push and phases B and C weekly (.github/workflows).
//
// Environment: KT_CONTEXT (default kind-kt), KT_REGISTRY (default
// localhost:5001).
package suite

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	kctx     = envOr("KT_CONTEXT", "kind-kt")
	registry = envOr("KT_REGISTRY", "localhost:5001")
	runID    = randHex(3)

	root       string // repository root
	work       string // build directory
	bin        string // the CLI
	probeImage string // registry/kt-probe@sha256:…
	wlImage    string // registry/kt-wl@sha256:…
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func TestMain(m *testing.M) {
	if !strings.HasPrefix(kctx, "kind-") {
		fmt.Fprintf(os.Stderr, "refusing to run: context %q is not a kind cluster\n", kctx)
		os.Exit(1)
	}
	code, err := setup()
	if err != nil {
		fmt.Fprintln(os.Stderr, "setup:", err)
		os.Exit(1)
	}
	if code == 0 {
		code = m.Run()
	}
	_ = os.RemoveAll(work)
	os.Exit(code)
}

func setup() (int, error) {
	var err error
	if root, err = filepath.Abs("../../.."); err != nil {
		return 1, err
	}
	if work, err = os.MkdirTemp("", "kt-e2e-"); err != nil {
		return 1, err
	}
	if err := kindOnly(); err != nil {
		return 1, err
	}
	if err := restoreNodes(); err != nil {
		return 1, err
	}
	bin = filepath.Join(work, "kubectl-throttle")
	if _, err := sh(root, "env", "CGO_ENABLED=0", "go", "build", "-trimpath", "-o", bin, "./cmd/kubectl-throttle"); err != nil {
		return 1, err
	}
	if probeImage, err = image("kt-probe", "./cmd/probe", "/probe"); err != nil {
		return 1, err
	}
	if wlImage, err = image("kt-wl", "./test/e2e/ktwl", "/ktwl"); err != nil {
		return 1, err
	}
	inst, err := os.ReadFile(filepath.Join(root, "deploy/install.yaml"))
	if err != nil {
		return 1, err
	}
	// Allow only the image just built, whatever digests the release put there.
	re := regexp.MustCompile(`(?m)^  allowed: ".*"$`)
	if !re.Match(inst) {
		return 1, fmt.Errorf("deploy/install.yaml has no allowed line")
	}
	inst = re.ReplaceAllLiteral(inst, []byte(`  allowed: "`+probeImage+`"`))
	if _, err := shIn(string(inst), "", "kubectl", "--context", kctx, "apply", "-f", "-"); err != nil {
		return 1, err
	}
	if _, err := shIn(string(rbacYAML()), "", "kubectl", "--context", kctx, "apply", "-f", "-"); err != nil {
		return 1, err
	}
	// A RuntimeClass, so the policy test reaches the policy with one.
	rc := "apiVersion: node.k8s.io/v1\nkind: RuntimeClass\nmetadata: {name: kt-e2e-runc}\nhandler: runc\n"
	if _, err := shIn(rc, "", "kubectl", "--context", kctx, "apply", "-f", "-"); err != nil {
		return 1, err
	}
	fmt.Fprintf(os.Stderr, "run %s: probe %s, workload %s\n", runID, probeImage, wlImage)
	return 0, nil
}

// kindOnly refuses any cluster but a local kind one: the API server must be
// on a loopback address and every node a kind node.
func kindOnly() error {
	srv, err := sh("", "kubectl", "--context", kctx, "config", "view", "--minify", "-o", "jsonpath={.clusters[0].cluster.server}")
	if err != nil {
		return err
	}
	u, err := url.Parse(strings.TrimSpace(srv))
	if err != nil {
		return err
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("context %s points at %s, not a local kind cluster", kctx, srv)
	}
	ids, err := sh("", "kubectl", "--context", kctx, "get", "nodes", "-o", "jsonpath={.items[*].spec.providerID}")
	if err != nil {
		return err
	}
	for _, id := range strings.Fields(ids) {
		if !strings.HasPrefix(id, "kind://") {
			return fmt.Errorf("context %s has node %s, not a kind node", kctx, id)
		}
	}
	if strings.TrimSpace(ids) == "" {
		return fmt.Errorf("context %s: no node has a kind provider ID", kctx)
	}
	return nil
}

// kubeletBackup is where phase C keeps a node's original kubelet config.
const kubeletBackup = "/var/lib/kubelet/config.yaml.kt-e2e-orig"

// restoreNodes undoes what a killed earlier run left on the nodes: a changed
// kubelet config and the test taint.
func restoreNodes() error {
	out, err := sh("", "kubectl", "--context", kctx, "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return err
	}
	for _, n := range strings.Fields(out) {
		if _, err := sh("", "docker", "exec", n, "test", "-f", kubeletBackup); err == nil {
			fmt.Fprintf(os.Stderr, "restoring the kubelet config of %s from an earlier run\n", n)
			if _, err := sh("", "docker", "exec", n, "sh", "-c",
				"mv "+kubeletBackup+" /var/lib/kubelet/config.yaml && systemctl restart kubelet"); err != nil {
				return err
			}
		}
		_, _ = sh("", "kubectl", "--context", kctx, "taint", "node", n, "kt-e2e-", "--overwrite")
	}
	return nil
}

func rbacYAML() []byte {
	b, _ := os.ReadFile(filepath.Join(root, "deploy/rbac.yaml"))
	return b
}

// image builds a static binary into a scratch image and pushes it, returning
// the digest reference.
func image(name, pkg, path string) (string, error) {
	dir := filepath.Join(work, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	base := filepath.Base(path)
	if _, err := sh(root, "env", "CGO_ENABLED=0", "go", "build", "-trimpath", "-o", filepath.Join(dir, base), pkg); err != nil {
		return "", err
	}
	df := fmt.Sprintf("FROM scratch\nCOPY %s %s\nENTRYPOINT [%q]\n", base, path, path)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o644); err != nil {
		return "", err
	}
	tag := fmt.Sprintf("%s/%s:e2e", registry, name)
	if _, err := sh(dir, "docker", "build", "-q", "-t", tag, "."); err != nil {
		return "", err
	}
	out, err := sh(dir, "docker", "push", tag)
	if err != nil {
		return "", err
	}
	m := regexp.MustCompile(`digest: (sha256:[0-9a-f]{64})`).FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("no digest in push output: %s", out)
	}
	return fmt.Sprintf("%s/%s@%s", registry, name, m[1]), nil
}

func sh(dir string, name string, args ...string) (string, error) {
	return shIn("", dir, name, args...)
}

func shIn(stdin, dir string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, out.String())
	}
	return out.String(), nil
}

// kubectl runs kubectl against the test cluster and fails the test on error.
func kubectl(t *testing.T, args ...string) string {
	t.Helper()
	out, err := kubectlErr(args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func kubectlErr(args ...string) (string, error) {
	cmd := exec.Command("kubectl", append([]string{"--context", kctx}, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String() + errb.String(), fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, errb.String())
	}
	return out.String(), nil
}

func apply(t *testing.T, yaml string) {
	t.Helper()
	if _, err := shIn(yaml, "", "kubectl", "--context", kctx, "apply", "-f", "-"); err != nil {
		t.Fatal(err)
	}
}

// namespace creates a fresh namespace for one case and scales its workloads
// to zero when the case ends, so the cluster's CPU goes to the next cases.
func namespace(t *testing.T, name string) string {
	t.Helper()
	ns := fmt.Sprintf("e2e-%s-%s", name, runID)
	apply(t, fmt.Sprintf("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n  labels: {kt-e2e: %q}\n", ns, runID))
	t.Cleanup(func() {
		if os.Getenv("KT_E2E_KEEP") != "" {
			return
		}
		_, _ = kubectlErr("-n", ns, "scale", "deployment,statefulset", "--all", "--replicas=0")
		out, _ := kubectlErr("-n", ns, "get", "daemonset", "-o", "name")
		for _, ds := range strings.Fields(out) {
			_, _ = kubectlErr("-n", ns, "patch", ds, "--type=merge", "-p", `{"spec":{"template":{"spec":{"nodeSelector":{"kt-e2e":"off"}}}}}`)
		}
	})
	return ns
}

func rollout(t *testing.T, ns, ref string) {
	t.Helper()
	kubectl(t, "-n", ns, "rollout", "status", ref, "--timeout=300s")
}

// proc is a running CLI.
type proc struct {
	cmd    *exec.Cmd
	stdout bytes.Buffer
	mu     sync.Mutex
	stderr []string
	done   chan struct{}
	err    error
}

// kt runs the CLI to completion.
func kt(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	p := ktStart(t, "", args...)
	p.wait(t, 30*time.Minute)
	return p.stdout.String(), p.stderrText(), p.err
}

// ktStart starts the CLI with the test context and probe image.
func ktStart(t *testing.T, stdin string, args ...string) *proc {
	t.Helper()
	return ktStartAs(t, stdin, []string{"--context", kctx}, args...)
}

func ktStartAs(t *testing.T, stdin string, conn []string, args ...string) *proc {
	t.Helper()
	full := append(append(append([]string{}, conn...), "--image", probeImage), args...)
	p := &proc{cmd: exec.Command(bin, full...), done: make(chan struct{})}
	p.cmd.Stdout = &p.stdout
	if stdin != "" {
		p.cmd.Stdin = strings.NewReader(stdin)
	}
	pr, pw := io.Pipe()
	p.cmd.Stderr = pw
	t.Logf("$ kubectl-throttle %s", strings.Join(args, " "))
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			p.mu.Lock()
			p.stderr = append(p.stderr, sc.Text())
			p.mu.Unlock()
		}
	}()
	go func() {
		p.err = p.cmd.Wait()
		_ = pw.Close()
		time.Sleep(50 * time.Millisecond) // let the scanner drain
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			// Interrupt first: a trial reverts its pods on Ctrl-C.
			_ = p.cmd.Process.Signal(os.Interrupt)
			select {
			case <-p.done:
			case <-time.After(2 * time.Minute):
				_ = p.cmd.Process.Kill()
			}
		}
		t.Logf("stderr of kubectl-throttle %s:\n%s", strings.Join(args, " "), p.stderrText())
	})
	return p
}

func (p *proc) stderrText() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.stderr, "\n")
}

// waitStderr waits for a stderr line matching re and returns its submatches.
func (p *proc) waitStderr(t *testing.T, re string, timeout time.Duration) []string {
	t.Helper()
	rx := regexp.MustCompile(re)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		for _, l := range p.stderr {
			if m := rx.FindStringSubmatch(l); m != nil {
				p.mu.Unlock()
				return m
			}
		}
		p.mu.Unlock()
		select {
		case <-p.done:
			t.Fatalf("CLI exited (%v) before printing %q:\nstdout:\n%s\nstderr:\n%s", p.err, re, p.stdout.String(), p.stderrText())
		case <-time.After(200 * time.Millisecond):
		}
	}
	t.Fatalf("no stderr line %q within %v:\n%s", re, timeout, p.stderrText())
	return nil
}

func (p *proc) wait(t *testing.T, timeout time.Duration) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(timeout):
		// Interrupt first: a trial reverts its pods on Ctrl-C.
		_ = p.cmd.Process.Signal(os.Interrupt)
		select {
		case <-p.done:
		case <-time.After(2 * time.Minute):
			_ = p.cmd.Process.Kill()
		}
		t.Fatalf("CLI did not finish within %v:\n%s", timeout, p.stderrText())
	}
}

// Report mirrors the observe JSON.
type Report struct {
	Session    string            `json:"session"`
	Ports      []Port            `json:"ports"`
	Containers []Container       `json:"containers"`
	NotCovered map[string]string `json:"notCovered"`
	Skipped    []string          `json:"skipped"`
	Warnings   []string          `json:"warnings"`
	Approx     bool              `json:"approximate"`
	TrialCmd   string            `json:"trialCommand"`
	Targets    []string          `json:"targetProblems"`
	PodLimit   bool              `json:"podLevelLimit"`
	HookMisses map[string]uint64 `json:"hookMisses"`
}

// sockMisses sums the skipped runs of the socket hooks.
func (r *Report) sockMisses() int64 {
	var n int64
	for prog, m := range r.HookMisses {
		if !strings.HasPrefix(prog, "on_throttle") && !strings.HasPrefix(prog, "on_unthrottle") {
			n += int64(m)
		}
	}
	return n
}

type Port struct {
	Container  string      `json:"container"`
	Port       int         `json:"port"`
	TLSFirst   bool        `json:"tlsFirst"`
	Requests   int64       `json:"requests"`
	P50Ns      float64     `json:"p50Ns"`
	P99Ns      float64     `json:"p99Ns"`
	P99UpperNs float64     `json:"p99UpperNs"`
	Share      float64     `json:"throttleShare"`
	Verdict    string      `json:"verdict"`
	Suggestion *Suggestion `json:"suggestion"`
	Clamped    int         `json:"clampedBuckets"`
}

type Suggestion struct {
	CantTell    bool        `json:"cantTell"`
	Reason      string      `json:"reason"`
	Suggested   *Prediction `json:"suggested"`
	NoWaitShare float64     `json:"noWaitShare"`
	LowConf     bool        `json:"lowConfidence"`
	Curve       []Prediction
}

type Prediction struct {
	MilliCPU int64   `json:"milliCPU"`
	Share    float64 `json:"share"`
	P99Ns    float64 `json:"p99Ns"`
}

type Container struct {
	Name             string   `json:"name"`
	ThrottledPeriods int64    `json:"throttledPeriods"`
	ThrottledUs      int64    `json:"throttledUs"`
	Runs             int64    `json:"runs"`
	MissedRuns       int64    `json:"missedRuns"`
	Coverage         Coverage `json:"coverage"`
	Restarted        []string `json:"restartedPods"`
}

type Coverage struct {
	NewConns       int64 `json:"newConns"`
	Adopted        int64 `json:"adopted"`
	HealthExcluded int64 `json:"healthExcluded"`
	TooLong        int64 `json:"tooLong"`
	NoSend         int64 `json:"noSend"`
	Corrections    int64 `json:"corrections"`
	EarlyData      int64 `json:"earlyData"`
	ThrottleEvents int64 `json:"throttleEvents"`
	HookGaps       int64 `json:"hookGaps"`
}

func (r *Report) port(t *testing.T, container string, port int, tlsFirst bool) Port {
	t.Helper()
	for _, p := range r.Ports {
		if p.Container == container && p.Port == port && p.TLSFirst == tlsFirst {
			return p
		}
	}
	t.Fatalf("no port %s:%d (tlsFirst %v) in %+v", container, port, tlsFirst, r.Ports)
	return Port{}
}

func (r *Report) container(t *testing.T, name string) Container {
	t.Helper()
	for _, c := range r.Containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no container %s in %+v", name, r.Containers)
	return Container{}
}

// Observation is a running observe with its counting window.
type Observation struct {
	p                *proc
	Session          string
	Start, Stop, End time.Time
	maxRequest       time.Duration
}

// observe starts `observe -o json` and waits for its counting window.
func observe(t *testing.T, ns, workload string, forDur time.Duration, extra ...string) *Observation {
	t.Helper()
	args := append([]string{"-n", ns, "observe", workload, "--for", forDur.String(), "-o", "json"}, extra...)
	o := &Observation{p: ktStart(t, "", args...), maxRequest: 30 * time.Second}
	for i, a := range extra {
		if a == "--max-request" && i+1 < len(extra) {
			o.maxRequest, _ = time.ParseDuration(extra[i+1])
		}
	}
	m := o.p.waitStderr(t, `Session (\S+): .* Counting (\S+) to (\S+) \(server time\)`, 3*time.Minute)
	o.Session = m[1]
	o.Start, o.End = clock(t, m[2]), clock(t, m[3])
	o.Stop = o.End.Add(-o.maxRequest)
	t.Logf("session %s counts %s to %s (window starts stop at %s)", o.Session, o.Start.Format(time.TimeOnly),
		o.End.Format(time.TimeOnly), o.Stop.Format(time.TimeOnly))
	return o
}

// clock turns a printed local time of day into the nearest such time.
func clock(t *testing.T, s string) time.Time {
	t.Helper()
	tod, err := time.ParseInLocation(time.TimeOnly, s, time.Local)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c := time.Date(now.Year(), now.Month(), now.Day(), tod.Hour(), tod.Minute(), tod.Second(), 0, time.Local)
	switch {
	case c.Sub(now) > 12*time.Hour:
		c = c.AddDate(0, 0, -1)
	case now.Sub(c) > 12*time.Hour:
		c = c.AddDate(0, 0, 1)
	}
	return c
}

// result waits for the observe to finish and parses its report.
func (o *Observation) result(t *testing.T) *Report {
	t.Helper()
	o.p.wait(t, time.Until(o.End)+4*time.Minute)
	if o.p.err != nil {
		t.Fatalf("observe failed: %v\nstdout:\n%s\nstderr:\n%s", o.p.err, o.p.stdout.String(), o.p.stderrText())
	}
	var r Report
	if err := json.Unmarshal(o.p.stdout.Bytes(), &r); err != nil {
		t.Fatalf("observe output is not JSON: %v\n%s", err, o.p.stdout.String())
	}
	t.Logf("observe report: %s", compact(o.p.stdout.Bytes()))
	return &r
}

func compact(b []byte) string {
	var buf bytes.Buffer
	if json.Compact(&buf, b) != nil {
		return string(b)
	}
	return buf.String()
}

// LoadResult mirrors ktwl's run result.
type LoadResult struct {
	Requests int64   `json:"requests"`
	Errors   int64   `json:"errors"`
	Conns    int64   `json:"conns"`
	Dropped  int64   `json:"dropped"`
	P50Ns    float64 `json:"p50Ns"`
	P99Ns    float64 `json:"p99Ns"`
}

func podName(t *testing.T, ns, app string) string {
	t.Helper()
	out := kubectl(t, "-n", ns, "get", "pods", "-l", "app="+app, "--field-selector=status.phase=Running", "-o", "jsonpath={.items[0].metadata.name}")
	if out == "" {
		t.Fatalf("no running pod with app=%s", app)
	}
	return out
}

func podNames(t *testing.T, ns, app string) []string {
	t.Helper()
	return strings.Fields(kubectl(t, "-n", ns, "get", "pods", "-l", "app="+app, "--field-selector=status.phase=Running",
		"-o", "jsonpath={.items[*].metadata.name}"))
}

// loadRun tells a load pod to send requests between from and to.
func loadRun(t *testing.T, ns, app string, from, to time.Time) {
	t.Helper()
	pod := podName(t, ns, app)
	kubectl(t, "-n", ns, "exec", pod, "--", "/ktwl", "ctl", "run",
		fmt.Sprint(from.UnixMilli()), fmt.Sprint(to.UnixMilli()))
}

// loadInside runs the load inside an observation's counting window, with a
// margin on each side.
func loadInside(t *testing.T, ns, app string, o *Observation) {
	t.Helper()
	loadRun(t, ns, app, o.Start.Add(10*time.Second), o.Stop.Add(-10*time.Second))
}

func loadReport(t *testing.T, ns, app string) LoadResult {
	t.Helper()
	pod := podName(t, ns, app)
	out := kubectl(t, "-n", ns, "exec", pod, "--", "/ktwl", "ctl", "report")
	var r LoadResult
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("load report: %v: %s", err, out)
	}
	t.Logf("load %s: %+v", app, r)
	return r
}

// leaseFor reports whether a trial Lease names the workload's namespace.
func leaseFor(t *testing.T, ns string) []string {
	t.Helper()
	out := kubectl(t, "-n", "kubectl-throttle", "get", "leases", "-l", "app.kubernetes.io/name=kubectl-throttle", "-o", "json")
	var l struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"items"`
	}
	_ = json.Unmarshal([]byte(out), &l)
	var names []string
	for _, it := range l.Items {
		for _, v := range it.Metadata.Annotations {
			if strings.Contains(v, ns) {
				names = append(names, it.Metadata.Name)
				break
			}
		}
	}
	return names
}

// jobsOf lists the probe Jobs of a session.
func jobsOf(t *testing.T, session string) []string {
	t.Helper()
	return strings.Fields(kubectl(t, "-n", "kubectl-throttle", "get", "jobs", "-l", "kubectl-throttle/session="+session, "-o", "name"))
}

// cpuLimits returns each pod's CPU limit of a container, as the spec asks
// for it; with a different applied limit (status), "spec/applied".
func cpuLimits(t *testing.T, ns, app, container string) map[string]string {
	t.Helper()
	out := kubectl(t, "-n", ns, "get", "pods", "-l", "app="+app, "-o", "json")
	var l struct {
		Items []struct {
			Metadata struct {
				Name              string  `json:"name"`
				DeletionTimestamp *string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Spec struct {
				Containers []struct {
					Name      string `json:"name"`
					Resources struct {
						Limits map[string]string `json:"limits"`
					} `json:"resources"`
				} `json:"containers"`
			} `json:"spec"`
			Status struct {
				ContainerStatuses []struct {
					Name      string `json:"name"`
					Resources *struct {
						Limits map[string]string `json:"limits"`
					} `json:"resources"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, it := range l.Items {
		if it.Metadata.DeletionTimestamp != nil {
			continue
		}
		for _, c := range it.Spec.Containers {
			if c.Name == container {
				m[it.Metadata.Name] = c.Resources.Limits["cpu"]
			}
		}
		for _, cs := range it.Status.ContainerStatuses {
			if cs.Name == container && cs.Resources != nil {
				if got := cs.Resources.Limits["cpu"]; got != "" && !sameCPU(got, m[it.Metadata.Name]) {
					m[it.Metadata.Name] += "/" + got
				}
			}
		}
	}
	return m
}

func restarts(t *testing.T, ns, app string) string {
	t.Helper()
	return kubectl(t, "-n", ns, "get", "pods", "-l", "app="+app, "-o",
		"jsonpath={range .items[*]}{.metadata.name}={.status.containerStatuses[*].restartCount} {end}")
}

// within reports whether got is within frac of want.
func within(got, want, frac float64) bool {
	if want == 0 {
		return got == 0
	}
	d := (got - want) / want
	return d <= frac && d >= -frac
}

func ms(ns float64) string { return fmt.Sprintf("%.1fms", ns/1e6) }

// sameCPU compares two CPU quantities as the API writes them ("1" and
// "1000m" are equal).
func sameCPU(a, b string) bool {
	milli := func(q string) string {
		if strings.HasSuffix(q, "m") {
			return strings.TrimSuffix(q, "m")
		}
		return q + "000"
	}
	return a == b || milli(a) == milli(b)
}
