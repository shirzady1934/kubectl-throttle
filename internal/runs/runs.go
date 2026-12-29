// SPDX-License-Identifier: GPL-3.0-or-later

// Package runs rebuilds throttled runs from the probe's 10 ms samples of a
// container's throttle record and cpu.stat, and sums each run's predicted
// length over a grid of absolute limits (design: "Suggested limit").
package runs

import (
	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

// Closed is a run the kernel closed (the record's last-closed-run slot).
type Closed struct {
	Start, End int64
	MaxWait    uint32
	RunNo      uint32
}

// Sample is one 10 ms copy of a container's state.
type Sample struct {
	T          int64 // monotonic ns of the read
	UsageUs    int64 // cpu.stat usage_usec of the container
	Open       bool
	RunStart   int64
	RunNo      uint32
	MaxWait    uint32
	Events     uint64
	NThrottled uint32
	LastClosed Closed
}

// Config is fixed for a session.
type Config struct {
	TickNs       int64   // one scheduler tick; usage lower bounds divide by span + tick
	PeriodNs     int64   // cpu.max period
	CountStartNs int64   // runs are cut at the counting start
	CountStopNs  int64   // and at the counting stop (0: no stop)
	GridMilli    []int64 // absolute limits; nil means no grid (limit ≥ node CPUs)
	QueuedOnly   bool    // nohz_full CPUs without cfs_task_bw_constrained: no usage bounds
}

type run struct {
	no          uint32
	start       int64
	usageBefore int64
	first, last *Sample
	maxWait     uint32
	tripleBound float64
	window      []Sample // last three samples inside the run
}

// Tracker accumulates runs for one container.
type Tracker struct {
	cfg      Config
	prev     *Sample
	atStop   *Sample // the last sample at or before CountStopNs
	cur      *run
	lastNo   uint32 // highest run number finished or skipped
	hi       uint32 // highest run number seen; gaps above it are missed runs
	started  bool
	count    int64
	missed   int64
	sumD     int64
	noWaitD  int64
	gridSumD []int64
}

// New returns a Tracker.
func New(cfg Config) *Tracker {
	return &Tracker{cfg: cfg, gridSumD: make([]int64, len(cfg.GridMilli))}
}

// Add feeds the next sample.
func (t *Tracker) Add(s Sample) {
	if !t.started {
		t.started = true
		t.hi = s.LastClosed.RunNo
		if s.Open && s.RunNo > 0 {
			t.hi = max(t.hi, s.RunNo-1)
		}
		t.lastNo = t.hi
	}
	if s.T < t.cfg.CountStartNs {
		t.hi = max(t.hi, s.LastClosed.RunNo, s.RunNo)
		t.prev = &s
		if s.LastClosed.RunNo > t.lastNo && !s.Open {
			t.lastNo = s.LastClosed.RunNo // closed before the counting start
		}
		return
	}
	prev := t.prev
	t.prev = &s
	if t.cfg.CountStopNs > 0 && s.T <= t.cfg.CountStopNs {
		t.atStop = &s
	}

	// A run that closed since the last sample.
	if s.LastClosed.RunNo > t.lastNo {
		if t.cur != nil && t.cur.no == s.LastClosed.RunNo {
			t.finish(t.cur, s.LastClosed, s.UsageUs)
			t.cur = nil
		} else if t.cur == nil || t.cur.no != s.LastClosed.RunNo {
			// Opened and closed between two samples.
			t.note(s.LastClosed.RunNo)
			r := &run{no: s.LastClosed.RunNo, start: s.LastClosed.Start}
			if prev != nil {
				r.usageBefore = prev.UsageUs
			} else {
				r.usageBefore = s.UsageUs
			}
			t.finish(r, s.LastClosed, s.UsageUs)
		}
	}
	if !s.Open {
		return
	}
	if t.cur == nil || t.cur.no != s.RunNo {
		if t.cur != nil {
			// The tracked run closed and a new one opened between samples;
			// the slot only holds the newest close. Count it as missed.
			t.missed++
			t.cur = nil
		}
		if s.RunNo <= t.lastNo {
			return
		}
		if t.cfg.CountStopNs > 0 && s.RunStart >= t.cfg.CountStopNs {
			return // opened after the counting stop
		}
		r := &run{no: s.RunNo, start: max(s.RunStart, t.cfg.CountStartNs)}
		if prev != nil && prev.T >= t.cfg.CountStartNs {
			r.usageBefore = prev.UsageUs
		} else {
			r.usageBefore = s.UsageUs
		}
		t.note(s.RunNo)
		t.cur = r
	}
	r := t.cur
	r.maxWait = max(r.maxWait, s.MaxWait)
	if s.T >= r.start && (t.cfg.CountStopNs == 0 || s.T <= t.cfg.CountStopNs) {
		ss := s
		if r.first == nil {
			r.first = &ss
		}
		r.last = &ss
		r.window = append(r.window, s)
		if len(r.window) > 3 {
			r.window = r.window[1:]
		}
		if len(r.window) == 3 {
			a, c := r.window[0], r.window[2]
			if a.Events == c.Events && a.NThrottled == 0 && c.NThrottled == 0 {
				r.tripleBound = max(r.tripleBound, t.rate(c.UsageUs-a.UsageUs, c.T-a.T))
			}
		}
	}
}

// rate is a usage-based lower bound on CPUs: usage ÷ (span + one tick).
func (t *Tracker) rate(usageUs, spanNs int64) float64 {
	if usageUs <= 0 || spanNs <= 0 {
		return 0
	}
	return float64(usageUs*1000) / float64(spanNs+t.cfg.TickNs)
}

// note accounts for run n being seen; runs skipped since the last one seen
// opened and closed between two samples while another was tracked.
func (t *Tracker) note(n uint32) {
	if n > t.hi {
		t.missed += int64(n - t.hi - 1)
		t.hi = n
	}
}

func (t *Tracker) finish(r *run, c Closed, usageAfter int64) {
	t.lastNo = max(t.lastNo, c.RunNo)
	start := max(r.start, c.Start, t.cfg.CountStartNs)
	end := c.End
	if stop := t.cfg.CountStopNs; stop > 0 && end > stop {
		// Cut at the stop, and the usage with it: the samples go on past
		// the stop, and work done after it would inflate the run's work.
		if a := t.atStop; a != nil && a.T > start {
			end, usageAfter = a.T, a.UsageUs
		} else {
			// No sample inside the run before the stop: scale the work.
			usageAfter = r.usageBefore + (usageAfter-r.usageBefore)*(stop-start)/max(end-start, 1)
			end = stop
		}
	}
	d := end - start
	if d <= 0 {
		return
	}
	w := max(usageAfter-r.usageBefore, 0) // µs, outer delta: the conservative value
	wait := max(r.maxWait, c.MaxWait)
	p := float64(wait)
	if !t.cfg.QueuedOnly {
		if r.first != nil && r.last != nil && r.last.T > r.first.T {
			p = max(p, t.rate(r.last.UsageUs-r.first.UsageUs, r.last.T-r.first.T))
		}
		p = max(p, r.tripleBound)
	}
	t.count++
	t.sumD += d
	if wait == 0 {
		t.noWaitD += d
	}
	for i, milli := range t.cfg.GridMilli {
		t.gridSumD[i] += t.predict(d, w, wait, p, milli)
	}
}

// predict returns D′ for one run at a limit of milli millicores.
func (t *Tracker) predict(d, wUs int64, wait uint32, p float64, milli int64) int64 {
	if wait == 0 {
		return d // no waiting CPU at any sample: a deliberate, conservative floor
	}
	denom := min(float64(milli)/1000, p)
	if denom <= 0 {
		return d
	}
	dp := min(float64(wUs*1000)/denom, float64(d))
	if dp <= float64(t.cfg.PeriodNs) {
		return 0 // fits in one period: the run vanishes
	}
	return int64(dp)
}

// Summary returns the totals so far. A run still open counts up to the last
// sample (cut at the counting stop): a container throttled in every period
// stays in one run for the whole window. The tracker itself is not changed.
func (t *Tracker) Summary(pod, container string, lowConfidence bool) wire.Runs {
	if t.cur != nil && t.prev != nil {
		v := *t
		v.gridSumD = append([]int64(nil), t.gridSumD...)
		r := *t.cur
		v.finish(&r, Closed{RunNo: r.no, Start: r.start, End: t.prev.T, MaxWait: r.maxWait}, t.prev.UsageUs)
		t = &v
	}
	out := wire.Runs{
		Pod: pod, Container: container,
		Count: t.count, Missed: t.missed, SumDNs: t.sumD, NoWaitSumDNs: t.noWaitD,
		NoGrid: t.cfg.GridMilli == nil, LowConfidence: lowConfidence,
	}
	for i, m := range t.cfg.GridMilli {
		out.Grid = append(out.Grid, wire.GridEntry{MilliCPU: m, SumDNs: t.gridSumD[i]})
	}
	return out
}
