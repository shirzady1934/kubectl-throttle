// SPDX-License-Identifier: GPL-3.0-or-later

package trialcheck

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/shirzady1934/kubectl-throttle/internal/plan"
)

func pod(name, limit string, restart bool) corev1.Pod {
	c := corev1.Container{Name: "app", Resources: corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(limit)}}}
	if restart {
		c.ResizePolicy = []corev1.ContainerResizePolicy{{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.RestartContainer}}
	}
	return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PodSpec{Containers: []corev1.Container{c}},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
}

func TestRaiseOnlyCheckedForEveryPod(t *testing.T) {
	// The first pod restarts on resize; the last one is already above the
	// limit. The limit check must still see it.
	p := &plan.Plan{Pods: []corev1.Pod{pod("a", "500m", true), pod("b", "500m", false), pod("c", "500m", false), pod("d", "1", false)}}
	why := StaticRefusal(p, "app", 750)
	if !strings.Contains(why, "not above the current limit") || !strings.Contains(why, "d/app") {
		t.Fatalf("got %q", why)
	}
	p.Pods[3] = pod("d", "500m", false)
	if why := StaticRefusal(p, "app", 750); !strings.Contains(why, "RestartContainer") {
		t.Fatalf("got %q", why)
	}
	p.Pods[0] = pod("a", "500m", false)
	if why := StaticRefusal(p, "app", 750); why != "" {
		t.Fatalf("got %q", why)
	}
	if why := StaticRefusal(&plan.Plan{Pods: p.Pods[:3]}, "app", 750); !strings.Contains(why, "ready pods") {
		t.Fatalf("got %q", why)
	}
}
