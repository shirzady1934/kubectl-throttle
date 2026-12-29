// SPDX-License-Identifier: GPL-3.0-or-later

// Package cleanup removes finished probe Jobs and stale trial Leases, and
// reverts trials whose Lease expired (a CLI that died mid-trial).
package cleanup

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"

	"github.com/shirzady1934/kubectl-throttle/internal/jobspec"
	"github.com/shirzady1934/kubectl-throttle/internal/lease"
	"github.com/shirzady1934/kubectl-throttle/internal/trial"
)

// Options are the cleanup flags.
type Options struct {
	ToolNS  string
	Session string
	DryRun  bool
	Yes     bool
	Poll    time.Duration
	In      io.Reader
	Out     io.Writer
}

func finished(j *batchv1.Job) bool {
	for _, c := range j.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// Run runs cleanup.
func Run(ctx context.Context, kc kubernetes.Interface, o Options) error {
	if o.Poll == 0 {
		o.Poll = 5 * time.Second
	}
	sel := labels.Set{jobspec.AppLabel: jobspec.AppName}
	if o.Session != "" {
		sel[jobspec.SessionLabel] = o.Session
	}
	jobs, err := kc.BatchV1().Jobs(o.ToolNS).List(ctx, metav1.ListOptions{LabelSelector: sel.String()})
	if err != nil {
		return err
	}
	bg := metav1.DeletePropagationBackground
	for _, j := range jobs.Items {
		// Without --session, only Jobs whose TTL already passed: earlier ones
		// hold the logs that observe --session rebuilds from, and the TTL
		// controller removes them itself.
		if o.Session == "" && !(finished(&j) && pastTTL(&j)) {
			continue
		}
		fmt.Fprintf(o.Out, "delete job %s\n", j.Name)
		if !o.DryRun {
			if err := kc.BatchV1().Jobs(o.ToolNS).Delete(ctx, j.Name, metav1.DeleteOptions{PropagationPolicy: &bg}); err != nil {
				fmt.Fprintf(o.Out, "  failed: %v\n", err)
			}
		}
	}

	ls, err := lease.List(ctx, kc, o.ToolNS)
	if err != nil {
		return err
	}
	for i := range ls {
		l := &ls[i]
		rec, err := lease.Decode(l)
		if err != nil {
			fmt.Fprintln(o.Out, "warning:", err)
			continue
		}
		if o.Session != "" && rec.Session != o.Session {
			continue
		}
		stale, err := lease.Stale(ctx, kc, rec)
		if err != nil {
			fmt.Fprintf(o.Out, "trial %s: could not check its pods (%v); keeping its Lease\n", rec.Session, err)
			continue
		}
		if stale {
			fmt.Fprintf(o.Out, "delete stale trial lease %s (%s/%s: its pods are gone)\n", l.Name, rec.Namespace, rec.Name)
			if !o.DryRun {
				_ = lease.Release(ctx, kc, o.ToolNS, l.Name)
			}
			continue
		}
		if o.Session == "" {
			fmt.Fprintf(o.Out, "checking whether trial %s on %s/%s is still renewed (up to %ds)…\n", rec.Session, rec.Namespace, rec.Name, lease.DurationSeconds)
			exp, err := lease.Expired(ctx, kc, l, o.Poll)
			if err != nil {
				return err
			}
			if !exp {
				fmt.Fprintf(o.Out, "  trial %s is live; pass --session %s to revert it anyway\n", rec.Session, rec.Session)
				continue
			}
		}
		var resized []string
		for _, p := range rec.Pods {
			if p.Resized {
				resized = append(resized, fmt.Sprintf("%s (%s → %s)", p.Name, rec.Limit, p.OrigLimit))
			}
		}
		fmt.Fprintf(o.Out, "revert trial %s on %s/%s: %s\n", rec.Session, rec.Namespace, rec.Name, strings.Join(resized, ", "))
		if o.DryRun {
			continue
		}
		if !o.Yes && !confirm(o.In, o.Out) {
			continue
		}
		failed := false
		for _, p := range rec.Pods {
			if p.Resized {
				if err := trial.RevertPod(ctx, kc, rec.Namespace, p); err != nil {
					fmt.Fprintf(o.Out, "  %s: %v\n", p.Name, err)
					failed = true
				}
			}
		}
		if failed {
			fmt.Fprintln(o.Out, "  some pods were not reverted; keeping the Lease, run cleanup again")
			continue
		}
		if err := lease.Release(ctx, kc, o.ToolNS, l.Name); err != nil {
			fmt.Fprintf(o.Out, "  release lease %s: %v\n", l.Name, err)
		}
	}
	return nil
}

// pastTTL reports a finished Job older than the probe Jobs' TTL.
func pastTTL(j *batchv1.Job) bool {
	if j.Status.CompletionTime != nil {
		return time.Since(j.Status.CompletionTime.Time) > jobspec.TTLSeconds*time.Second
	}
	return time.Since(j.CreationTimestamp.Time) > jobspec.TTLSeconds*time.Second
}

func confirm(in io.Reader, out io.Writer) bool {
	fmt.Fprint(out, "Revert? [y/N] ")
	s, _ := bufio.NewReader(in).ReadString('\n')
	s = strings.ToLower(strings.TrimSpace(s))
	return s == "y" || s == "yes"
}
