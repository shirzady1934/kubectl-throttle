// SPDX-License-Identifier: GPL-3.0-or-later

// Package trialcheck holds the trial refusals that observe also uses, so it
// prints a trial command only when trial would accept it.
package trialcheck

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/shirzady1934/kubectl-throttle/internal/lease"
	"github.com/shirzady1934/kubectl-throttle/internal/plan"
	"github.com/shirzady1934/kubectl-throttle/internal/resolve"
)

// MinPods is two pods per arm.
const MinPods = 4

// StaticRefusal returns why trial would refuse, from the plan alone, or "".
// Every pod's limit is checked: raise-only must hold for all of them.
func StaticRefusal(p *plan.Plan, container string, limitMilli int64) string {
	if p.PodLimit {
		return "a pod has a pod-level CPU limit"
	}
	ready := 0
	for i := range p.Pods {
		if resolve.Ready(&p.Pods[i]) {
			ready++
		}
	}
	if ready < MinPods {
		return fmt.Sprintf("trial needs ≥ %d ready pods (2 per arm), %s has %d", MinPods, p.Owner, ready)
	}
	for i := range p.Pods {
		c := Container(&p.Pods[i], container)
		if c == nil {
			return fmt.Sprintf("pod %s has no container %s", p.Pods[i].Name, container)
		}
		if cur := resolve.CPULimitMilli(c); cur == 0 || limitMilli <= cur {
			return fmt.Sprintf("--limit %dm is not above the current limit %dm of %s/%s", limitMilli, cur, p.Pods[i].Name, container)
		}
	}
	for i := range p.Pods {
		if RestartsOnResize(Container(&p.Pods[i], container)) {
			// A restarted container gets a new cgroup the probe doesn't
			// follow, so the trial could not see its own resize.
			return fmt.Sprintf("container %s restarts on a CPU resize (resizePolicy RestartContainer)", container)
		}
	}
	return ""
}

// Container returns the named container of a pod.
func Container(p *corev1.Pod, name string) *corev1.Container {
	for i := range p.Spec.Containers {
		if p.Spec.Containers[i].Name == name {
			return &p.Spec.Containers[i]
		}
	}
	return nil
}

// RestartsOnResize reports a CPU resizePolicy of RestartContainer.
func RestartsOnResize(c *corev1.Container) bool {
	for _, rp := range c.ResizePolicy {
		if rp.ResourceName == corev1.ResourceCPU && rp.RestartPolicy == corev1.RestartContainer {
			return true
		}
	}
	return false
}

// LiveTrialWarning warns that a trial Lease is on the workload.
func LiveTrialWarning(ctx context.Context, kc kubernetes.Interface, toolNS string, o resolve.Owner) string {
	name := lease.Name(o.Namespace, o.Kind, o.Name, o.UID)
	ls, err := lease.List(ctx, kc, toolNS)
	if err != nil {
		return ""
	}
	for _, l := range ls {
		if l.Name == name {
			return fmt.Sprintf("trial Lease %s is on this workload (renewed %v ago, unverified): its arms will be mixed",
				l.Name, lease.RenewedAgo(&l).Round(1e9))
		}
	}
	return ""
}

// Unreverted lists every trial Lease, for the line each run prints first.
func Unreverted(ctx context.Context, kc kubernetes.Interface, toolNS string) []string {
	ls, err := lease.List(ctx, kc, toolNS)
	if err != nil {
		return nil
	}
	var out []string
	for i := range ls {
		rec, err := lease.Decode(&ls[i])
		if err != nil {
			continue
		}
		out = append(out, fmt.Sprintf("trial %s on %s/%s (renewed %v ago, unverified); revert with: kubectl throttle cleanup --session %s",
			rec.Session, rec.Namespace, rec.Name, lease.RenewedAgo(&ls[i]).Round(1e9), rec.Session))
	}
	return out
}
