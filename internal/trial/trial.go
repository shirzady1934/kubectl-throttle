// SPDX-License-Identifier: GPL-3.0-or-later

// Package trial runs the A/B trial: half the pods get a higher CPU limit in
// place, both halves are observed in the same window, and the
// difference-in-differences of p99 is reported with a bootstrap interval.
package trial

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/shirzady1934/kubectl-throttle/internal/hist"
	"github.com/shirzady1934/kubectl-throttle/internal/jobspec"
	"github.com/shirzady1934/kubectl-throttle/internal/lease"
	"github.com/shirzady1934/kubectl-throttle/internal/plan"
	"github.com/shirzady1934/kubectl-throttle/internal/preflight"
	"github.com/shirzady1934/kubectl-throttle/internal/probeenv"
	"github.com/shirzady1934/kubectl-throttle/internal/resolve"
	"github.com/shirzady1934/kubectl-throttle/internal/session"
	"github.com/shirzady1934/kubectl-throttle/internal/stats"
	"github.com/shirzady1934/kubectl-throttle/internal/trialcheck"
	"github.com/shirzady1934/kubectl-throttle/internal/ui"
	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

// Timing.
const (
	ResizeWait  = 2 * time.Minute
	AlignBudget = 40 * time.Second // the alignment block and SettleBlocks
	// SettleBlocks are left out after the last resize mark: the first
	// seconds at the new limit carry the transition (a backlog built up at
	// the old limit draining, connections rebalancing), not the steady state
	// the trial compares. With it the window starts 10–30 s after the change
	// (a mark can come up to one block after it).
	SettleBlocks = 1
	ResizeOffset = 5 * time.Second // after the block boundary
	BlockLen     = time.Duration(wire.BlockLen)
)

// VPAGVR is the Vertical Pod Autoscaler.
var VPAGVR = schema.GroupVersionResource{Group: "autoscaling.k8s.io", Version: "v1", Resource: "verticalpodautoscalers"}

// Options are the trial flags.
type Options struct {
	Namespace  string
	Workload   string
	ToolNS     string
	Image      string
	Container  string
	Limit      string
	For        time.Duration
	Baseline   time.Duration
	Port       int
	MaxRequest time.Duration
	Keep       bool
	Seed       uint64
	SeedSet    bool
	Force      bool
	Yes        bool
	User       string
	Output     string
	In         io.Reader
	Out        io.Writer
	Log        io.Writer
}

// Validate checks and normalises the flags.
func (o *Options) Validate() (resource.Quantity, error) {
	parsed, err := resource.ParseQuantity(o.Limit)
	if err != nil || parsed.MilliValue() <= 0 {
		return parsed, fmt.Errorf("--limit %q is not a CPU quantity", o.Limit)
	}
	// Round to millicores, as the API stores it, so the status can match.
	q := *resource.NewMilliQuantity(parsed.MilliValue(), resource.DecimalSI)
	if o.Baseline < time.Minute {
		return q, errors.New("--baseline must be at least 1m")
	}
	o.Baseline = roundUp(o.Baseline, BlockLen)
	if o.For < time.Minute {
		return q, errors.New("--for must be at least 1m")
	}
	if o.MaxRequest <= 0 || o.MaxRequest > probeenv.MaxRequestCap {
		return q, fmt.Errorf("--max-request must be in (0, %v]", probeenv.MaxRequestCap)
	}
	if !o.SeedSet {
		o.Seed = rand.Uint64()
	}
	return q, jobspec.ValidateImage(o.Image)
}

func roundUp(d, step time.Duration) time.Duration {
	if r := d % step; r != 0 {
		return d + step - r
	}
	return d
}

// Result is the trial's output.
type Result struct {
	Session      string            `json:"session"`
	Workload     string            `json:"workload"`
	Container    string            `json:"container"`
	Limit        string            `json:"limit"`
	Resized      []string          `json:"resized"`
	Control      []string          `json:"control"`
	Stats        stats.Result      `json:"stats"`
	ResizedShare float64           `json:"resizedThrottleShare"`
	ControlShare float64           `json:"controlThrottleShare"`
	TrialLength  string            `json:"trialLength"`
	WeightToo    bool              `json:"limitAndWeight,omitempty"` // Guaranteed pods: request raised too
	LeftOut      []string          `json:"leftOut,omitempty"`
	NotCovered   map[string]string `json:"notCovered,omitempty"`
	Kept         bool              `json:"kept"`
	Notes        []string          `json:"notes,omitempty"`
}

type arms struct{ resized, control []corev1.Pod }

// drawArms shuffles the ready pods with the seed; with an odd count the
// control arm gets the extra pod.
func drawArms(pods []corev1.Pod, seed uint64) arms {
	ready := make([]corev1.Pod, 0, len(pods))
	for _, p := range pods {
		if resolve.Ready(&p) {
			ready = append(ready, p)
		}
	}
	sort.Slice(ready, func(i, j int) bool { return ready[i].Name < ready[j].Name })
	rng := rand.New(rand.NewPCG(seed, seed^0x5bd1e995))
	rng.Shuffle(len(ready), func(i, j int) { ready[i], ready[j] = ready[j], ready[i] })
	n := len(ready) / 2
	return arms{resized: ready[:n], control: ready[n:]}
}

// Run runs the trial.
func Run(ctx context.Context, c resolve.Clients, o Options) error {
	limit, err := o.Validate()
	if err != nil {
		return err
	}
	kc := c.Kube
	if err := preflight.CheckAccess(ctx, kc, preflight.TrialAccess(o.Namespace, o.ToolNS)); err != nil {
		return err
	}
	if _, err := preflight.ToolNamespace(ctx, kc, o.ToolNS); err != nil {
		return err
	}
	p, err := plan.Build(ctx, c, o.Namespace, o.Workload, resolve.Options{Container: o.Container, Port: o.Port})
	if err != nil {
		return err
	}
	if o.Container == "" {
		if len(p.Containers) != 1 {
			return fmt.Errorf("several containers have a CPU limit (%s): pass --container", strings.Join(p.Containers, ", "))
		}
		o.Container = p.Containers[0]
	}
	if why := trialcheck.StaticRefusal(p, o.Container, limit.MilliValue()); why != "" {
		return errors.New("trial refused: " + why)
	}
	if err := otherResizers(ctx, c, p.Owner, o); err != nil {
		return err
	}
	if err := preflight.TrialVersions(ctx, kc, p.Nodes()); err != nil {
		return err
	}
	if err := quotaRoom(ctx, kc, p, o, limit); err != nil {
		return err
	}

	a := drawArms(p.Pods, o.Seed)
	if len(a.resized) < 2 || len(a.control) < 2 {
		return fmt.Errorf("trial refused: fewer than %d ready pods", trialcheck.MinPods)
	}
	rec := &lease.Record{Session: session.NewID(), User: o.User, Namespace: o.Namespace, Kind: p.Owner.Kind,
		Name: p.Owner.Name, Limit: limit.String(), Seed: o.Seed}
	guaranteed := false
	for _, pod := range a.resized {
		ct := trialcheck.Container(&pod, o.Container)
		pr := lease.PodRecord{Name: pod.Name, UID: pod.UID, Container: o.Container, Resized: true, Guaranteed: resolve.Guaranteed(&pod)}
		if q, ok := ct.Resources.Limits[corev1.ResourceCPU]; ok {
			pr.OrigLimit = q.String()
		}
		if q, ok := ct.Resources.Requests[corev1.ResourceCPU]; ok {
			pr.OrigRequest = q.String()
		}
		guaranteed = guaranteed || pr.Guaranteed
		rec.Pods = append(rec.Pods, pr)
	}
	for _, pod := range a.control {
		rec.Pods = append(rec.Pods, lease.PodRecord{Name: pod.Name, UID: pod.UID, Container: o.Container})
	}

	printPlan(o, p, a, rec, limit)
	if !o.Yes && !confirm(o.In, o.Log) {
		return errors.New("cancelled")
	}

	// Admission check before taking the lock.
	dry, err := jobspec.DryRunPod(o.ToolNS, p.Configs[p.Nodes()[0]], o.Image)
	if err != nil {
		return err
	}
	if _, _, err := preflight.DryRun(ctx, kc, dry); err != nil {
		return err
	}

	leaseName := lease.Name(p.Owner.Namespace, p.Owner.Kind, p.Owner.Name, p.Owner.UID)
	before := time.Now()
	l, err := acquire(ctx, kc, o.ToolNS, leaseName, rec)
	if err != nil {
		return err
	}
	after := time.Now()

	tctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var lostMu sync.Mutex
	var lostErr error
	// The Lease is renewed until Run returns, through the revert: a Lease
	// left unrenewed while pods are reverted would look expired to cleanup,
	// which would revert them too and release it.
	rctx, rcancel := context.WithCancel(context.Background())
	defer rcancel()
	go lease.Renew(rctx, kc, l, func(err error) {
		lostMu.Lock()
		lostErr = err
		lostMu.Unlock()
		cancel()
	})
	lost := func() error {
		lostMu.Lock()
		defer lostMu.Unlock()
		if lostErr != nil {
			return fmt.Errorf("lost the trial lock: %w", lostErr)
		}
		return ctx.Err()
	}

	spec := &session.Spec{
		ID: rec.Session, ToolNS: o.ToolNS, Image: o.Image,
		Anchor: l.CreationTimestamp.Time, Skew: preflight.Skew(l.CreationTimestamp.Time, before, after),
		Window: o.Baseline + ResizeWait + AlignBudget + o.For, MaxRequest: o.MaxRequest,
		Extra: o.MaxRequest + 20*time.Second, Configs: p.Configs,
	}
	spec.Fill()
	// stop ends the probes and releases the lock; it never runs while
	// pods may still be resized.
	stop := func() {
		cancel()
		dctx, dcancel := context.WithTimeout(context.Background(), time.Minute)
		defer dcancel()
		if err := session.Delete(dctx, kc, o.ToolNS, spec.ID); err != nil {
			fmt.Fprintf(o.Log, "Warning: delete probe Jobs of session %s: %v\n", spec.ID, err)
		}
	}
	if err := session.Create(ctx, kc, spec); err != nil {
		stop()
		rcancel() // so a late renewal finds no Lease to fight over
		releaseLease(kc, o, leaseName)
		return err
	}
	fmt.Fprintf(o.Log, "Session %s started. If this machine dies, revert with: kubectl throttle cleanup --session %s --tool-namespace %s\n",
		spec.ID, spec.ID, o.ToolNS)

	var mu sync.Mutex
	headers := map[string]*wire.Header{}
	spec.OnNodeHeader = func(node string, h *wire.Header) {
		mu.Lock()
		headers[node] = h
		mu.Unlock()
	}
	var nodes map[string]*session.Node
	followDone := make(chan struct{})
	go func() {
		nodes = session.Follow(tctx, kc, spec)
		close(followDone)
	}()

	// Step 5: probe-side refusals once every header arrived or is due.
	start, _, _ := spec.Times()
	due := start.Add(-spec.Skew).Add(15 * time.Second)
	for {
		mu.Lock()
		got := len(headers)
		mu.Unlock()
		if got == len(p.Configs) || time.Now().After(due) || tctx.Err() != nil {
			break
		}
		time.Sleep(time.Second)
	}
	mu.Lock()
	why, leftOut := probeRefusals(headers, start, o.Container, &a)
	mu.Unlock()
	if why == "" && (len(a.resized) < 2 || len(a.control) < 2) {
		why = "an arm has fewer than 2 covered pods"
		if len(leftOut) > 0 {
			why += ": left out " + strings.Join(leftOut, ", ")
		}
		for _, node := range slices.Sorted(maps.Keys(p.Configs)) {
			if headers[node] == nil {
				why += fmt.Sprintf("; node %s: no probe header by the deadline", node)
			} else if e := headers[node].Error; e != "" {
				why += fmt.Sprintf("; node %s: %s", node, e)
			} else if headers[node].AttachWallNs > start.UnixNano() {
				why += fmt.Sprintf("; node %s: its probe attached after the counting start", node)
			}
		}
	}
	if why == "" && tctx.Err() != nil {
		why = lost().Error()
	}
	if why != "" {
		stop()
		<-followDone
		rcancel()
		releaseLease(kc, o, leaseName)
		return errors.New("trial aborted before any resize: " + why)
	}
	keepOnly(rec, a)

	// Step 6: resize at the block boundary after the baseline.
	resizeAt := start.Add(o.Baseline).Add(ResizeOffset).Add(-spec.Skew)
	if d := time.Until(resizeAt); d > 0 {
		select {
		case <-tctx.Done():
		case <-time.After(d):
		}
	}
	var resizeErr error
	if tctx.Err() == nil {
		resizeErr = resizeArm(tctx, kc, o, a.resized, limit)
	} else {
		resizeErr = lost()
	}
	if resizeErr != nil {
		stop()
		<-followDone
		return finish(kc, o, rec, leaseName, rcancel, false, fmt.Errorf("trial aborted: %w", resizeErr))
	}
	<-followDone
	if tctx.Err() != nil {
		// Interrupted or the lock was lost after the resize: the data is
		// cut short, so revert and report nothing.
		stop()
		return finish(kc, o, rec, leaseName, rcancel, false, fmt.Errorf("trial aborted: %w", lost()))
	}

	// Step 7: the estimate, while the Lease is still renewed.
	res := &Result{Session: spec.ID, Workload: o.Namespace + "/" + p.Owner.String(), Container: o.Container,
		Limit: limit.String(), WeightToo: guaranteed, Kept: o.Keep, LeftOut: leftOut}
	analyse(nodes, a, o, res)
	cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
	cur, err := c.Pods(cctx, p.Owner)
	ccancel()
	switch {
	case err != nil:
		res.Notes = append(res.Notes, "could not recount the pods: "+err.Error())
	case len(cur) != len(p.Pods):
		res.Stats.Inconclusive = true
		res.Stats.Reason = fmt.Sprintf("the replica count changed during the trial (%d → %d)", len(p.Pods), len(cur))
	default:
		if gone := replaced(a, cur); gone != "" {
			res.Stats.Inconclusive = true
			res.Stats.Reason = "an arm lost a pod: " + gone + " was replaced"
		}
	}
	stop()

	// Step 8: revert, or keep.
	if err := finish(kc, o, rec, leaseName, rcancel, o.Keep, nil); err != nil {
		_ = printResult(o, res)
		return err
	}
	return printResult(o, res)
}

// acquire takes the Lease. A stale Lease (its pods are all gone) is deleted
// first; a Lease whose pods still exist blocks the trial until cleanup.
func acquire(ctx context.Context, kc kubernetes.Interface, ns, name string, rec *lease.Record) (*coordv1.Lease, error) {
	l, err := lease.Acquire(ctx, kc, ns, name, rec)
	if !errors.Is(err, lease.ErrLocked) {
		return l, err
	}
	old, gerr := kc.CoordinationV1().Leases(ns).Get(ctx, name, metav1.GetOptions{})
	if gerr != nil {
		return nil, err
	}
	oldRec, derr := lease.Decode(old)
	if derr != nil {
		return nil, err
	}
	stale, serr := lease.Stale(ctx, kc, oldRec)
	if serr != nil || !stale {
		return nil, fmt.Errorf("%w: trial %s (renewed %v ago); if its CLI died, run kubectl throttle cleanup",
			lease.ErrLocked, oldRec.Session, lease.RenewedAgo(old).Round(time.Second))
	}
	if err := lease.Release(ctx, kc, ns, name); err != nil {
		return nil, err
	}
	return lease.Acquire(ctx, kc, ns, name, rec)
}

// keepOnly drops from the record the pods probeRefusals left out.
func keepOnly(rec *lease.Record, a arms) {
	in := map[types.UID]bool{}
	for _, p := range append(append([]corev1.Pod{}, a.resized...), a.control...) {
		in[p.UID] = true
	}
	var pods []lease.PodRecord
	for _, pr := range rec.Pods {
		if in[pr.UID] {
			pods = append(pods, pr)
		}
	}
	rec.Pods = pods
}

// finish reverts the resized pods (unless keep) and releases the Lease. A
// pod that could not be reverted keeps the Lease, the only revert record.
func finish(kc kubernetes.Interface, o Options, rec *lease.Record, leaseName string, stopRenew func(), keep bool, cause error) error {
	if keep {
		fmt.Fprintln(o.Log, "--keep: the resized pods keep the new limit until their next rollout.")
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if failed := revert(ctx, kc, rec, o.Log); len(failed) > 0 {
			msg := fmt.Errorf("could not revert %s; the trial Lease is kept: run kubectl throttle cleanup --session %s",
				strings.Join(failed, ", "), rec.Session)
			if cause != nil {
				return fmt.Errorf("%w; %w", cause, msg)
			}
			return msg
		}
	}
	stopRenew() // so a late renewal finds no Lease to fight over
	releaseLease(kc, o, leaseName)
	return cause
}

func releaseLease(kc kubernetes.Interface, o Options, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := lease.Release(ctx, kc, o.ToolNS, name); err != nil {
		fmt.Fprintf(o.Log, "Warning: release trial Lease %s: %v\n", name, err)
	}
}

// otherResizers refuses when a VPA targets the workload (unless --force),
// or a CPU HPA does and the trial must raise requests. It fails closed: an
// error other than "no such API" refuses the trial.
func otherResizers(ctx context.Context, c resolve.Clients, owner resolve.Owner, o Options) error {
	if c.Dynamic != nil {
		list, err := c.Dynamic.Resource(VPAGVR).Namespace(owner.Namespace).List(ctx, metav1.ListOptions{})
		switch {
		case err == nil:
			for _, v := range list.Items {
				ref, _, _ := unstructured.NestedString(v.Object, "spec", "targetRef", "name")
				kind, _, _ := unstructured.NestedString(v.Object, "spec", "targetRef", "kind")
				if ref == owner.Name && strings.EqualFold(kind, owner.Kind) && !o.Force {
					return fmt.Errorf("trial refused: VPA %s targets %s (pass --force)", v.GetName(), owner)
				}
			}
		case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
			// No VPA in this cluster.
		default:
			return fmt.Errorf("trial refused: could not check for a VPA: %w", err)
		}
	}
	hpas, err := c.Kube.AutoscalingV2().HorizontalPodAutoscalers(owner.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("trial refused: could not check for an HPA: %w", err)
	}
	for _, h := range hpas.Items {
		if h.Spec.ScaleTargetRef.Name != owner.Name || !strings.EqualFold(h.Spec.ScaleTargetRef.Kind, owner.Kind) {
			continue
		}
		for _, m := range h.Spec.Metrics {
			cpu := (m.Type == autoscalingv2.ResourceMetricSourceType && m.Resource != nil && m.Resource.Name == corev1.ResourceCPU) ||
				(m.Type == autoscalingv2.ContainerResourceMetricSourceType && m.ContainerResource != nil && m.ContainerResource.Name == corev1.ResourceCPU)
			if cpu && owner.Template != nil && guaranteedTemplate(owner.Template) {
				return fmt.Errorf("trial refused: HPA %s scales on CPU and Guaranteed pods need their requests raised", h.Name)
			}
		}
	}
	return nil
}

func guaranteedTemplate(t *corev1.PodTemplateSpec) bool {
	for _, c := range t.Spec.Containers {
		l, lok := c.Resources.Limits[corev1.ResourceCPU]
		r, rok := c.Resources.Requests[corev1.ResourceCPU]
		if !lok || (rok && r.Cmp(l) != 0) {
			return false
		}
	}
	return true
}

// quotaRoom pre-checks LimitRange max and ResourceQuota headroom; it fails
// closed. Only Guaranteed pods raise their request, so only they count
// against requests.cpu.
func quotaRoom(ctx context.Context, kc kubernetes.Interface, p *plan.Plan, o Options, limit resource.Quantity) error {
	lrs, err := kc.CoreV1().LimitRanges(o.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("trial refused: could not read LimitRanges: %w", err)
	}
	for _, lr := range lrs.Items {
		for _, l := range lr.Spec.Limits {
			if mx, ok := l.Max[corev1.ResourceCPU]; ok && l.Type == corev1.LimitTypeContainer && limit.Cmp(mx) > 0 {
				return fmt.Errorf("trial refused: LimitRange %s caps container CPU at %s", lr.Name, mx.String())
			}
		}
	}
	var extraLimits, extraRequests int64
	for i := range p.Pods {
		ct := trialcheck.Container(&p.Pods[i], o.Container)
		if ct == nil {
			continue
		}
		extraLimits += max(limit.MilliValue()-resolve.CPULimitMilli(ct), 0)
		if resolve.Guaranteed(&p.Pods[i]) {
			extraRequests += max(limit.MilliValue()-resolve.CPURequestMilli(ct), 0)
		}
	}
	// About half the pods are resized; take the upper half to be safe.
	half := func(v int64) int64 { return (v + 1) / 2 }
	need := map[corev1.ResourceName]int64{"limits.cpu": half(extraLimits), "requests.cpu": half(extraRequests)}
	qs, err := kc.CoreV1().ResourceQuotas(o.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("trial refused: could not read ResourceQuotas: %w", err)
	}
	for _, q := range qs.Items {
		for name, extra := range need {
			hard, ok := q.Status.Hard[name]
			if !ok || extra == 0 {
				continue
			}
			used := q.Status.Used[name]
			if hard.MilliValue()-used.MilliValue() < extra {
				return fmt.Errorf("trial refused: ResourceQuota %s has %dm of %s left, the trial needs %dm",
					q.Name, hard.MilliValue()-used.MilliValue(), name, extra)
			}
		}
	}
	return nil
}

// probeRefusals applies the refusals that need probe data. Pods on a node
// whose probe failed or attached late, and pods the probe did not find, are
// dropped (not redrawn).
func probeRefusals(headers map[string]*wire.Header, countStart time.Time, ctr string, a *arms) (string, []string) {
	covered := map[string]bool{}
	found := map[string]bool{}
	for node, h := range headers {
		if h.Error != "" || h.AttachWallNs > countStart.UnixNano() {
			continue
		}
		covered[node] = true
		for _, t := range h.Targets {
			if t.Container != ctr {
				continue
			}
			if t.Found && !t.Quota {
				return fmt.Sprintf("pod %s has no real quota (cpu.max is max)", t.Pod), nil
			}
			if t.Exclusive {
				return fmt.Sprintf("pod %s has exclusive CPUs (static CPU manager)", t.Pod), nil
			}
			if t.Found {
				found[t.Pod] = true
			}
		}
	}
	var left []string
	keep := func(pods []corev1.Pod) []corev1.Pod {
		var out []corev1.Pod
		for _, pod := range pods {
			switch {
			case !covered[pod.Spec.NodeName]:
				left = append(left, pod.Name+" (node "+pod.Spec.NodeName+" not covered)")
			case !found[pod.Name]:
				left = append(left, pod.Name+" (the probe did not find its cgroup)")
			default:
				out = append(out, pod)
			}
		}
		return out
	}
	a.resized = keep(a.resized)
	a.control = keep(a.control)
	return "", left
}

type resizePatch struct {
	Spec struct {
		Containers []resizeContainer `json:"containers"`
	} `json:"spec"`
}

type resizeContainer struct {
	Name      string                      `json:"name"`
	Resources corev1.ResourceRequirements `json:"resources"`
}

func patchFor(container string, limit resource.Quantity, request *resource.Quantity) ([]byte, error) {
	var p resizePatch
	rc := resizeContainer{Name: container}
	rc.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: limit}
	if request != nil {
		rc.Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: *request}
	}
	p.Spec.Containers = []resizeContainer{rc}
	return json.Marshal(p)
}

// resizeArm resizes the arm and waits for every container's status to show
// the new limit; Infeasible aborts at once, anything else after ResizeWait.
func resizeArm(ctx context.Context, kc kubernetes.Interface, o Options, pods []corev1.Pod, limit resource.Quantity) error {
	for _, pod := range pods {
		var req *resource.Quantity
		if resolve.Guaranteed(&pod) {
			q := limit
			req = &q // a resize cannot change QoS class: raise the request too
		}
		body, err := patchFor(o.Container, limit, req)
		if err != nil {
			return err
		}
		if _, err := kc.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, types.StrategicMergePatchType, body,
			metav1.PatchOptions{}, "resize"); err != nil {
			return fmt.Errorf("resize %s: %w", pod.Name, err)
		}
	}
	deadline := time.Now().Add(ResizeWait)
	for {
		done := 0
		for _, pod := range pods {
			cur, err := kc.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("pod %s: %w", pod.Name, err)
			}
			if cur.UID != pod.UID {
				return fmt.Errorf("pod %s was replaced during the resize", pod.Name)
			}
			for _, c := range cur.Status.Conditions {
				if c.Type == corev1.PodResizePending && c.Reason == corev1.PodReasonInfeasible {
					return fmt.Errorf("resize of %s is Infeasible: %s", pod.Name, c.Message)
				}
			}
			for _, cs := range cur.Status.ContainerStatuses {
				if cs.Name == o.Container && cs.Resources != nil {
					if q, ok := cs.Resources.Limits[corev1.ResourceCPU]; ok && q.Cmp(limit) == 0 {
						done++
					}
				}
			}
		}
		if done == len(pods) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("resize not applied after %v (Deferred or in progress)", ResizeWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// revert patches every resized pod back to its recorded values and returns
// the pods it could not revert.
func revert(ctx context.Context, kc kubernetes.Interface, rec *lease.Record, log io.Writer) []string {
	var failed []string
	for _, pr := range rec.Pods {
		if !pr.Resized {
			continue
		}
		if err := RevertPod(ctx, kc, rec.Namespace, pr); err != nil {
			fmt.Fprintf(log, "Warning: revert %s: %v\n", pr.Name, err)
			failed = append(failed, pr.Name)
		}
	}
	return failed
}

// RevertPod restores one pod's recorded CPU limit (and request). A pod that
// is gone or was replaced needs nothing: its template's values apply. Any
// other error is returned, so the caller keeps the revert record.
func RevertPod(ctx context.Context, kc kubernetes.Interface, ns string, pr lease.PodRecord) error {
	cur, err := kc.CoreV1().Pods(ns).Get(ctx, pr.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if cur.UID != pr.UID {
		return nil
	}
	lim, err := resource.ParseQuantity(pr.OrigLimit)
	if err != nil {
		return err
	}
	var req *resource.Quantity
	if pr.Guaranteed && pr.OrigRequest != "" {
		q, err := resource.ParseQuantity(pr.OrigRequest)
		if err != nil {
			return err
		}
		req = &q
	}
	body, err := patchFor(pr.Container, lim, req)
	if err != nil {
		return err
	}
	_, err = kc.CoreV1().Pods(ns).Patch(ctx, pr.Name, types.StrategicMergePatchType, body, metav1.PatchOptions{}, "resize")
	return err
}

func printPlan(o Options, p *plan.Plan, a arms, rec *lease.Record, limit resource.Quantity) {
	names := func(ps []corev1.Pod) string {
		var n []string
		for _, x := range ps {
			n = append(n, x.Name)
		}
		return strings.Join(n, ", ")
	}
	sec := ui.Section{Title: "kubectl-throttle trial plan"}
	kv := [][2]string{
		{"Workload", fmt.Sprintf("%s/%s", o.Namespace, p.Owner)},
		{"Container", o.Container},
		{"Seed", fmt.Sprint(o.Seed)},
		{"Resized arm", names(a.resized) + " (CPU limit → " + limit.String() + ")"},
		{"Control arm", names(a.control) + " (unchanged)"},
	}
	kv = append(kv, [2]string{"Timeline", fmt.Sprintf("baseline %v, then up to %v for the resize, then %v measured", o.Baseline, ResizeWait+AlignBudget, o.For)})
	if o.Keep {
		kv = append(kv, [2]string{"Afterwards", "--keep: the resized pods keep the new limit"})
	} else {
		kv = append(kv, [2]string{"Afterwards", "the resized pods are reverted at the end, and on any abort"})
	}
	sec.KV(kv...)
	var rows [][]string
	guaranteed := false
	for _, pr := range rec.Pods {
		if pr.Resized {
			req := "unchanged"
			if pr.Guaranteed {
				req, guaranteed = fmt.Sprintf("%s → %s", pr.OrigRequest, limit.String()), true
			}
			rows = append(rows, []string{pr.Name, fmt.Sprintf("%s → %s", pr.OrigLimit, limit.String()), req})
		}
	}
	if len(rows) > 0 {
		sec.Blank()
		sec.Table([]string{"RESIZED POD", "CPU LIMIT", "CPU REQUEST"}, rows)
		if guaranteed {
			sec.Add("Guaranteed pods change limit and request together, so the trial measures cpu.weight too.")
		}
	}
	ui.Print(o.Log, sec)
}

func confirm(in io.Reader, out io.Writer) bool {
	fmt.Fprint(out, "Proceed? [y/N] ")
	s, _ := bufio.NewReader(in).ReadString('\n')
	s = strings.ToLower(strings.TrimSpace(s))
	return s == "y" || s == "yes"
}

// blockData collects per-pod block histograms of the chosen container.
type blockData map[string]map[int64]*hist.H // pod → block → hist

// analyse computes the difference-in-differences from the delta blocks. A
// block is a gap (nil) when its line never arrived or it was flagged; an arm
// pod whose node is not covered makes the trial inconclusive.
func analyse(nodes map[string]*session.Node, a arms, o Options, res *Result) {
	res.NotCovered = map[string]string{}
	data := blockData{}
	bad := map[string]map[int64]bool{}
	seen := map[string]map[int64]bool{}
	firstMark, lastMark := int64(-1), int64(-1)
	restarted := map[string]bool{}
	gaps := map[string]int64{}  // requests left out at hook gaps, per pod
	reqs := map[string]int64{}  // requests measured, per pod, every port
	marked := map[string]bool{} // resized pods whose cpu.max change a probe saw
	resized := map[string]bool{}
	for _, p := range a.resized {
		resized[p.Name] = true
	}
	include := func(k wire.Key) bool {
		return k.Container == o.Container && !k.TLSFirst && (o.Port == 0 || k.Port == o.Port)
	}
	add := func(pod string, block int64, f func(h *hist.H)) {
		m := data[pod]
		if m == nil {
			m = map[int64]*hist.H{}
			data[pod] = m
		}
		h := m[block]
		if h == nil {
			h = &hist.H{}
			m[block] = h
		}
		f(h)
	}
	for name, n := range nodes {
		if !n.Covered() {
			res.NotCovered[name] = n.Reason()
			continue
		}
		b := map[int64]bool{}
		got := map[int64]bool{}
		for _, d := range n.Deltas {
			if d.Block >= 0 {
				got[d.Block] = true
			}
			for _, kh := range d.Hists {
				if include(kh.Key) {
					add(kh.Pod, d.Block, func(h *hist.H) { h.FromSparse(kh.Buckets) })
				}
			}
			for _, c := range d.Corrections {
				if include(c.Key) {
					add(c.Pod, c.Block, func(h *hist.H) { h.AddBucket(c.Bucket, c.Count, c.ExpNs) })
				}
			}
			for _, f := range d.Flags {
				b[f.Block] = true
			}
			for _, m := range d.Marks {
				if m.Container == o.Container && resized[m.Pod] {
					marked[m.Pod] = true
					if firstMark < 0 || m.Block < firstMark {
						firstMark = m.Block
					}
					lastMark = max(lastMark, m.Block)
				}
			}
		}
		if f := n.Final(); f != nil {
			for _, fl := range f.Flags {
				b[fl.Block] = true
			}
			for _, cv := range f.Coverage {
				if cv.Restarted && cv.Container == o.Container {
					restarted[cv.Pod] = true
				}
				if cv.Container == o.Container {
					gaps[cv.Pod] += cv.HookGaps
					reqs[cv.Pod] += cv.Requests
				}
			}
		}
		bad[name] = b
		seen[name] = got
	}
	if len(res.NotCovered) == 0 {
		res.NotCovered = nil
	}
	for _, p := range a.resized {
		res.Resized = append(res.Resized, p.Name)
	}
	for _, p := range a.control {
		res.Control = append(res.Control, p.Name)
	}
	if firstMark < 0 {
		res.Stats = stats.Result{Inconclusive: true, Reason: "no probe saw the resize in cpu.max", Seed: o.Seed}
		return
	}
	baseBlocks := int64(o.Baseline / BlockLen)
	trialBlocks := int64(o.For / BlockLen)
	// A mark is the block of the cpu.max read that first saw the change; the
	// change itself can be up to one block earlier, so the last baseline
	// block is one more before that.
	baseEnd := firstMark - 2
	baseStart := max(int64(0), baseEnd-baseBlocks+1)
	trialStart := lastMark + 1 + SettleBlocks
	res.TrialLength = (time.Duration(trialBlocks) * BlockLen).String()
	lostPod := false
	podsOf := func(list []corev1.Pod) []stats.Pod {
		var out []stats.Pod
		for _, p := range list {
			if _, ok := seen[p.Spec.NodeName]; !ok {
				res.LeftOut = append(res.LeftOut, p.Name+" (its node's data was lost)")
				lostPod = true
				continue
			}
			if restarted[p.Name] {
				res.LeftOut = append(res.LeftOut, p.Name+" (its container restarted)")
				lostPod = true
				continue
			}
			m := data[p.Name]
			sp := stats.Pod{Name: p.Name}
			for blk := baseStart; blk <= baseEnd; blk++ {
				sp.Baseline = append(sp.Baseline, pick(m, seen[p.Spec.NodeName], bad[p.Spec.NodeName], blk))
			}
			for blk := trialStart; blk < trialStart+trialBlocks; blk++ {
				sp.Trial = append(sp.Trial, pick(m, seen[p.Spec.NodeName], bad[p.Spec.NodeName], blk))
			}
			out = append(out, sp)
		}
		return out
	}
	rp, cp := podsOf(a.resized), podsOf(a.control)
	res.Stats = stats.DiD(rp, cp, stats.Options{Seed: o.Seed})
	if lostPod {
		res.Stats.Inconclusive = true
		res.Stats.Reason = "an arm lost a pod"
	}
	for _, p := range a.resized {
		if _, ok := seen[p.Spec.NodeName]; ok && !restarted[p.Name] && !marked[p.Name] && !res.Stats.Inconclusive {
			// Without its mark, the trial window may start before this pod
			// was resized.
			res.Stats.Inconclusive = true
			res.Stats.Reason = "no probe saw the resize of " + p.Name + " in cpu.max"
		}
	}
	res.ResizedShare = trialShare(rp)
	res.ControlShare = trialShare(cp)
	gapCheck(res, a, gaps, reqs)
	shiftCheck(res, rp, cp)
}

// MaxControlShift is how far the control arm's share of the traffic may
// move after the resize before the trial says traffic moved between the arms.
const MaxControlShift = 0.10

// shiftCheck notes when the control arm's share of the traffic moved after
// the resize. Nothing changed on the control pods, so a load balancer that
// sends more to faster pods moved traffic from them to the resized arm: both
// arms' latency then changes, and the effect is pulled toward 0. Each rate is
// per counted pod-block (gap blocks are nil and left out), and the share is
// of both arms together, so a change in the total load cancels.
func shiftCheck(res *Result, resized, control []stats.Pod) {
	rate := func(pods []stats.Pod, trial bool) float64 {
		var n, blocks int64
		for _, p := range pods {
			hs := p.Baseline
			if trial {
				hs = p.Trial
			}
			for _, h := range hs {
				if h != nil {
					n += h.Total()
					blocks++
				}
			}
		}
		if blocks == 0 {
			return 0
		}
		return float64(n) / float64(blocks)
	}
	rb, rt, cb, ct := rate(resized, false), rate(resized, true), rate(control, false), rate(control, true)
	if rb+cb == 0 || rt+ct == 0 || cb == 0 {
		return
	}
	cs := (ct / (rt + ct)) / (cb / (rb + cb))
	if math.Abs(cs-1) <= MaxControlShift {
		return
	}
	res.Notes = append(res.Notes, fmt.Sprintf("the control arm's share of the traffic changed ×%.2f after the resize: "+
		"traffic moved between the arms (a load balancer favouring faster pods?), which pulls the measured effect toward 0", cs))
}

// MaxGapShare is the share of an arm's requests that may be left out at hook
// gaps before the trial is inconclusive. Skipped hook runs come with busy
// CPUs, so the left-out requests lean toward the slow ones: a difference
// between the arms in what was left out would bias the comparison.
const MaxGapShare = 0.01

// Gaps are counted per container over the whole session, so they are
// compared with the container's requests over the same span, every port.
func gapCheck(res *Result, a arms, gaps, reqs map[string]int64) {
	sum := func(list []corev1.Pod, m map[string]int64) (n int64) {
		for _, p := range list {
			n += m[p.Name]
		}
		return n
	}
	rg, cg := sum(a.resized, gaps), sum(a.control, gaps)
	if rg == 0 && cg == 0 {
		return
	}
	rShare := float64(rg) / float64(max(1, sum(a.resized, reqs)+rg))
	cShare := float64(cg) / float64(max(1, sum(a.control, reqs)+cg))
	res.Notes = append(res.Notes, fmt.Sprintf("requests left out at hook gaps (skipped BPF hook runs): resized arm %d (%.2f%%), control arm %d (%.2f%%)",
		rg, 100*rShare, cg, 100*cShare))
	if max(rShare, cShare) > MaxGapShare && !res.Stats.Inconclusive {
		res.Stats.Inconclusive = true
		res.Stats.Reason = fmt.Sprintf("more than %.0f%% of an arm's requests were left out at hook gaps", 100*MaxGapShare)
	}
}

// pick returns a pod's block: nil (a gap) when the block's line never
// arrived or the block was flagged, empty when it arrived without requests.
func pick(m map[int64]*hist.H, seen, bad map[int64]bool, blk int64) *hist.H {
	if !seen[blk] || bad[blk] {
		return nil
	}
	if h, ok := m[blk]; ok {
		h.Clamp()
		return h
	}
	return &hist.H{}
}

func trialShare(pods []stats.Pod) float64 {
	var all hist.H
	for _, p := range pods {
		for _, h := range p.Trial {
			if h != nil {
				all.Add(h)
			}
		}
	}
	return all.Share(0.99)
}

func printResult(o Options, r *Result) error {
	if o.Output == "json" {
		enc := json.NewEncoder(o.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	s := r.Stats
	head := ui.Section{Title: "kubectl-throttle trial " + r.Session}
	head.KV([2]string{"Workload", r.Workload}, [2]string{"Container", r.Container},
		[2]string{"New CPU limit", r.Limit}, [2]string{"Measured", r.TrialLength}, [2]string{"Seed", fmt.Sprint(s.Seed)},
		[2]string{"Resized", strings.Join(r.Resized, ", ")}, [2]string{"Control", strings.Join(r.Control, ", ")})
	res := ui.Section{Title: "Result"}
	var verdict string
	switch {
	case s.Inconclusive:
		verdict = "? inconclusive: " + s.Reason
	case s.HighNs < 0:
		verdict = "▼ the higher limit lowered p99: the limit was hurting the tail"
	default:
		verdict = "= the higher limit did not lower p99"
	}
	res.KV([2]string{"Verdict", verdict},
		[2]string{"p99 change", fmt.Sprintf("%+.1fms (difference-in-differences)", s.DiDNs/1e6)},
		[2]string{"95% interval", fmt.Sprintf("[%+.1fms, %+.1fms]", s.LowNs/1e6, s.HighNs/1e6)},
		[2]string{"Throttled p99", fmt.Sprintf("resized %.1f%%, control %.1f%% (during the trial)", r.ResizedShare*100, r.ControlShare*100)})
	out := []ui.Section{head, res}
	notes := ui.Section{Title: "Notes"}
	if s.FewPods {
		notes.Add("! Few pods per arm: read the interval with care.")
	}
	if r.WeightToo {
		notes.Add("· Guaranteed pods: the resized arm measured the limit and cpu.weight together.")
	}
	for _, n := range slices.Sorted(maps.Keys(r.NotCovered)) {
		notes.Add("! Node %s not covered: %s", n, r.NotCovered[n])
	}
	for _, n := range r.Notes {
		notes.Add("! %s", n)
	}
	if r.Kept {
		notes.Add("· Kept: write it durably with kubectl throttle patch.")
	}
	if !notes.Empty() {
		out = append(out, notes)
	}
	ui.Print(o.Out, out...)
	return nil
}

// replaced returns an arm pod that is gone or now has another UID.
func replaced(a arms, cur []corev1.Pod) string {
	uid := map[string]types.UID{}
	for _, p := range cur {
		uid[p.Name] = p.UID
	}
	for _, p := range append(append([]corev1.Pod{}, a.resized...), a.control...) {
		if uid[p.Name] != p.UID {
			return p.Name
		}
	}
	return ""
}
