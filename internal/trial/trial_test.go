// SPDX-License-Identifier: GPL-3.0-or-later

package trial

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/shirzady1934/kubectl-throttle/internal/hist"
	"github.com/shirzady1934/kubectl-throttle/internal/lease"
	"github.com/shirzady1934/kubectl-throttle/internal/session"
	"github.com/shirzady1934/kubectl-throttle/internal/stats"
	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

func readyPod(name, node string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

func TestDrawArmsSeededAndOdd(t *testing.T) {
	pods := []corev1.Pod{readyPod("a", "n"), readyPod("b", "n"), readyPod("c", "n"), readyPod("d", "n"), readyPod("e", "n")}
	a1 := drawArms(pods, 7)
	a2 := drawArms(pods, 7)
	if len(a1.resized) != 2 || len(a1.control) != 3 {
		t.Fatalf("odd count: %d/%d", len(a1.resized), len(a1.control))
	}
	for i := range a1.resized {
		if a1.resized[i].Name != a2.resized[i].Name {
			t.Fatal("same seed, different arms")
		}
	}
}

func TestPatchBody(t *testing.T) {
	req := resource.MustParse("2")
	b, err := patchFor("app", resource.MustParse("2"), &req)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	want := `{"spec":{"containers":[{"name":"app","resources":{"limits":{"cpu":"2"},"requests":{"cpu":"2"}}}]}}`
	if string(b) != want {
		t.Fatalf("%s", b)
	}
}

func TestRoundUp(t *testing.T) {
	if roundUp(61*time.Second, BlockLen) != 70*time.Second || roundUp(60*time.Second, BlockLen) != 60*time.Second {
		t.Fatal("round up")
	}
}

func TestProbeRefusals(t *testing.T) {
	start := time.Unix(100, 0)
	a := arms{resized: []corev1.Pod{readyPod("r1", "n1"), readyPod("r2", "n2")}, control: []corev1.Pod{readyPod("c1", "n1"), readyPod("c2", "n3")}}
	h := map[string]*wire.Header{
		"n1": {AttachWallNs: 1, Targets: []wire.TargetStatus{{Pod: "r1", Container: "app", Found: true, Quota: true}, {Pod: "c1", Container: "app"}}},
		"n3": {AttachWallNs: start.UnixNano() + 1, Targets: []wire.TargetStatus{{Pod: "c2", Container: "app", Found: true, Quota: true}}},
	}
	why, left := probeRefusals(h, start, "app", &a)
	// r2: node n2 sent nothing; c1: not found; c2: its probe attached late.
	if why != "" || len(left) != 3 || len(a.resized) != 1 || len(a.control) != 0 {
		t.Fatalf("why %q left %v", why, left)
	}
	h["n1"].Targets[0].Exclusive = true
	if why, _ := probeRefusals(h, start, "app", &a); why == "" {
		t.Fatal("exclusive CPUs must refuse")
	}
}

// unmarked names a resized pod whose cpu.max mark the fixture leaves out.
var unmarked string

// transition, when set, is the resized pods' latency in the block right
// after the mark (a backlog from the old limit draining).
var transition time.Duration

// node builds a probe's deltas: per pod, n requests per block at latency lat.
func node(pods []string, blocks int, mark int64, before, after time.Duration) *session.Node {
	n := &session.Node{Header: &wire.Header{}, Summary: &wire.Cumulative{Final: true}}
	for b := 0; b < blocks; b++ {
		d := &wire.Delta{Block: int64(b)}
		for _, p := range pods {
			lat := before
			if int64(b) > mark && p[0] == 'r' {
				lat = after
				if int64(b) == mark+1 && transition > 0 {
					lat = transition
				}
			}
			var h hist.H
			h.AddBucket(hist.Bucket(uint64(lat)), 3000, 0)
			h.AddBucket(hist.Bucket(uint64(lat*3)), 40, 0)
			d.Hists = append(d.Hists, wire.KeyHist{Key: wire.Key{Pod: p, Container: "app", Port: 80}, Buckets: h.Sparse()})
		}
		if int64(b) == mark {
			for _, p := range pods {
				if p[0] == 'r' && p != unmarked {
					d.Marks = append(d.Marks, wire.Mark{Pod: p, Container: "app", Block: mark})
				}
			}
		}
		n.Deltas = append(n.Deltas, d)
	}
	return n
}

func TestAnalyseFindsEffect(t *testing.T) {
	a := arms{resized: []corev1.Pod{readyPod("r1", "n1"), readyPod("r2", "n1")}, control: []corev1.Pod{readyPod("c1", "n1"), readyPod("c2", "n1")}}
	nodes := map[string]*session.Node{"n1": node([]string{"r1", "r2", "c1", "c2"}, 40, 15, 100*time.Millisecond, 20*time.Millisecond)}
	o := Options{Container: "app", Baseline: 2 * time.Minute, For: 3 * time.Minute, Seed: 3}
	res := &Result{}
	analyse(nodes, a, o, res)
	if res.Stats.Inconclusive || res.Stats.DiDNs > -100e6 {
		t.Fatalf("%+v", res.Stats)
	}
}

// The block after the mark is the transition, not the new steady state.
func TestAnalyseSkipsTheTransition(t *testing.T) {
	transition = 2 * time.Second
	defer func() { transition = 0 }()
	a := arms{resized: []corev1.Pod{readyPod("r1", "n1"), readyPod("r2", "n1")}, control: []corev1.Pod{readyPod("c1", "n1"), readyPod("c2", "n1")}}
	nodes := map[string]*session.Node{"n1": node([]string{"r1", "r2", "c1", "c2"}, 40, 15, 100*time.Millisecond, 20*time.Millisecond)}
	res := &Result{}
	analyse(nodes, a, Options{Container: "app", Baseline: 2 * time.Minute, For: 3 * time.Minute, Seed: 3}, res)
	if res.Stats.Inconclusive || res.Stats.DiDNs > -100e6 {
		t.Fatalf("the transition block counted: %+v", res.Stats)
	}
}

func TestShiftCheck(t *testing.T) {
	blocks := func(n int, per int64) []*hist.H {
		var out []*hist.H
		for range n {
			h := &hist.H{}
			h.AddBucket(10, per, 0)
			out = append(out, h)
		}
		return out
	}
	arm := func(base, trial []*hist.H) []stats.Pod {
		return []stats.Pod{{Name: "a", Baseline: base, Trial: trial}, {Name: "b", Baseline: base, Trial: trial}}
	}
	cases := []struct {
		name     string
		r, c     []stats.Pod
		wantNote bool
	}{
		{"traffic moved to the resized arm", arm(blocks(12, 100), blocks(18, 115)), arm(blocks(12, 100), blocks(18, 85)), true},
		{"the whole load rose 20%", arm(blocks(12, 100), blocks(18, 120)), arm(blocks(12, 100), blocks(18, 120)), false},
		{"two gap blocks on a control node", arm(blocks(12, 100), blocks(18, 100)), arm(blocks(12, 100), append(blocks(16, 100), nil, nil)), false},
	}
	for _, c := range cases {
		res := &Result{}
		shiftCheck(res, c.r, c.c)
		if got := len(res.Notes) == 1; got != c.wantNote {
			t.Errorf("%s: notes %q", c.name, res.Notes)
		}
	}
}

// A resized pod whose resize no probe saw may still have run at the old
// limit in the trial window.
func TestAnalyseLostMark(t *testing.T) {
	unmarked = "r2"
	defer func() { unmarked = "" }()
	a := arms{resized: []corev1.Pod{readyPod("r1", "n1"), readyPod("r2", "n1")}, control: []corev1.Pod{readyPod("c1", "n1"), readyPod("c2", "n1")}}
	nodes := map[string]*session.Node{"n1": node([]string{"r1", "r2", "c1", "c2"}, 40, 15, 100*time.Millisecond, 20*time.Millisecond)}
	res := &Result{}
	analyse(nodes, a, Options{Container: "app", Baseline: 2 * time.Minute, For: 3 * time.Minute, Seed: 3}, res)
	if !res.Stats.Inconclusive || !strings.Contains(res.Stats.Reason, "r2") {
		t.Fatalf("%+v", res.Stats)
	}
}

func TestAnalyseNoMark(t *testing.T) {
	a := arms{resized: []corev1.Pod{readyPod("r1", "n1")}, control: []corev1.Pod{readyPod("c1", "n1")}}
	nodes := map[string]*session.Node{"n1": node([]string{"r1", "c1"}, 5, 99, time.Millisecond, time.Millisecond)}
	res := &Result{}
	analyse(nodes, a, Options{Container: "app", Baseline: time.Minute, For: time.Minute}, res)
	if !res.Stats.Inconclusive {
		t.Fatal("no mark must be inconclusive")
	}
	_ = fmt.Sprint
}

func TestAnalyseLostPodIsInconclusive(t *testing.T) {
	a := arms{resized: []corev1.Pod{readyPod("r1", "n1"), readyPod("r2", "n2")}, control: []corev1.Pod{readyPod("c1", "n1"), readyPod("c2", "n1")}}
	nodes := map[string]*session.Node{
		"n1": node([]string{"r1", "c1", "c2"}, 40, 15, 100*time.Millisecond, 20*time.Millisecond),
		"n2": {Err: "probe died"},
	}
	res := &Result{}
	analyse(nodes, a, Options{Container: "app", Baseline: 2 * time.Minute, For: 3 * time.Minute, Seed: 1}, res)
	if !res.Stats.Inconclusive || res.Stats.Reason != "an arm lost a pod" || len(res.LeftOut) != 1 {
		t.Fatalf("%+v %v", res.Stats, res.LeftOut)
	}
}

func TestPickGapForMissingLine(t *testing.T) {
	seen := map[int64]bool{1: true}
	if pick(nil, seen, nil, 2) != nil {
		t.Fatal("a block whose line never arrived must be a gap")
	}
	if h := pick(nil, seen, nil, 1); h == nil || h.Total() != 0 {
		t.Fatal("an arrived block without requests is empty, not a gap")
	}
	if pick(nil, seen, map[int64]bool{1: true}, 1) != nil {
		t.Fatal("a flagged block is a gap")
	}
}

func TestRevertKeepsRecordOnError(t *testing.T) {
	kc := fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "u"}})
	kc.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewTooManyRequests("slow down", 1)
	})
	rec := &lease.Record{Namespace: "ns", Pods: []lease.PodRecord{{Name: "p", UID: "u", Resized: true, OrigLimit: "300m", Container: "app"}}}
	var log bytes.Buffer
	if failed := revert(context.Background(), kc, rec, &log); len(failed) != 1 {
		t.Fatal("an API error must not count as 'pod gone'")
	}
	kc2 := fake.NewClientset()
	if failed := revert(context.Background(), kc2, rec, &log); len(failed) != 0 {
		t.Fatal("a pod that is gone needs no revert")
	}
}

func TestRestartedPodIsLost(t *testing.T) {
	a := arms{resized: []corev1.Pod{readyPod("r1", "n1"), readyPod("r2", "n1")}, control: []corev1.Pod{readyPod("c1", "n1"), readyPod("c2", "n1")}}
	n := node([]string{"r1", "r2", "c1", "c2"}, 40, 15, 100*time.Millisecond, 20*time.Millisecond)
	n.Summary.Coverage = []wire.Coverage{{Pod: "r2", Container: "app", Restarted: true}}
	res := &Result{}
	analyse(map[string]*session.Node{"n1": n}, a, Options{Container: "app", Baseline: 2 * time.Minute, For: 3 * time.Minute, Seed: 1}, res)
	if !res.Stats.Inconclusive || res.Stats.Reason != "an arm lost a pod" {
		t.Fatalf("%+v", res.Stats)
	}
}

func TestReplacedPod(t *testing.T) {
	r1 := readyPod("r1", "n1")
	r1.UID = "a"
	a := arms{resized: []corev1.Pod{r1}}
	now := readyPod("r1", "n1")
	now.UID = "b"
	if replaced(a, []corev1.Pod{now}) != "r1" || replaced(a, []corev1.Pod{r1}) != "" {
		t.Fatal("replaced")
	}
}

func TestGapCheck(t *testing.T) {
	pod := func(n string) corev1.Pod { return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: n}} }
	a := arms{resized: []corev1.Pod{pod("r1"), pod("r2")}, control: []corev1.Pod{pod("c1"), pod("c2")}}
	reqs := map[string]int64{"r1": 5000, "r2": 5000, "c1": 5000, "c2": 5000}
	res := &Result{}
	gapCheck(res, a, map[string]int64{}, reqs)
	if res.Stats.Inconclusive || len(res.Notes) != 0 {
		t.Fatalf("no gaps: %+v", res)
	}
	gapCheck(res, a, map[string]int64{"r1": 10, "c2": 20}, reqs)
	if res.Stats.Inconclusive || len(res.Notes) != 1 {
		t.Fatalf("0.2%% gaps must only add a note: %+v", res)
	}
	res = &Result{}
	gapCheck(res, a, map[string]int64{"c1": 200}, reqs)
	if !res.Stats.Inconclusive || !strings.Contains(res.Stats.Reason, "hook gaps") {
		t.Fatalf("2%% of the control arm left out must be inconclusive: %+v", res.Stats)
	}
	// The share is over the whole session: the trial blocks alone hold
	// fewer requests, which would overstate it.
	res = &Result{}
	res.Stats.Requests = [4]int64{500, 500, 500, 500}
	gapCheck(res, a, map[string]int64{"c1": 50}, reqs)
	if res.Stats.Inconclusive {
		t.Fatalf("0.5%% of the session's requests must only add a note: %+v", res.Stats)
	}
}
