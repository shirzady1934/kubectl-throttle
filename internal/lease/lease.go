// SPDX-License-Identifier: GPL-3.0-or-later

// Package lease is the trial lock and record: a coordination.k8s.io Lease
// in the tool namespace, renewed by the running CLI, holding what is needed
// to revert the resized pods.
package lease

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	coordv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/shirzady1934/kubectl-throttle/internal/jobspec"
)

// Timing of the lock.
const (
	DurationSeconds = 60
	RenewEvery      = 20 * time.Second
	RecordKey       = "kubectl-throttle/record"
)

// PodRecord is one pod's original resources.
type PodRecord struct {
	Name        string    `json:"name"`
	UID         types.UID `json:"uid"`
	Container   string    `json:"container"`
	OrigLimit   string    `json:"origLimit"`
	OrigRequest string    `json:"origRequest,omitempty"`
	Guaranteed  bool      `json:"guaranteed"`
	Resized     bool      `json:"resized"`
}

// Record is what a trial stores in its Lease.
type Record struct {
	Session   string      `json:"session"`
	User      string      `json:"user"`
	Namespace string      `json:"namespace"`
	Kind      string      `json:"kind"`
	Name      string      `json:"name"`
	Limit     string      `json:"limit"`
	Seed      uint64      `json:"seed"`
	Pods      []PodRecord `json:"pods"`
}

// Name returns the Lease name for an owner: a hash of namespace, kind,
// name and UID, so deploy/foo and its ReplicaSet take the same lock.
func Name(ns, kind, name string, uid types.UID) string {
	h := sha256.Sum256([]byte(ns + "/" + kind + "/" + name + "/" + string(uid)))
	return "trial-" + hex.EncodeToString(h[:8])
}

// ErrLocked means another trial holds the workload.
var ErrLocked = errors.New("a trial is already running on this workload")

// Acquire creates the Lease; creation fails if one exists.
func Acquire(ctx context.Context, kc kubernetes.Interface, ns, name string, rec *Record) (*coordv1.Lease, error) {
	b, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	now := metav1.NewMicroTime(time.Now())
	l := &coordv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns,
			Labels:      map[string]string{jobspec.AppLabel: jobspec.AppName, jobspec.SessionLabel: rec.Session},
			Annotations: map[string]string{RecordKey: string(b)},
		},
		Spec: coordv1.LeaseSpec{
			HolderIdentity:       ptr.To(rec.Session + "/" + rec.User),
			LeaseDurationSeconds: ptr.To(int32(DurationSeconds)),
			AcquireTime:          &now,
			RenewTime:            &now,
		},
	}
	out, err := kc.CoordinationV1().Leases(ns).Create(ctx, l, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil, ErrLocked
	}
	return out, err
}

// Renew keeps the Lease alive until ctx ends. lost is called once when a
// renew gets a conflict or not-found: the trial must abort and revert.
func Renew(ctx context.Context, kc kubernetes.Interface, l *coordv1.Lease, lost func(error)) {
	t := time.NewTicker(RenewEvery)
	defer t.Stop()
	cur := l
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		next := cur.DeepCopy()
		now := metav1.NewMicroTime(time.Now())
		next.Spec.RenewTime = &now
		upd, err := kc.CoordinationV1().Leases(cur.Namespace).Update(ctx, next, metav1.UpdateOptions{})
		if err != nil {
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				lost(err)
				return
			}
			continue // transient; the next tick retries
		}
		cur = upd
	}
}

// Release deletes the Lease.
func Release(ctx context.Context, kc kubernetes.Interface, ns, name string) error {
	err := kc.CoordinationV1().Leases(ns).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Decode returns a Lease's record.
func Decode(l *coordv1.Lease) (*Record, error) {
	var r Record
	if err := json.Unmarshal([]byte(l.Annotations[RecordKey]), &r); err != nil {
		return nil, fmt.Errorf("lease %s: bad record: %w", l.Name, err)
	}
	return &r, nil
}

// List returns this tool's trial Leases.
func List(ctx context.Context, kc kubernetes.Interface, ns string) ([]coordv1.Lease, error) {
	ls, err := kc.CoordinationV1().Leases(ns).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{jobspec.AppLabel: jobspec.AppName}.String(),
	})
	if err != nil {
		return nil, err
	}
	return ls.Items, nil
}

// RenewedAgo is the unverified age of the last renew, for listings.
func RenewedAgo(l *coordv1.Lease) time.Duration {
	if l.Spec.RenewTime == nil {
		return 0
	}
	return time.Since(l.Spec.RenewTime.Time)
}

// Expired judges expiry as client-go does: renewTime and resourceVersion
// stay unchanged for the lease duration on this machine's own clock. It
// polls with get for up to that long.
func Expired(ctx context.Context, kc kubernetes.Interface, l *coordv1.Lease, poll time.Duration) (bool, error) {
	d := time.Duration(DurationSeconds) * time.Second
	if l.Spec.LeaseDurationSeconds != nil {
		d = time.Duration(*l.Spec.LeaseDurationSeconds) * time.Second
	}
	rv := l.ResourceVersion
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(poll):
		}
		cur, err := kc.CoordinationV1().Leases(l.Namespace).Get(ctx, l.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil // gone: nothing to do
		}
		if err != nil {
			return false, err
		}
		if cur.ResourceVersion != rv {
			return false, nil // renewed
		}
	}
	return true, nil
}

// Stale reports whether every recorded pod is gone or was replaced. Only
// NotFound counts as gone; any other error is returned, so a Lease is never
// dropped on an API hiccup or a missing permission.
func Stale(ctx context.Context, kc kubernetes.Interface, rec *Record) (bool, error) {
	for _, p := range rec.Pods {
		cur, err := kc.CoreV1().Pods(rec.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if cur.UID == p.UID {
			return false, nil
		}
	}
	return true, nil
}
