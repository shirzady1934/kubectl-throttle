// SPDX-License-Identifier: GPL-3.0-or-later

// Package session starts the probe Jobs of one observation, follows their
// logs and collects the records per node.
package session

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"

	"github.com/shirzady1934/kubectl-throttle/internal/jobspec"
	"github.com/shirzady1934/kubectl-throttle/internal/probeenv"
	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

// AttachBudget is the time the probes get to start before counting begins.
const AttachBudget = 2 * time.Minute

// NewID returns a short random session ID.
func NewID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Node is what one node's probe sent.
type Node struct {
	Name       string
	Header     *wire.Header
	Deltas     []*wire.Delta
	Checkpoint *wire.Cumulative
	Summary    *wire.Cumulative
	Err        string // why the node is not covered, if it isn't
	Late       bool   // the header shows an attach after the counting start
	Missing    []int64
}

// Final returns the summary, or the last checkpoint when the probe died.
func (n *Node) Final() *wire.Cumulative {
	if n.Summary != nil {
		return n.Summary
	}
	return n.Checkpoint
}

// Covered reports whether the node's data can be used.
func (n *Node) Covered() bool {
	if n.Err != "" || n.Late || n.Header == nil || n.Header.Error != "" {
		return false
	}
	f := n.Final()
	return f == nil || f.NotCovered == ""
}

// Reason explains a node that is not covered.
func (n *Node) Reason() string {
	switch {
	case n.Err != "":
		return n.Err
	case n.Header == nil:
		return "no header from the probe"
	case n.Header.Error != "":
		return n.Header.Error
	case n.Late:
		return "the probe attached after the counting start"
	}
	if f := n.Final(); f != nil && f.NotCovered != "" {
		return f.NotCovered
	}
	return ""
}

// Spec is one session.
type Spec struct {
	ID           string
	ToolNS       string
	Image        string
	Anchor       time.Time     // API-server time taken right before the Jobs
	Skew         time.Duration // server − laptop
	Window       time.Duration // counted window
	MaxRequest   time.Duration
	Extra        time.Duration // added after the window (trial: corrections for the last blocks)
	Configs      map[string]*probeenv.Config
	OnRecord     func(node string, rec *wire.Record) // optional, called as records arrive
	OnNodeHeader func(node string, h *wire.Header)
}

// Times returns the counting start, the stop for new windows and the end.
func (s *Spec) Times() (start, stop, end time.Time) {
	start = s.Anchor.Add(AttachBudget)
	end = start.Add(s.Window + s.Extra)
	stop = end.Add(-s.MaxRequest)
	if stop.Before(start) {
		stop = start
	}
	return
}

// Fill sets the time fields of every config.
func (s *Spec) Fill() {
	start, stop, end := s.Times()
	for _, c := range s.Configs {
		c.Session = s.ID
		c.CountStartWall = start.UnixNano()
		c.CountStopWall = stop.UnixNano()
		c.EndWallNs = end.UnixNano()
		c.BlockNs = wire.BlockLen
		c.MaxRequestNs = int64(s.MaxRequest)
	}
}

// Deadline is the Job's activeDeadlineSeconds: a backstop only.
func (s *Spec) Deadline() int64 {
	return int64((AttachBudget + s.Window + s.Extra + time.Minute).Seconds())
}

// Create creates every Job.
func Create(ctx context.Context, kc kubernetes.Interface, s *Spec) error {
	for _, c := range s.Configs {
		job, err := jobspec.Job(s.ToolNS, c, s.Image, s.Deadline())
		if err != nil {
			return err
		}
		if _, err := kc.BatchV1().Jobs(s.ToolNS).Create(ctx, job, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("create probe job for node %s: %w", c.Node, err)
		}
	}
	return nil
}

// Delete deletes the session's Jobs one by one with background
// propagation, so their pods go too. (DeleteCollection would need a verb the
// shipped roles don't grant.)
func Delete(ctx context.Context, kc kubernetes.Interface, ns, id string) error {
	jobs, err := kc.BatchV1().Jobs(ns).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{jobspec.SessionLabel: id}.String(),
	})
	if err != nil {
		return err
	}
	bg := metav1.DeletePropagationBackground
	var errs []error
	for _, j := range jobs.Items {
		err := kc.BatchV1().Jobs(ns).Delete(ctx, j.Name, metav1.DeleteOptions{PropagationPolicy: &bg})
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Follow follows every node's probe until all have ended or ctx is done.
func Follow(ctx context.Context, kc kubernetes.Interface, s *Spec) map[string]*Node {
	out := map[string]*Node{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	start, _, _ := s.Times()
	headerDue := start.Add(-s.Skew).Add(15 * time.Second) // laptop time + log-stream lag
	for node, cfg := range s.Configs {
		n := &Node{Name: node}
		out[node] = n
		wg.Add(1)
		go func(cfg *probeenv.Config) {
			defer wg.Done()
			followNode(ctx, kc, s, cfg, n, &mu, headerDue)
		}(cfg)
	}
	wg.Wait()
	return out
}

func followNode(ctx context.Context, kc kubernetes.Interface, s *Spec, cfg *probeenv.Config, n *Node, mu *sync.Mutex, headerDue time.Time) {
	sel := labels.Set{jobspec.SessionLabel: s.ID, jobspec.NodeLabel: jobspec.Labels(s.ID, cfg.Node)[jobspec.NodeLabel]}.String()
	start, _, end := s.Times()
	hardEnd := end.Add(-s.Skew).Add(2 * time.Minute)
	rd := wire.NewReader()
	var lastTS time.Time
	finalRead := false
	var pod string
	for {
		if ctx.Err() != nil || time.Now().After(hardEnd) {
			setErr(mu, n, "the probe did not finish before its deadline")
			return
		}
		if n.Header == nil && time.Now().After(headerDue) && pod == "" {
			setErr(mu, n, "no probe pod started within the attach budget: "+jobFailure(ctx, kc, s.ToolNS, jobspec.Name(s.ID, cfg.Node)))
			return
		}
		if pod == "" {
			pods, err := kc.CoreV1().Pods(s.ToolNS).List(ctx, metav1.ListOptions{LabelSelector: sel})
			if err == nil && len(pods.Items) > 0 {
				p := pods.Items[0]
				if started(&p) {
					pod = p.Name
				} else if msg := waitingProblem(&p); msg != "" {
					setErr(mu, n, msg)
					return
				}
			}
			if pod == "" {
				sleep(ctx, 2*time.Second)
				continue
			}
		}
		opts := &corev1.PodLogOptions{Container: jobspec.ContainerName, Follow: true, Timestamps: true}
		if !lastTS.IsZero() {
			t := metav1.NewTime(lastTS.Truncate(time.Second))
			opts.SinceTime = &t
		}
		stream, err := kc.CoreV1().Pods(s.ToolNS).GetLogs(pod, opts).Stream(ctx)
		if err != nil {
			// A restarting kubelet answers the log request with 404 before it
			// has resynced its containers: only a pod that is gone is lost.
			if apierrors.IsNotFound(err) && podGone(ctx, kc, s.ToolNS, pod) {
				setErr(mu, n, "the probe pod was deleted (its Job reached its deadline?)")
				return
			}
			sleep(ctx, 2*time.Second)
			continue
		}
		done := consume(stream, rd, s, n, mu, &lastTS, start)
		stream.Close()
		if done {
			mu.Lock()
			n.Missing = rd.Incomplete()
			mu.Unlock()
			return
		}
		// The stream ended: finished pod, or a dropped connection.
		p, err := kc.CoreV1().Pods(s.ToolNS).Get(ctx, pod, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			setErr(mu, n, "the probe pod went away: "+err.Error())
			return
		}
		if err != nil {
			sleep(ctx, 2*time.Second) // a transient API error: try again
			continue
		}
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			mu.Lock()
			noSummary := n.Summary == nil && n.Err == ""
			mu.Unlock()
			if noSummary && !finalRead {
				// The stream may have dropped just before the probe exited:
				// read the rest of its log once more before giving up.
				finalRead = true
				continue
			}
			if noSummary {
				setErr(mu, n, "the probe ended without a summary: "+terminated(p))
			}
			return
		}
		sleep(ctx, time.Second)
	}
}

// consume reads one log stream; it returns true once the summary arrived.
func consume(r io.Reader, rd *wire.Reader, s *Spec, n *Node, mu *sync.Mutex, lastTS *time.Time, start time.Time) bool {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		ts, rest, ok := strings.Cut(line, " ")
		t, err := time.Parse(time.RFC3339Nano, ts)
		if !ok || err != nil {
			// Not a log line: the kubelet answers with an error text while
			// the log file does not exist yet. Reconnect.
			return false
		}
		*lastTS = t
		if !strings.HasPrefix(rest, "{") {
			continue // the probe's stderr, not a record
		}
		rec, err := rd.Line([]byte(rest))
		if err != nil {
			setErr(mu, n, err.Error())
			return true
		}
		if rec == nil {
			continue
		}
		mu.Lock()
		switch {
		case rec.Header != nil:
			n.Header = rec.Header
			if rec.Header.AttachWallNs > start.UnixNano() {
				n.Late = true
			}
		case rec.Delta != nil:
			n.Deltas = append(n.Deltas, rec.Delta)
		case rec.Cumulative != nil && rec.Kind == wire.KindSummary:
			n.Summary = rec.Cumulative
		case rec.Cumulative != nil:
			n.Checkpoint = rec.Cumulative
		}
		mu.Unlock()
		if rec.Header != nil && s.OnNodeHeader != nil {
			s.OnNodeHeader(n.Name, rec.Header)
		}
		if s.OnRecord != nil {
			s.OnRecord(n.Name, rec)
		}
		if rec.Header != nil && rec.Header.Error != "" {
			return true
		}
		if rec.Kind == wire.KindSummary {
			return true
		}
	}
	if errors.Is(sc.Err(), bufio.ErrTooLong) {
		setErr(mu, n, "a probe log line was longer than 1 MiB")
		return true
	}
	return false // EOF or a dropped connection: the caller reconnects
}

func setErr(mu *sync.Mutex, n *Node, msg string) {
	mu.Lock()
	defer mu.Unlock()
	if n.Err == "" {
		n.Err = msg
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func started(p *corev1.Pod) bool {
	for _, cs := range p.Status.ContainerStatuses {
		if cs.State.Running != nil || cs.State.Terminated != nil {
			return true
		}
	}
	return false
}

func waitingProblem(p *corev1.Pod) string {
	if p.Status.Phase == corev1.PodFailed {
		return "probe pod failed: " + p.Status.Reason + " " + p.Status.Message
	}
	for _, cs := range p.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil {
			switch w.Reason {
			case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError", "CreateContainerError":
				return fmt.Sprintf("probe pod: %s: %s", w.Reason, w.Message)
			}
		}
	}
	return ""
}

func terminated(p *corev1.Pod) string {
	for _, cs := range p.Status.ContainerStatuses {
		if t := cs.State.Terminated; t != nil {
			return fmt.Sprintf("exit %d %s %s", t.ExitCode, t.Reason, t.Message)
		}
	}
	return string(p.Status.Phase)
}

// jobFailure returns the Job's FailedCreate event message, if any.
func jobFailure(ctx context.Context, kc kubernetes.Interface, ns, job string) string {
	ev, err := kc.CoreV1().Events(ns).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.kind=Job,involvedObject.name=" + job,
	})
	if err != nil {
		return "(events unavailable)"
	}
	for i := len(ev.Items) - 1; i >= 0; i-- {
		if ev.Items[i].Reason == "FailedCreate" {
			return ev.Items[i].Message
		}
	}
	j, err := kc.BatchV1().Jobs(ns).Get(ctx, job, metav1.GetOptions{})
	if err == nil {
		for _, c := range j.Status.Conditions {
			if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
				return c.Reason + ": " + c.Message
			}
		}
	}
	return "no FailedCreate event"
}

// podGone reports whether a pod no longer exists. Errors other than
// NotFound say nothing, so they count as "still there".
func podGone(ctx context.Context, kc kubernetes.Interface, ns, name string) bool {
	_, err := kc.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	return apierrors.IsNotFound(err)
}
