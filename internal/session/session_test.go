// SPDX-License-Identifier: GPL-3.0-or-later

package session

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/shirzady1934/kubectl-throttle/internal/probeenv"
	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

func TestTimesAndFill(t *testing.T) {
	a := time.Unix(1000, 0)
	s := &Spec{ID: "x", Anchor: a, Window: 5 * time.Minute, MaxRequest: 30 * time.Second,
		Configs: map[string]*probeenv.Config{"n": {Node: "n"}}}
	s.Fill()
	start, stop, end := s.Times()
	if !start.Equal(a.Add(2*time.Minute)) || !stop.Equal(start.Add(4*time.Minute+30*time.Second)) || !end.Equal(start.Add(5*time.Minute)) {
		t.Fatal("times")
	}
	c := s.Configs["n"]
	if c.Session != "x" || c.BlockNs != int64(10*time.Second) || c.CountStartWall != start.UnixNano() ||
		c.CountStopWall != stop.UnixNano() || c.EndWallNs != end.UnixNano() || c.MaxRequestNs != int64(30*time.Second) {
		t.Fatalf("Fill: %+v", c)
	}
	s.Extra = time.Minute
	_, stop2, end2 := s.Times()
	if !stop2.Equal(end2.Add(-30 * time.Second)) {
		t.Fatal("new windows stop max-request before the end, the extension included")
	}
	s.Extra = 0
	if s.Deadline() != int64((2*time.Minute + 5*time.Minute + time.Minute).Seconds()) {
		t.Fatal("deadline")
	}
}

func TestConsumeSkipsErrorTextAndMarksLate(t *testing.T) {
	start := time.Unix(2000, 0)
	logs := "failed to try resolving symlinks in path\n" +
		"2026-01-01T00:00:00.5Z " + `{"kind":"header","schema":1,"attachWallNs":` + "3000000000000" + "}\n"
	n := &Node{}
	var mu sync.Mutex
	var last time.Time
	done := consume(strings.NewReader(logs), wire.NewReader(), &Spec{}, n, &mu, &last, start)
	if done || n.Header != nil {
		t.Fatal("the error text must end the stream for a reconnect, not be parsed")
	}
	logs = "2026-01-01T00:00:00.5Z " + `{"kind":"header","schema":1,"attachWallNs":3000000000000}` + "\n" +
		"2026-01-01T00:00:00.6Z probe: some stderr text\n" +
		"2026-01-01T00:00:01Z " + `{"kind":"summary","seq":1,"final":true}` + "\n"
	done = consume(strings.NewReader(logs), wire.NewReader(), &Spec{}, n, &mu, &last, start)
	if !done || n.Header == nil || !n.Late || n.Summary == nil || n.Covered() {
		t.Fatalf("%+v", n)
	}
}

func TestConsumeReconnectsOnDroppedStream(t *testing.T) {
	n := &Node{}
	var mu sync.Mutex
	var last time.Time
	r := io.MultiReader(strings.NewReader("2026-01-01T00:00:00Z "+`{"kind":"header","schema":1}`+"\n"), errReader{})
	if done := consume(r, wire.NewReader(), &Spec{}, n, &mu, &last, time.Unix(0, 0)); done || n.Err != "" {
		t.Fatalf("a dropped stream must reconnect, not fail the node: done=%v err=%q", done, n.Err)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// A log request can return 404 while the kubelet restarts; the pod itself is
// still there, so the node must not be given up.
func TestPodGone(t *testing.T) {
	kc := fake.NewSimpleClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "kt"}})
	if podGone(context.Background(), kc, "kt", "p") {
		t.Fatal("an existing pod reported gone")
	}
	if !podGone(context.Background(), kc, "kt", "other") {
		t.Fatal("a missing pod reported present")
	}
	kc.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	if podGone(context.Background(), kc, "kt", "p") {
		t.Fatal("a transient error reported as gone")
	}
}
