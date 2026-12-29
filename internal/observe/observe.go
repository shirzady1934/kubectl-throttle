// SPDX-License-Identifier: GPL-3.0-or-later

// Package observe runs the observe command: preflight, probe Jobs, report.
package observe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"

	"github.com/shirzady1934/kubectl-throttle/internal/jobspec"
	"github.com/shirzady1934/kubectl-throttle/internal/plan"
	"github.com/shirzady1934/kubectl-throttle/internal/preflight"
	"github.com/shirzady1934/kubectl-throttle/internal/probeenv"
	"github.com/shirzady1934/kubectl-throttle/internal/report"
	"github.com/shirzady1934/kubectl-throttle/internal/resolve"
	"github.com/shirzady1934/kubectl-throttle/internal/session"
	"github.com/shirzady1934/kubectl-throttle/internal/trialcheck"
	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

// Options are the observe flags.
type Options struct {
	Namespace   string
	Workload    string
	ToolNS      string
	Image       string
	For         time.Duration
	Container   string
	Port        int
	MaxShare    float64
	MaxShareSet bool // --max-share was given
	MaxRequest  time.Duration
	Output      string
	Out         io.Writer
	Log         io.Writer
}

// Validate checks the flags.
func (o *Options) Validate() error {
	switch {
	case !(o.MaxShare >= 0.01 && o.MaxShare <= 1): // NaN fails too
		return fmt.Errorf("--max-share must be between 1%% and 100%%")
	case o.MaxRequest <= 0 || o.MaxRequest > probeenv.MaxRequestCap:
		return fmt.Errorf("--max-request must be in (0, %v]", probeenv.MaxRequestCap)
	case o.For < 30*time.Second:
		return fmt.Errorf("--for must be at least 30s")
	case o.For <= o.MaxRequest:
		return fmt.Errorf("--for must be longer than --max-request")
	}
	return jobspec.ValidateImage(o.Image)
}

// Run observes the workload and prints the report.
func Run(ctx context.Context, c resolve.Clients, o Options) error {
	if err := o.Validate(); err != nil {
		return err
	}
	if err := preflight.CheckAccess(ctx, c.Kube, preflight.ObserveAccess(o.Namespace, o.ToolNS)); err != nil {
		return err
	}
	warn, err := preflight.ToolNamespace(ctx, c.Kube, o.ToolNS)
	if err != nil {
		return err
	}
	for _, w := range warn {
		fmt.Fprintln(o.Log, "Warning:", w)
	}
	for _, u := range trialcheck.Unreverted(ctx, c.Kube, o.ToolNS) {
		fmt.Fprintln(o.Log, "Note:", u)
	}
	p, err := plan.Build(ctx, c, o.Namespace, o.Workload, resolve.Options{Container: o.Container, Port: o.Port})
	if errors.Is(err, plan.ErrNoLimit) {
		fmt.Fprintln(o.Out, err.Error())
		return nil
	}
	if err != nil {
		return err
	}
	if msg := trialcheck.LiveTrialWarning(ctx, c.Kube, o.ToolNS, p.Owner); msg != "" {
		fmt.Fprintln(o.Log, "Warning:", msg)
	}
	id := session.NewID()
	spec := &session.Spec{ID: id, ToolNS: o.ToolNS, Image: o.Image, Window: o.For, MaxRequest: o.MaxRequest, Configs: p.Configs}
	// The anchor: the last dry run, right before the Jobs.
	for _, node := range p.Nodes() {
		pod, err := jobspec.DryRunPod(o.ToolNS, p.Configs[node], o.Image)
		if err != nil {
			return err
		}
		before := time.Now()
		srv, warn, err := preflight.DryRun(ctx, c.Kube, pod)
		if err != nil {
			return err
		}
		for _, w := range warn {
			fmt.Fprintf(o.Log, "Warning: node %s: %s\n", node, w)
		}
		spec.Anchor = srv
		spec.Skew = preflight.Skew(srv, before, time.Now())
	}
	if spec.Skew > 30*time.Second || spec.Skew < -30*time.Second {
		fmt.Fprintf(o.Log, "Warning: this machine's clock is %v off the API server's.\n", spec.Skew)
	}
	spec.Fill()
	for _, c := range p.Configs {
		c.MaxShare = o.MaxShare
	}
	start, _, end := spec.Times()
	deleteJobs := func() {
		dctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := session.Delete(dctx, c.Kube, o.ToolNS, id); err != nil {
			fmt.Fprintf(o.Log, "Warning: delete probe Jobs of session %s: %v\n", id, err)
		}
	}
	if err := session.Create(ctx, c.Kube, spec); err != nil {
		deleteJobs()
		return err
	}
	fmt.Fprintf(o.Log, "Session %s: %d probe(s) on %s. Counting %s to %s (server time).\n",
		id, len(p.Configs), strings.Join(p.Nodes(), ", "), start.Format(time.TimeOnly), end.Format(time.TimeOnly))

	fctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	headers := map[string]*wire.Header{}
	spec.OnNodeHeader = func(node string, h *wire.Header) {
		mu.Lock()
		defer mu.Unlock()
		headers[node] = h
		if len(headers) == len(p.Configs) && noQuota(headers) {
			cancel() // every target found, none with a real quota
		}
	}
	nodes := session.Follow(fctx, c.Kube, spec)
	if ctx.Err() != nil {
		deleteJobs()
		return ctx.Err()
	}
	mu.Lock()
	allNoQuota := len(headers) == len(p.Configs) && noQuota(headers)
	mu.Unlock()
	if allNoQuota {
		deleteJobs()
		fmt.Fprintln(o.Out, "No quota, so no throttling: cpu.max is \"max\" for every target (kubelet --cpu-cfs-quota=false or exclusive CPUs).")
		return nil
	}
	r := report.Build(nodes, o.MaxShare, p.PodLimit)
	r.Session = id
	r.Workload = o.Namespace + "/" + p.Owner.String()
	r.Window = o.For.String()
	for _, s := range p.Skipped {
		r.Skipped = append(r.Skipped, fmt.Sprintf("%s:%d (%s)", s.Container, s.Port, s.Reason))
	}
	r.Warnings = append(r.Warnings, p.Warnings...)
	r.TrialCommand = trialCommand(o, p, r)
	if err := r.Print(o.Out, o.Output); err != nil {
		return err
	}
	if len(r.NotCovered) == len(nodes) {
		return errors.New("no node was covered: nothing was measured")
	}
	return nil
}

// noQuota reports that every target was found and none has a real quota. A
// target the probe could not find says nothing about quotas.
func noQuota(headers map[string]*wire.Header) bool {
	found := 0
	for _, h := range headers {
		if h.Error != "" {
			return false
		}
		for _, t := range h.Targets {
			if !t.Found {
				return false
			}
			found++
			if t.Quota {
				return false
			}
		}
	}
	return found > 0
}

// trialCommand prints a trial command only when trial would accept it.
func trialCommand(o Options, p *plan.Plan, r *report.Report) string {
	for _, ctr := range p.Containers {
		milli, port := r.Suggested(ctr)
		if milli == 0 {
			// "Can't tell": a trial at the first grid value probes the effect.
			milli, port = r.FirstGridValue(ctr)
		}
		if milli == 0 {
			continue
		}
		if why := trialcheck.StaticRefusal(p, ctr, milli); why != "" {
			return "trial not possible: " + why
		}
		cmd := fmt.Sprintf("kubectl throttle trial %s -n %s --container %s --limit %dm --port %d",
			o.Workload, o.Namespace, ctr, milli, port)
		if o.ToolNS != "kubectl-throttle" {
			cmd += " --tool-namespace " + o.ToolNS
		}
		return cmd
	}
	return ""
}

// Rebuild rebuilds a finished session's report from its probe logs. The
// threshold, pod-level limit and counting start come from the session's own
// probe config; a --max-share given with --session overrides the threshold.
func Rebuild(ctx context.Context, kc kubernetes.Interface, o Options, id string) error {
	if o.MaxShareSet && !(o.MaxShare >= 0.01 && o.MaxShare <= 1) {
		return fmt.Errorf("--max-share must be between 1%% and 100%%")
	}
	pods, err := finishedPods(ctx, kc, o.ToolNS, id)
	if err != nil {
		return err
	}
	nodes := map[string]*session.Node{}
	maxShare, podLimit, workload := 0.0, false, ""
	for _, pod := range pods {
		n := &session.Node{Name: pod.Spec.NodeName}
		nodes[n.Name] = n
		cfg := podConfig(&pod)
		if cfg != nil {
			podLimit = podLimit || cfg.PodLimit
			if cfg.MaxShare > 0 {
				maxShare = cfg.MaxShare
			}
			workload = cfg.Workload
		}
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			n.Err = fmt.Sprintf("probe pod %s is %s", pod.Name, pod.Status.Phase)
			continue
		}
		stream, err := kc.CoreV1().Pods(o.ToolNS).GetLogs(pod.Name, &corev1.PodLogOptions{Container: jobspec.ContainerName}).Stream(ctx)
		if err != nil {
			n.Err = err.Error()
			continue
		}
		rd := wire.NewReader()
		err = rd.Scan(stream, func(rec *wire.Record) error {
			switch {
			case rec.Header != nil:
				n.Header = rec.Header
				// The same rule as the live report: a late attach is not covered.
				if cfg != nil && rec.Header.AttachWallNs > cfg.CountStartWall {
					n.Late = true
				}
			case rec.Kind == wire.KindSummary:
				n.Summary = rec.Cumulative
			case rec.Cumulative != nil:
				n.Checkpoint = rec.Cumulative
			}
			return nil
		})
		stream.Close()
		if err != nil {
			n.Err = err.Error()
		}
		if missing := rd.Incomplete(); len(missing) > 0 && n.Err == "" {
			n.Err = fmt.Sprintf("records %v have missing parts (the log rotated?)", missing)
		}
	}
	if o.MaxShareSet || maxShare == 0 {
		maxShare = o.MaxShare
	}
	r := report.Build(nodes, maxShare, podLimit)
	r.Session = id
	r.Workload = "(rebuilt)"
	if workload != "" {
		r.Workload = workload + " (rebuilt)"
	}
	r.Window = "-"
	if err := r.Print(o.Out, o.Output); err != nil {
		return err
	}
	if len(r.NotCovered) == len(nodes) {
		return errors.New("no node was covered: nothing was measured")
	}
	return nil
}

// podConfig decodes the probe config from a probe pod's env, or nil.
func podConfig(pod *corev1.Pod) *probeenv.Config {
	for _, c := range pod.Spec.Containers {
		for _, e := range c.Env {
			if e.Name != probeenv.EnvName {
				continue
			}
			cfg := &probeenv.Config{}
			if json.Unmarshal([]byte(e.Value), cfg) != nil {
				return nil
			}
			return cfg
		}
	}
	return nil
}

// RebuildMargin is how long past its Job's deadline a rebuild waits for a
// probe that is still writing its final summary (a session just ended).
var RebuildMargin = 30 * time.Second

// finishedPods returns the session's probe pods once none is still running,
// or at the deadline with the ones still running as they are.
// A running probe ends by itself before its Job's activeDeadlineSeconds, so
// the wait is bounded by the latest Job deadline plus a margin. Pending or
// Unknown pods are returned as they are: they will not write a summary.
func finishedPods(ctx context.Context, kc kubernetes.Interface, ns, id string) ([]corev1.Pod, error) {
	sel := labels.Set{jobspec.SessionLabel: id}.String()
	deadline := time.Now().Add(RebuildMargin)
	if jobs, err := kc.BatchV1().Jobs(ns).List(ctx, metav1.ListOptions{LabelSelector: sel}); err == nil {
		for _, j := range jobs.Items {
			if j.Spec.ActiveDeadlineSeconds == nil {
				continue
			}
			d := j.CreationTimestamp.Add(time.Duration(*j.Spec.ActiveDeadlineSeconds)*time.Second + RebuildMargin)
			if d.After(deadline) {
				deadline = d
			}
		}
	}
	for {
		pods, err := kc.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: sel})
		if err != nil {
			return nil, err
		}
		if len(pods.Items) == 0 {
			return nil, fmt.Errorf("session %s has no probe pods left (their Jobs are removed %ds after finishing)", id, jobspec.TTLSeconds)
		}
		var running []string
		for _, p := range pods.Items {
			if p.Status.Phase == corev1.PodRunning {
				running = append(running, p.Spec.NodeName)
			}
		}
		if len(running) == 0 {
			return pods.Items, nil
		}
		if time.Now().After(deadline) {
			// A probe on a lost node stays Running; the rest can still be
			// rebuilt, and Rebuild marks it not covered.
			return pods.Items, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
