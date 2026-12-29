// SPDX-License-Identifier: GPL-3.0-or-later

package cleanup

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/shirzady1934/kubectl-throttle/internal/jobspec"
	"github.com/shirzady1934/kubectl-throttle/internal/lease"
)

func TestCleanup(t *testing.T) {
	labels := map[string]string{jobspec.AppLabel: jobspec.AppName, jobspec.SessionLabel: "s1"}
	done := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "done", Namespace: "tool", Labels: labels},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
			CompletionTime: &metav1.Time{Time: time.Now().Add(-2 * time.Hour)}}}
	live := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "live", Namespace: "tool", Labels: labels}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "app", UID: "u1"}}
	kc := fake.NewClientset(done, live, pod)
	ctx := context.Background()
	rec := &lease.Record{Session: "s1", Namespace: "app", Name: "api", Pods: []lease.PodRecord{{Name: "gone", UID: "u9"}}}
	if _, err := lease.Acquire(ctx, kc, "tool", "trial-stale", rec); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Run(ctx, kc, Options{ToolNS: "tool", Out: &out, In: strings.NewReader(""), Poll: time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if _, err := kc.BatchV1().Jobs("tool").Get(ctx, "done", metav1.GetOptions{}); err == nil {
		t.Fatal("finished job not deleted")
	}
	if _, err := kc.BatchV1().Jobs("tool").Get(ctx, "live", metav1.GetOptions{}); err != nil {
		t.Fatal("live job deleted without --session")
	}
	if ls, _ := lease.List(ctx, kc, "tool"); len(ls) != 0 {
		t.Fatalf("stale lease kept: %s", out.String())
	}
	if _, err := lease.Acquire(ctx, kc, "tool", "trial-stale", rec); err != nil {
		t.Fatal("released lease must be acquirable again")
	}
	if _, err := lease.Acquire(ctx, kc, "tool", "trial-stale", rec); err != lease.ErrLocked {
		t.Fatalf("second acquire: %v", err)
	}
}

func TestCleanupKeepsLeaseOnAPIError(t *testing.T) {
	kc := fake.NewClientset()
	ctx := context.Background()
	rec := &lease.Record{Session: "s2", Namespace: "app", Pods: []lease.PodRecord{{Name: "p", UID: "u", Resized: true, OrigLimit: "1"}}}
	if _, err := lease.Acquire(ctx, kc, "tool", "trial-x", rec); err != nil {
		t.Fatal(err)
	}
	kc.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "p", nil)
	})
	var out bytes.Buffer
	if err := Run(ctx, kc, Options{ToolNS: "tool", Out: &out, In: strings.NewReader("y\n"), Yes: true, Session: "s2"}); err != nil {
		t.Fatal(err)
	}
	if ls, _ := lease.List(ctx, kc, "tool"); len(ls) != 1 {
		t.Fatalf("the revert record was dropped on an API error: %s", out.String())
	}
}
