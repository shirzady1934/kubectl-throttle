// SPDX-License-Identifier: GPL-3.0-or-later

// Package plan turns a workload into per-node probe configurations.
package plan

import (
	"context"
	"errors"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/shirzady1934/kubectl-throttle/internal/probeenv"
	"github.com/shirzady1934/kubectl-throttle/internal/resolve"
	"github.com/shirzady1934/kubectl-throttle/internal/suggest"
)

// ErrNoLimit means no target container has a CPU limit.
var ErrNoLimit = errors.New("no container has a CPU limit: no limit, so no throttling")

// Plan is the resolved workload.
type Plan struct {
	Owner      resolve.Owner
	Pods       []corev1.Pod
	Configs    map[string]*probeenv.Config // by node
	Skipped    []resolve.Skipped
	PodLimit   bool             // a pod has a pod-level CPU limit: exposure only
	LimitMilli map[string]int64 // largest current limit per container
	Containers []string
	Warnings   []string
}

// Build resolves the workload and prepares one config per node.
func Build(ctx context.Context, c resolve.Clients, ns, ref string, opt resolve.Options) (*Plan, error) {
	owner, err := c.Owner(ctx, ns, ref)
	if err != nil {
		return nil, err
	}
	pods, err := c.Pods(ctx, owner)
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		return nil, fmt.Errorf("%s has no running pods", owner)
	}
	p := &Plan{Owner: owner, Pods: pods, Configs: map[string]*probeenv.Config{}, LimitMilli: map[string]int64{}}
	byNode := map[string][]probeenv.Pod{}
	sidecar := map[string]bool{}
	seen := map[string]bool{}
	for i := range pods {
		pod := &pods[i]
		if _, ok := resolve.PodCPULimit(&pod.Spec); ok {
			p.PodLimit = true
		}
		t, skipped, err := resolve.Targets(pod, opt)
		if err != nil {
			return nil, err
		}
		if len(t.Containers) == 0 {
			continue
		}
		for _, s := range skipped {
			key := fmt.Sprintf("%s:%d", s.Container, s.Port)
			if !seen[key] {
				seen[key] = true
				p.Skipped = append(p.Skipped, s)
			}
		}
		for _, ct := range pod.Spec.Containers {
			if m := resolve.CPULimitMilli(&ct); m > p.LimitMilli[ct.Name] {
				p.LimitMilli[ct.Name] = m
			}
			if w := runtimeWarning(&ct); w != "" && !seen["rt:"+ct.Name] {
				seen["rt:"+ct.Name] = true
				p.Warnings = append(p.Warnings, w)
			}
		}
		byNode[pod.Spec.NodeName] = append(byNode[pod.Spec.NodeName], t)
		sidecar[pod.Spec.NodeName] = sidecar[pod.Spec.NodeName] || resolve.HasSidecar(pod)
	}
	if len(byNode) == 0 {
		return nil, fmt.Errorf("%s: %w", owner, ErrNoLimit)
	}
	names := map[string]bool{}
	for node, pods := range byNode {
		n, err := c.Kube.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("node %s: %w", node, err)
		}
		nodeMilli := n.Status.Capacity.Cpu().MilliValue()
		for pi := range pods {
			for ci := range pods[pi].Containers {
				ct := &pods[pi].Containers[ci]
				names[ct.Name] = true
				if lim := p.LimitMilli[ct.Name]; lim > 0 && !p.PodLimit {
					ct.GridMilli = suggest.Grid(lim, nodeMilli)
				}
			}
		}
		p.Configs[node] = &probeenv.Config{
			Node: node, NodeAddrs: resolve.NodeAddrs(n, sidecar[node]), Pods: pods,
			Workload: ns + "/" + owner.String(), PodLimit: p.PodLimit,
		}
	}
	for n := range names {
		p.Containers = append(p.Containers, n)
	}
	sort.Strings(p.Containers)
	return p, nil
}

// Nodes returns the nodes in order.
func (p *Plan) Nodes() []string {
	out := make([]string, 0, len(p.Configs))
	for n := range p.Configs {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// runtimeWarning flags runtimes that size their thread pools from the limit
// at startup: they won't use a limit raised in place, so a trial may
// understate the gain. Go 1.25+ re-reads the limit.
func runtimeWarning(c *corev1.Container) string {
	for _, e := range c.Env {
		switch e.Name {
		case "GOMAXPROCS":
			return fmt.Sprintf("container %s sets GOMAXPROCS: a limit raised in place won't add Go threads, so a trial may understate the gain", c.Name)
		case "JAVA_TOOL_OPTIONS", "JAVA_OPTS", "JDK_JAVA_OPTIONS":
			return fmt.Sprintf("container %s looks like a JVM: thread pools sized at startup won't use a limit raised in place, so a trial may understate the gain", c.Name)
		}
	}
	return ""
}
