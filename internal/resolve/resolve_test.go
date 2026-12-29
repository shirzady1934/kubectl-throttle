// SPDX-License-Identifier: GPL-3.0-or-later

package resolve

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	"github.com/shirzady1934/kubectl-throttle/internal/probeenv"
)

func TestParseRef(t *testing.T) {
	for in, want := range map[string]string{"api": "deployment", "deploy/api": "deployment", "sts/db": "statefulset", "ro/x": "rollout", "po/p": "pod"} {
		k, _, err := ParseRef(in)
		if err != nil || k != want {
			t.Fatalf("%s: %s %v", in, k, err)
		}
	}
	if _, _, err := ParseRef("cronjob/x"); err == nil {
		t.Fatal("cronjob accepted")
	}
	if _, _, err := ParseRef("deploy/"); err == nil {
		t.Fatal("empty name accepted")
	}
}

func pod(name, node string, ready bool) *corev1.Pod {
	cond := corev1.ConditionFalse
	if ready {
		cond = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID("uid-" + name), Labels: map[string]string{"app": "api"}},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{
			Name: "app",
			Ports: []corev1.ContainerPort{
				{Name: "http", ContainerPort: 8080},
				{Name: "grpc", ContainerPort: 9090},
				{Name: "metrics", ContainerPort: 9100},
				{Name: "https", ContainerPort: 8443},
			},
			ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromString("http")}}},
			LivenessProbe:  &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(7000)}}},
			Resources:      corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}},
		}, {
			Name: "sidecar",
		}}},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: cond}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ContainerID: "containerd://abc"}},
		},
	}
}

func TestTargetsPorts(t *testing.T) {
	p := pod("a", "n1", true)
	tg, skipped, err := Targets(p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tg.Containers) != 1 || tg.Containers[0].ContainerID != "containerd://abc" {
		t.Fatalf("containers %+v (the sidecar has no limit)", tg.Containers)
	}
	flags := map[int]int{}
	for _, pt := range tg.Containers[0].Ports {
		flags[pt.Port] = pt.Flags
	}
	if flags[8080] != probeenv.PortListen|probeenv.PortHealth {
		t.Fatalf("8080 flags %d: the API port that is also the readiness port must stay measured", flags[8080])
	}
	if flags[9090]&probeenv.PortSkip == 0 || flags[9100]&probeenv.PortSkip == 0 {
		t.Fatalf("grpc/metrics not skipped: %v", flags)
	}
	if flags[8443]&probeenv.PortTLS == 0 || flags[7000]&probeenv.PortHealth == 0 {
		t.Fatalf("flags %v", flags)
	}
	if len(skipped) != 2 {
		t.Fatalf("skipped %v", skipped)
	}
	tg, _, _ = Targets(p, Options{Port: 9090})
	for _, pt := range tg.Containers[0].Ports {
		if pt.Port == 9090 && pt.Flags&probeenv.PortSkip != 0 {
			t.Fatal("--port must override the skip")
		}
	}
	if _, _, err := Targets(p, Options{Container: "nope"}); err == nil {
		t.Fatal("missing container")
	}
}

func TestOwnerAndPods(t *testing.T) {
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "ns", UID: "d1"},
		Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}},
	}
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "api-1", Namespace: "ns", OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "api", Controller: ptr.To(true)}}},
		Spec:       appsv1.ReplicaSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}},
	}
	pending := pod("c", "", false)
	pending.Status.Phase = corev1.PodPending
	kc := fake.NewClientset(d, rs, pod("b", "n1", true), pod("a", "n2", false), pending)
	c := Clients{Kube: kc}
	o, err := c.Owner(context.Background(), "ns", "rs/api-1")
	if err != nil || o.Kind != "Deployment" || o.UID != "d1" {
		t.Fatalf("a ReplicaSet must resolve to its Deployment: %+v %v", o, err)
	}
	pods, err := c.Pods(context.Background(), o)
	if err != nil || len(pods) != 2 || pods[0].Name != "a" {
		t.Fatalf("pods %v %v", len(pods), err)
	}
	if Ready(&pods[0]) || !Ready(&pods[1]) {
		t.Fatal("ready")
	}
}

func TestNodeAddrs(t *testing.T) {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"io.cilium.network.ipv4-cilium-host": "10.0.5.12"}},
		Spec:       corev1.NodeSpec{PodCIDRs: []string{"10.244.1.0/24", "fd00::/64"}},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.1.5"}, {Type: corev1.NodeHostName, Address: "n1"}}},
	}
	got := NodeAddrs(n, true)
	want := map[string]bool{"10.0.5.12": true, "10.244.1.1": true, "fd00::1": true, "192.168.1.5": true, "127.0.0.1": true, "::1": true}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for _, a := range got {
		if !want[a] {
			t.Fatalf("unexpected %s in %v", a, got)
		}
		if a == "127.0.0.6" {
			t.Fatal("never 127.0.0.6")
		}
	}
	if s := NodeAddrs(n, false); len(s) != 4 {
		t.Fatalf("no loopback without a sidecar: %v", s)
	}
}
