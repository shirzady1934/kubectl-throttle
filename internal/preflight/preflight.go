// SPDX-License-Identifier: GPL-3.0-or-later

// Package preflight checks, before anything is created, that a command can
// run: RBAC, the dedicated tool namespace, admission (by a server-side dry
// run of the probe pod), versions.
package preflight

import (
	"context"
	"fmt"
	"strings"
	"time"

	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/kubernetes"

	"github.com/shirzady1934/kubectl-throttle/internal/jobspec"
)

// Access is one verb the command needs.
type Access struct {
	Namespace   string
	Verb        string
	Group       string
	Resource    string
	Subresource string
}

func (a Access) String() string {
	r := a.Resource
	if a.Subresource != "" {
		r += "/" + a.Subresource
	}
	if a.Group != "" {
		r += "." + a.Group
	}
	if a.Namespace != "" {
		return fmt.Sprintf("%s %s in %s", a.Verb, r, a.Namespace)
	}
	return a.Verb + " " + r
}

// ObserveAccess lists what observe needs.
func ObserveAccess(targetNS, toolNS string) []Access {
	return []Access{
		{"", "get", "", "nodes", ""},
		{targetNS, "list", "", "pods", ""},
		{toolNS, "create", "", "pods", ""},
		{toolNS, "list", "", "pods", ""},
		{toolNS, "get", "", "pods", "log"},
		{toolNS, "create", "batch", "jobs", ""},
		{toolNS, "delete", "batch", "jobs", ""},
		{toolNS, "list", "", "events", ""},
		{toolNS, "list", "batch", "jobs", ""},
		{toolNS, "list", "coordination.k8s.io", "leases", ""},
	}
}

// TrialAccess adds what trial needs.
func TrialAccess(targetNS, toolNS string) []Access {
	return append(ObserveAccess(targetNS, toolNS),
		Access{targetNS, "patch", "", "pods", "resize"},
		Access{targetNS, "list", "", "limitranges", ""},
		Access{targetNS, "list", "", "resourcequotas", ""},
		Access{targetNS, "list", "autoscaling", "horizontalpodautoscalers", ""},
		Access{toolNS, "create", "coordination.k8s.io", "leases", ""},
		Access{toolNS, "update", "coordination.k8s.io", "leases", ""},
		Access{toolNS, "delete", "coordination.k8s.io", "leases", ""},
	)
}

// CheckAccess runs a SelfSubjectAccessReview for each entry.
func CheckAccess(ctx context.Context, kc kubernetes.Interface, list []Access) error {
	var missing []string
	for _, a := range list {
		r := &authv1.SelfSubjectAccessReview{Spec: authv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authv1.ResourceAttributes{
				Namespace: a.Namespace, Verb: a.Verb, Group: a.Group, Resource: a.Resource, Subresource: a.Subresource,
			},
		}}
		res, err := kc.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, r, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("access review: %w", err)
		}
		if !res.Status.Allowed {
			missing = append(missing, a.String())
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing permissions (see docs/rbac.md): %s", strings.Join(missing, "; "))
	}
	return nil
}

// ToolNamespace checks the tool namespace exists and holds only this
// tool's pods; it returns warnings, such as a LimitRange that would add a
// CPU limit to the probe.
func ToolNamespace(ctx context.Context, kc kubernetes.Interface, ns string) ([]string, error) {
	if _, err := kc.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); err != nil {
		return nil, fmt.Errorf("tool namespace %s: %w (create it with deploy/install.yaml; the tool never creates it)", ns, err)
	}
	pods, err := kc.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, p := range pods.Items {
		if p.Labels[jobspec.AppLabel] != jobspec.AppName {
			return nil, fmt.Errorf("tool namespace %s holds pod %s that isn't this tool's: it must be dedicated", ns, p.Name)
		}
	}
	var warn []string
	lrs, err := kc.CoreV1().LimitRanges(ns).List(ctx, metav1.ListOptions{})
	if err == nil {
		for _, lr := range lrs.Items {
			for _, l := range lr.Spec.Limits {
				if l.Type == corev1.LimitTypeContainer {
					if _, ok := l.Default[corev1.ResourceCPU]; ok {
						warn = append(warn, fmt.Sprintf("LimitRange %s adds a CPU limit to the probe; it may be throttled itself", lr.Name))
					}
				}
			}
		}
	}
	return warn, nil
}

// DryRun creates the probe pod with dryRun=All, which runs Pod Security,
// the tool's admission policy, LimitRange and webhooks. It returns the API
// server's creationTimestamp, used as the time anchor, and warnings when a
// webhook mutated the pod in a way that matters (an image rewrite, a CPU
// limit, another container).
func DryRun(ctx context.Context, kc kubernetes.Interface, pod *corev1.Pod) (time.Time, []string, error) {
	before := time.Now()
	out, err := kc.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	if err != nil {
		return time.Time{}, nil, fmt.Errorf("the probe pod was rejected (Pod Security, the tool's admission policy or a webhook): %w", err)
	}
	var warn []string
	if len(out.Spec.Containers) != len(pod.Spec.Containers) || len(out.Spec.InitContainers) > 0 {
		warn = append(warn, "a webhook added containers to the probe pod")
	} else {
		c := out.Spec.Containers[0]
		if c.Image != pod.Spec.Containers[0].Image {
			warn = append(warn, fmt.Sprintf("a webhook rewrote the probe image to %s", c.Image))
		}
		if _, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
			warn = append(warn, "a webhook or LimitRange adds a CPU limit to the probe; it may be throttled itself")
		}
	}
	if out.CreationTimestamp.IsZero() {
		return before.Add(time.Since(before) / 2), warn, nil
	}
	return out.CreationTimestamp.Time, warn, nil
}

// Skew returns server − laptop for a timestamp taken around now. The server
// time has one-second precision.
func Skew(server time.Time, before, after time.Time) time.Duration {
	mid := before.Add(after.Sub(before) / 2)
	return server.Sub(mid.Truncate(time.Second))
}

// MinTrialVersion is in-place pod resize GA.
var MinTrialVersion = version.MustParseGeneric("1.35.0")

// TrialVersions checks the API server and the target nodes' kubelets.
func TrialVersions(ctx context.Context, kc kubernetes.Interface, nodes []string) error {
	sv, err := kc.Discovery().ServerVersion()
	if err != nil {
		return err
	}
	v, err := version.ParseGeneric(sv.GitVersion)
	if err != nil {
		return err
	}
	if v.LessThan(MinTrialVersion) {
		return fmt.Errorf("API server %s: trial needs Kubernetes ≥ 1.35 (in-place resize GA)", sv.GitVersion)
	}
	var old []string
	for _, n := range nodes {
		node, err := kc.CoreV1().Nodes().Get(ctx, n, metav1.GetOptions{})
		if err != nil {
			return err
		}
		kv, err := version.ParseGeneric(node.Status.NodeInfo.KubeletVersion)
		if err != nil || kv.LessThan(MinTrialVersion) {
			old = append(old, fmt.Sprintf("%s (%s)", n, node.Status.NodeInfo.KubeletVersion))
		}
	}
	if len(old) > 0 {
		return fmt.Errorf("kubelets below 1.35: %s", strings.Join(old, ", "))
	}
	return nil
}
