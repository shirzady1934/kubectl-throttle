// SPDX-License-Identifier: GPL-3.0-or-later

package runs

import (
	"testing"

	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

const ms = int64(1e6)

// feed builds samples every 10 ms from a step function of the record.
type sim struct {
	t       int64
	usageUs int64
}

func (m *sim) step(usageRateCPU float64, open bool, runNo uint32, start int64, maxWait uint32, nthr uint32, events uint64, closed Closed) Sample {
	m.t += 10 * ms
	m.usageUs += int64(usageRateCPU * 10_000)
	return Sample{T: m.t, UsageUs: m.usageUs, Open: open, RunNo: runNo, RunStart: start, MaxWait: maxWait,
		NThrottled: nthr, Events: events, LastClosed: closed}
}

func TestRunWithWaitingCPUsShrinksAtHigherLimit(t *testing.T) {
	// One 300 ms run doing 0.3 CPU-seconds, 2 CPUs waiting: at 2 CPUs it
	// needs 150 ms; the period is 100 ms, so it stays.
	tr := New(Config{TickNs: ms, PeriodNs: 100 * ms, GridMilli: []int64{1000, 2000, 4000}})
	m := &sim{}
	tr.Add(m.step(0, false, 0, 0, 0, 0, 0, Closed{}))
	start := m.t + 1
	var last Sample
	for i := 0; i < 30; i++ {
		last = m.step(1.0, true, 1, start, 2, 1, 1, Closed{})
		tr.Add(last)
	}
	end := m.t + 1
	tr.Add(m.step(0, false, 1, start, 2, 0, 1, Closed{Start: start, End: end, MaxWait: 2, RunNo: 1}))
	s := tr.Summary("p", "c", false)
	if s.Count != 1 || s.Missed != 0 {
		t.Fatalf("runs %+v", s)
	}
	if s.SumDNs != end-start {
		t.Fatalf("D = %d", s.SumDNs)
	}
	// P_run = max(mean usage ≈ 1 CPU, 2 waiting CPUs) = 2.
	// At 1 CPU: D' = W / 1 = 300 ms (capped at D); at 2 or 4 CPUs: 150 ms.
	if s.Grid[0].SumDNs < 290*ms || s.Grid[1].SumDNs > 160*ms || s.Grid[2].SumDNs != s.Grid[1].SumDNs {
		t.Fatalf("grid %+v", s.Grid)
	}
}

func TestRunWithNoWaitingCPUKeepsD(t *testing.T) {
	tr := New(Config{TickNs: ms, PeriodNs: 100 * ms, GridMilli: []int64{1000, 8000}})
	m := &sim{}
	tr.Add(m.step(0, false, 0, 0, 0, 0, 0, Closed{}))
	start := m.t + 1
	for i := 0; i < 20; i++ {
		tr.Add(m.step(0, true, 1, start, 0, 1, 1, Closed{}))
	}
	end := m.t
	tr.Add(m.step(0, false, 1, start, 0, 0, 1, Closed{Start: start, End: end, RunNo: 1}))
	s := tr.Summary("p", "c", false)
	if s.NoWaitSumDNs != s.SumDNs || s.Grid[1].SumDNs != s.SumDNs {
		t.Fatalf("blocked run must keep D' = D: %+v", s)
	}
}

func TestRunBetweenSamplesAndMissed(t *testing.T) {
	tr := New(Config{TickNs: ms, PeriodNs: 100 * ms, GridMilli: []int64{1000}})
	m := &sim{}
	tr.Add(m.step(0, false, 0, 0, 0, 0, 0, Closed{}))
	// Run 3 closed between samples; runs 1 and 2 were never seen.
	s := m.step(0.5, false, 3, 0, 0, 0, 3, Closed{Start: m.t + 1, End: m.t + 5*ms, MaxWait: 1, RunNo: 3})
	tr.Add(s)
	sum := tr.Summary("p", "c", false)
	if sum.Count != 1 || sum.Missed != 2 {
		t.Fatalf("%+v", sum)
	}
	// 5 ms fits in a period: vanishes at 1 CPU.
	if sum.Grid[0].SumDNs != 0 {
		t.Fatalf("grid %+v", sum.Grid)
	}
}

func TestCountingStartCutsRun(t *testing.T) {
	m := &sim{}
	tr := New(Config{TickNs: ms, PeriodNs: 100 * ms, CountStartNs: 55 * ms, GridMilli: []int64{2000}})
	start := int64(5 * ms)
	for i := 0; i < 10; i++ {
		tr.Add(m.step(1, true, 1, start, 1, 1, 1, Closed{}))
	}
	end := m.t
	tr.Add(m.step(0, false, 1, start, 1, 0, 1, Closed{Start: start, End: end, MaxWait: 1, RunNo: 1}))
	s := tr.Summary("p", "c", false)
	if s.SumDNs != end-55*ms {
		t.Fatalf("D %d, want cut at the counting start %d", s.SumDNs, end-55*ms)
	}
}

func TestQueuedOnlyIgnoresUsage(t *testing.T) {
	tr := New(Config{TickNs: ms, PeriodNs: 10 * ms, GridMilli: []int64{8000}, QueuedOnly: true})
	m := &sim{}
	tr.Add(m.step(0, false, 0, 0, 0, 0, 0, Closed{}))
	start := m.t + 1
	for i := 0; i < 10; i++ {
		tr.Add(m.step(4, true, 1, start, 1, 1, 1, Closed{}))
	}
	end := m.t
	tr.Add(m.step(0, false, 1, start, 1, 0, 1, Closed{Start: start, End: end, MaxWait: 1, RunNo: 1}))
	s := tr.Summary("p", "c", true)
	// P = 1 waiting CPU only, so W (0.4 CPU-s) / 1 caps at D.
	if s.Grid[0].SumDNs != s.SumDNs || !s.LowConfidence {
		t.Fatalf("%+v", s)
	}
}

func TestNoGrid(t *testing.T) {
	tr := New(Config{TickNs: ms, PeriodNs: 100 * ms})
	if s := tr.Summary("p", "c", false); !s.NoGrid || len(s.Grid) != 0 {
		t.Fatalf("%+v", s)
	}
}

// A container throttled in every period stays in one run for the whole
// window: the summary must count it, cut at the counting stop.
func TestOpenRunIsCountedUpToTheStop(t *testing.T) {
	tr := New(Config{TickNs: ms, PeriodNs: 100 * ms, CountStopNs: 250 * ms, GridMilli: []int64{1000}})
	m := &sim{}
	tr.Add(m.step(0, false, 0, 0, 0, 0, 0, Closed{}))
	start := m.t + 1
	for i := 0; i < 40; i++ { // samples to 410 ms, past the stop
		tr.Add(m.step(0.3, true, 1, start, 1, 1, uint64(i+1), Closed{}))
	}
	s := tr.Summary("p", "c", false)
	if s.Count != 1 || s.SumDNs != 250*ms-start {
		t.Fatalf("open run: count %d, D %d (want 1, %d)", s.Count, s.SumDNs, 250*ms-start)
	}
	// Summary is a view: asking again gives the same totals.
	if s2 := tr.Summary("p", "c", false); s2.Count != 1 || s2.SumDNs != s.SumDNs {
		t.Fatalf("second summary %+v", s2)
	}
}

// Work done after the counting stop must not count toward a run cut there:
// one run at 1 CPU with 2 CPUs waiting, stop at 500 ms, samples to 1010 ms.
// At 2 CPUs the work inside the cut run needs half its length.
func TestCutRunLeavesOutWorkAfterTheStop(t *testing.T) {
	tr := New(Config{TickNs: ms, PeriodNs: 100 * ms, CountStopNs: 500 * ms, GridMilli: []int64{2000}})
	m := &sim{}
	tr.Add(m.step(0, false, 0, 0, 0, 0, 0, Closed{}))
	start := m.t + 1
	for i := 0; i < 100; i++ {
		tr.Add(m.step(1.0, true, 1, start, 2, 1, 1, Closed{}))
	}
	check := func(what string, s wire.Runs) {
		t.Helper()
		if s.Count != 1 || s.SumDNs <= 0 {
			t.Fatalf("%s: %+v", what, s)
		}
		if g, half := s.Grid[0].SumDNs, s.SumDNs/2; g < half-15*ms || g > half+15*ms {
			t.Fatalf("%s: D %d, D' at 2 CPUs %d (want about %d)", what, s.SumDNs, g, half)
		}
	}
	check("open", tr.Summary("p", "c", false))
	tr.Add(m.step(0, false, 1, start, 2, 0, 1, Closed{Start: start, End: m.t + 1, MaxWait: 2, RunNo: 1}))
	check("closed", tr.Summary("p", "c", false))
}
