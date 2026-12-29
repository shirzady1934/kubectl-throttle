// SPDX-License-Identifier: GPL-3.0-or-later

// Package resolve turns a workload reference into its top owner and pods,
// and each pod into what the probe needs: node, UID, containers, ports and
// kubelet health-check ports.
package resolve

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/shirzady1934/kubectl-throttle/internal/probeenv"
)

// RolloutGVR is Argo Rollouts.
var RolloutGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}

// Owner is the resolved top owner of the pods.
type Owner struct {
	Kind      string
	Namespace string
	Name      string
	UID       types.UID
	Selector  labels.Selector
	Template  *corev1.PodTemplateSpec // nil for a bare pod
}

// String returns kind/name.
func (o Owner) String() string { return strings.ToLower(o.Kind) + "/" + o.Name }

// Clients bundles the API clients.
type Clients struct {
	Kube    kubernetes.Interface
	Dynamic dynamic.Interface
}

// ParseRef splits "kind/name" (default kind deployment).
func ParseRef(ref string) (kind, name string, err error) {
	k, n, ok := strings.Cut(ref, "/")
	if !ok {
		return "deployment", ref, nil
	}
	switch strings.ToLower(k) {
	case "deploy", "deployment", "deployments", "deployment.apps":
		kind = "deployment"
	case "sts", "statefulset", "statefulsets", "statefulset.apps":
		kind = "statefulset"
	case "ds", "daemonset", "daemonsets", "daemonset.apps":
		kind = "daemonset"
	case "rs", "replicaset", "replicasets", "replicaset.apps":
		kind = "replicaset"
	case "rollout", "rollouts", "rollout.argoproj.io", "ro":
		kind = "rollout"
	case "po", "pod", "pods":
		kind = "pod"
	default:
		return "", "", fmt.Errorf("unsupported kind %q (deployment, statefulset, daemonset, replicaset, rollout or pod)", k)
	}
	if n == "" {
		return "", "", fmt.Errorf("empty name in %q", ref)
	}
	return kind, n, nil
}

// Owner resolves a reference to its top owner. A ReplicaSet owned by a
// Deployment resolves to the Deployment, so both name the same pods.
func (c Clients) Owner(ctx context.Context, ns, ref string) (Owner, error) {
	kind, name, err := ParseRef(ref)
	if err != nil {
		return Owner{}, err
	}
	apps := c.Kube.AppsV1()
	sel := func(ls *metav1.LabelSelector) (labels.Selector, error) { return metav1.LabelSelectorAsSelector(ls) }
	switch kind {
	case "deployment":
		d, err := apps.Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Owner{}, err
		}
		s, err := sel(d.Spec.Selector)
		return Owner{Kind: "Deployment", Namespace: ns, Name: name, UID: d.UID, Selector: s, Template: &d.Spec.Template}, err
	case "statefulset":
		d, err := apps.StatefulSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Owner{}, err
		}
		s, err := sel(d.Spec.Selector)
		return Owner{Kind: "StatefulSet", Namespace: ns, Name: name, UID: d.UID, Selector: s, Template: &d.Spec.Template}, err
	case "daemonset":
		d, err := apps.DaemonSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Owner{}, err
		}
		s, err := sel(d.Spec.Selector)
		return Owner{Kind: "DaemonSet", Namespace: ns, Name: name, UID: d.UID, Selector: s, Template: &d.Spec.Template}, err
	case "replicaset":
		rs, err := apps.ReplicaSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Owner{}, err
		}
		for _, o := range rs.OwnerReferences {
			if o.Controller != nil && *o.Controller && o.Kind == "Deployment" {
				return c.Owner(ctx, ns, "deployment/"+o.Name)
			}
		}
		s, err := sel(rs.Spec.Selector)
		return Owner{Kind: "ReplicaSet", Namespace: ns, Name: name, UID: rs.UID, Selector: s, Template: &rs.Spec.Template}, err
	case "rollout":
		if c.Dynamic == nil {
			return Owner{}, fmt.Errorf("rollouts need a dynamic client")
		}
		u, err := c.Dynamic.Resource(RolloutGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Owner{}, err
		}
		return rolloutOwner(u)
	default: // pod
		p, err := c.Kube.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Owner{}, err
		}
		s := labels.SelectorFromSet(labels.Set{"metadata.name": name})
		return Owner{Kind: "Pod", Namespace: ns, Name: name, UID: p.UID, Selector: s}, nil
	}
}

func rolloutOwner(u *unstructured.Unstructured) (Owner, error) {
	o := Owner{Kind: "Rollout", Namespace: u.GetNamespace(), Name: u.GetName(), UID: u.GetUID()}
	m, found, err := unstructured.NestedMap(u.Object, "spec", "selector")
	if err != nil || !found {
		return o, fmt.Errorf("rollout %s has no selector", u.GetName())
	}
	var ls metav1.LabelSelector
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(m, &ls); err != nil {
		return o, err
	}
	s, err := metav1.LabelSelectorAsSelector(&ls)
	o.Selector = s
	if tm, found, _ := unstructured.NestedMap(u.Object, "spec", "template"); found {
		var t corev1.PodTemplateSpec
		if runtime.DefaultUnstructuredConverter.FromUnstructured(tm, &t) == nil {
			o.Template = &t
		}
	}
	return o, err
}

// Pods lists the owner's pods that are running on a node.
func (c Clients) Pods(ctx context.Context, o Owner) ([]corev1.Pod, error) {
	if o.Kind == "Pod" {
		p, err := c.Kube.CoreV1().Pods(o.Namespace).Get(ctx, o.Name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		return []corev1.Pod{*p}, nil
	}
	list, err := c.Kube.CoreV1().Pods(o.Namespace).List(ctx, metav1.ListOptions{LabelSelector: o.Selector.String()})
	if err != nil {
		return nil, err
	}
	var out []corev1.Pod
	for _, p := range list.Items {
		if p.Status.Phase == corev1.PodRunning && p.Spec.NodeName != "" && p.DeletionTimestamp == nil {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Ready reports whether a pod is Ready.
func Ready(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// CPULimitMilli returns a container's CPU limit in millicores, 0 when none.
func CPULimitMilli(c *corev1.Container) int64 {
	if q, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
		return q.MilliValue()
	}
	return 0
}

// CPURequestMilli returns a container's CPU request in millicores.
func CPURequestMilli(c *corev1.Container) int64 {
	if q, ok := c.Resources.Requests[corev1.ResourceCPU]; ok {
		return q.MilliValue()
	}
	return 0
}

// PodCPULimit returns the pod-level CPU limit, if any.
func PodCPULimit(p *corev1.PodSpec) (resource.Quantity, bool) {
	if p.Resources == nil {
		return resource.Quantity{}, false
	}
	q, ok := p.Resources.Limits[corev1.ResourceCPU]
	return q, ok
}

// Guaranteed reports the pod's QoS class.
func Guaranteed(p *corev1.Pod) bool { return p.Status.QOSClass == corev1.PodQOSGuaranteed }

// Options choose which ports are measured.
type Options struct {
	Container string // empty: every container with a CPU limit (or every container with a pod-level limit)
	Port      int    // 0: every listening port except the skipped ones
}

// skipName reports ports declared as gRPC/HTTP2 or metrics.
func skipName(name string) bool {
	n := strings.ToLower(name)
	for _, p := range []string{"grpc", "h2c", "http2"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return n == "metrics" || strings.HasSuffix(n, "-metrics")
}

func tlsPort(p corev1.ContainerPort) bool {
	return strings.HasPrefix(strings.ToLower(p.Name), "https") || p.ContainerPort == 443 || p.ContainerPort == 8443
}

func healthPorts(c *corev1.Container) map[int32]bool {
	out := map[int32]bool{}
	resolveNamed := func(ip intstr.IntOrString) {
		if ip.Type == intstr.Int {
			out[ip.IntVal] = true
			return
		}
		for _, cp := range c.Ports {
			if cp.Name == ip.StrVal {
				out[cp.ContainerPort] = true
			}
		}
	}
	for _, pr := range []*corev1.Probe{c.LivenessProbe, c.ReadinessProbe, c.StartupProbe} {
		if pr == nil {
			continue
		}
		switch {
		case pr.HTTPGet != nil:
			resolveNamed(pr.HTTPGet.Port)
		case pr.TCPSocket != nil:
			resolveNamed(pr.TCPSocket.Port)
		case pr.GRPC != nil:
			out[pr.GRPC.Port] = true
		}
	}
	return out
}

// Skipped is a port left out and why, for the report.
type Skipped struct {
	Container string
	Port      int
	Reason    string
}

// Targets returns the probe targets of one pod and the ports it skipped.
func Targets(p *corev1.Pod, opt Options) (probeenv.Pod, []Skipped, error) {
	out := probeenv.Pod{Namespace: p.Namespace, Name: p.Name, UID: string(p.UID)}
	var skipped []Skipped
	_, podLimit := PodCPULimit(&p.Spec)
	ids := map[string]string{}
	for _, cs := range p.Status.ContainerStatuses {
		ids[cs.Name] = cs.ContainerID
	}
	for i := range p.Spec.Containers {
		c := &p.Spec.Containers[i]
		if opt.Container != "" && c.Name != opt.Container {
			continue
		}
		if opt.Container == "" && CPULimitMilli(c) == 0 && !podLimit {
			continue
		}
		pc := probeenv.Container{Name: c.Name, ContainerID: ids[c.Name], OnlyPort: opt.Port}
		hp := healthPorts(c)
		for _, cp := range c.Ports {
			if cp.Protocol != "" && cp.Protocol != corev1.ProtocolTCP {
				continue
			}
			flags := probeenv.PortListen
			if skipName(cp.Name) && int(cp.ContainerPort) != opt.Port {
				flags |= probeenv.PortSkip
				skipped = append(skipped, Skipped{c.Name, int(cp.ContainerPort), "declared as " + cp.Name})
			}
			if hp[cp.ContainerPort] {
				flags |= probeenv.PortHealth
			}
			if tlsPort(cp) {
				flags |= probeenv.PortTLS
			}
			pc.Ports = append(pc.Ports, probeenv.Port{Port: int(cp.ContainerPort), Flags: flags})
		}
		for port := range hp {
			if !hasPort(pc.Ports, int(port)) {
				pc.Ports = append(pc.Ports, probeenv.Port{Port: int(port), Flags: probeenv.PortListen | probeenv.PortHealth})
			}
		}
		if opt.Port != 0 && !hasPort(pc.Ports, opt.Port) {
			pc.Ports = append(pc.Ports, probeenv.Port{Port: opt.Port, Flags: probeenv.PortListen})
		}
		sort.Slice(pc.Ports, func(i, j int) bool { return pc.Ports[i].Port < pc.Ports[j].Port })
		out.Containers = append(out.Containers, pc)
	}
	if opt.Container != "" && len(out.Containers) == 0 {
		return out, nil, fmt.Errorf("pod %s has no container %s", p.Name, opt.Container)
	}
	return out, skipped, nil
}

func hasPort(ps []probeenv.Port, port int) bool {
	for _, p := range ps {
		if p.Port == port {
			return true
		}
	}
	return false
}

// HasSidecar reports a mesh sidecar that rewrites health checks.
func HasSidecar(p *corev1.Pod) bool {
	if _, ok := p.Annotations["sidecar.istio.io/status"]; ok {
		return true
	}
	if _, ok := p.Annotations["linkerd.io/proxy-version"]; ok {
		return true
	}
	for _, c := range append(p.Spec.InitContainers, p.Spec.Containers...) {
		if c.Name == "istio-proxy" || c.Name == "linkerd-proxy" {
			return true
		}
	}
	return false
}

// NodeAddrs returns the addresses kubelet health checks come from: the
// node's addresses, the first address of its pod CIDRs, CNI host addresses
// from Cilium and Calico annotations, and 127.0.0.1/::1 (never 127.0.0.6,
// from which Istio forwards real traffic) when a pod has a sidecar.
func NodeAddrs(n *corev1.Node, sidecar bool) []string {
	set := map[string]bool{}
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP || a.Type == corev1.NodeExternalIP {
			if ip, err := netip.ParseAddr(a.Address); err == nil {
				set[ip.String()] = true
			}
		}
	}
	cidrs := n.Spec.PodCIDRs
	if len(cidrs) == 0 && n.Spec.PodCIDR != "" {
		cidrs = []string{n.Spec.PodCIDR}
	}
	for _, c := range cidrs {
		if pfx, err := netip.ParsePrefix(c); err == nil {
			set[pfx.Masked().Addr().Next().String()] = true
		}
	}
	for _, k := range []string{
		"io.cilium.network.ipv4-cilium-host", "io.cilium.network.ipv6-cilium-host",
		"projectcalico.org/IPv4IPIPTunnelAddr", "projectcalico.org/IPv4VXLANTunnelAddr",
		"projectcalico.org/IPv6VXLANTunnelAddr", "projectcalico.org/IPv4WireguardInterfaceAddr",
	} {
		if v, ok := n.Annotations[k]; ok {
			if ip, err := netip.ParseAddr(strings.TrimSpace(v)); err == nil {
				set[ip.String()] = true
			}
		}
	}
	if sidecar {
		set["127.0.0.1"] = true
		set["::1"] = true
	}
	out := make([]string, 0, len(set))
	for a := range set {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}
