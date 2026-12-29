// SPDX-License-Identifier: GPL-3.0-or-later

package observe

import (
	"context"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/shirzady1934/kubectl-throttle/internal/jobspec"
)

func probePod(name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kt", Labels: map[string]string{jobspec.SessionLabel: "s1"}},
		Spec:       corev1.PodSpec{NodeName: name},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

func probeJob(created time.Time, deadline int64) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "kt", Labels: map[string]string{jobspec.SessionLabel: "s1"},
			CreationTimestamp: metav1.NewTime(created)},
		Spec: batchv1.JobSpec{ActiveDeadlineSeconds: &deadline},
	}
}

// A rebuild right after a session ended must not read pods that are still
// writing their summary as "not covered" and print an empty report.
func TestFinishedPodsWaitsForRunningProbes(t *testing.T) {
	defer func(m time.Duration) { RebuildMargin = m }(RebuildMargin)
	RebuildMargin = 50 * time.Millisecond

	// Past the Job's deadline: return what there is; Rebuild marks n2 not
	// covered rather than failing for the nodes that finished.
	kc := fake.NewSimpleClientset(probePod("n1", corev1.PodSucceeded), probePod("n2", corev1.PodRunning),
		probeJob(time.Now().Add(-time.Hour), 60))
	pods, err := finishedPods(context.Background(), kc, "kt", "s1")
	if err != nil || len(pods) != 2 {
		t.Fatalf("pods %d, err %v", len(pods), err)
	}

	// Within the Job's deadline: wait until the probe finishes.
	kc = fake.NewSimpleClientset(probePod("n1", corev1.PodSucceeded), probePod("n2", corev1.PodRunning),
		probeJob(time.Now(), 60))
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, _ = kc.CoreV1().Pods("kt").UpdateStatus(context.Background(), probePod("n2", corev1.PodSucceeded), metav1.UpdateOptions{})
	}()
	pods, err = finishedPods(context.Background(), kc, "kt", "s1")
	if err != nil || len(pods) != 2 {
		t.Fatalf("pods %d, err %v", len(pods), err)
	}
	for _, p := range pods {
		if p.Status.Phase != corev1.PodSucceeded {
			t.Fatalf("returned before %s finished", p.Name)
		}
	}

	// A Pending pod writes no summary: it is not waited for.
	kc = fake.NewSimpleClientset(probePod("n1", corev1.PodSucceeded), probePod("n2", corev1.PodPending),
		probeJob(time.Now(), 3600))
	start := time.Now()
	if pods, err := finishedPods(context.Background(), kc, "kt", "s1"); err != nil || len(pods) != 2 || time.Since(start) > time.Second {
		t.Fatalf("pods %d, err %v, after %v", len(pods), err, time.Since(start))
	}

	// Cancelling stops the wait.
	kc = fake.NewSimpleClientset(probePod("n2", corev1.PodRunning), probeJob(time.Now(), 3600))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := finishedPods(ctx, kc, "kt", "s1"); err == nil {
		t.Fatal("no error after the context ended")
	}

	if _, err := finishedPods(context.Background(), fake.NewSimpleClientset(), "kt", "s1"); err == nil ||
		!strings.Contains(err.Error(), "no probe pods left") {
		t.Fatalf("err %v", err)
	}
}

// A rebuild takes the session's pod-level limit, threshold and counting
// start from the probe's own config.
func TestPodConfig(t *testing.T) {
	pod := probePod("n1", corev1.PodSucceeded)
	if podConfig(pod) != nil {
		t.Fatal("config from a pod without one")
	}
	pod.Spec.Containers = []corev1.Container{{Env: []corev1.EnvVar{{Name: "KT_CONFIG",
		Value: `{"podLimit":true,"maxShare":0.05,"countStartWall":7,"workload":"ns/Deployment/x"}`}}}}
	c := podConfig(pod)
	if c == nil || !c.PodLimit || c.MaxShare != 0.05 || c.CountStartWall != 7 || c.Workload != "ns/Deployment/x" {
		t.Fatalf("config %+v", c)
	}
}
