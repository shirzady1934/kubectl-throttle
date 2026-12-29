// SPDX-License-Identifier: GPL-3.0-or-later

// Package suggest builds the grid of absolute limits, sums the probes'
// per-run predictions over it, and picks the suggested limit and the
// verdict (design: "Report" and "Suggested limit").
package suggest

import (
	"sort"

	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

// Step sizes of the grid.
const (
	FineStep   = 50
	FineCount  = 64
	CoarseStep = 250
)

// Grid returns the absolute limits (millicores) for a node: from the first
// multiple of 50m above the largest current limit, 64 steps of 50m, then
// steps of 250m, always ending at the node's CPU count. It returns nil when
// the node has no more CPUs than the limit already allows.
func Grid(maxCurrentMilli, nodeMilli int64) []int64 {
	if nodeMilli <= maxCurrentMilli {
		return nil
	}
	start := (maxCurrentMilli/FineStep + 1) * FineStep
	var out []int64
	v := start
	for i := 0; i < FineCount && v < nodeMilli; i++ {
		out = append(out, v)
		v += FineStep
	}
	if len(out) > 0 {
		v = out[len(out)-1] + CoarseStep
	}
	for ; v < nodeMilli; v += CoarseStep {
		out = append(out, v)
	}
	return append(out, nodeMilli)
}

// Verdict names.
const (
	NotEnoughData = "not enough data"
	Suspect       = "suspect"
	Minor         = "minor"
	Clear         = "clear"
)

// MinRequests is the floor for a verdict: 10,000 requests puts 100 above p99.
const MinRequests = 10000

// Verdict returns the verdict for a share, in the design's order.
func Verdict(requests int64, share, maxShare float64) string {
	switch {
	case requests < MinRequests:
		return NotEnoughData
	case share >= maxShare:
		return Suspect
	case share >= 0.01:
		return Minor
	default:
		return Clear
	}
}

// Prediction is the estimate at one limit.
type Prediction struct {
	MilliCPU int64   `json:"milliCPU"`
	Share    float64 `json:"share"`
	P99Ns    float64 `json:"p99Ns"`
}

// Result is the suggestion for one container.
type Result struct {
	CantTell      bool         `json:"cantTell"`
	Reason        string       `json:"reason,omitempty"`
	Suggested     *Prediction  `json:"suggested,omitempty"`
	NoWaitShare   float64      `json:"noWaitShare"` // share of ΣD from runs with no waiting CPU
	LowConfidence bool         `json:"lowConfidence,omitempty"`
	Curve         []Prediction `json:"curve,omitempty"`
}

// Suggest sums the per-pod run summaries of one container and picks the
// smallest grid value whose predicted share is under maxShare.
func Suggest(share, p99Ns, maxShare float64, pods []wire.Runs) Result {
	var res Result
	var sumD, noWaitD int64
	values := map[int64]bool{}
	for _, r := range pods {
		sumD += r.SumDNs
		noWaitD += r.NoWaitSumDNs
		res.LowConfidence = res.LowConfidence || r.LowConfidence
		for _, g := range r.Grid {
			values[g.MilliCPU] = true
		}
	}
	if sumD == 0 {
		res.CantTell = true
		res.Reason = "no throttled runs were measured"
		return res
	}
	res.NoWaitShare = float64(noWaitD) / float64(sumD)
	if len(values) == 0 {
		res.CantTell = true
		res.Reason = "the limit is already at or above every node's CPU count"
		return res
	}
	grid := make([]int64, 0, len(values))
	for v := range values {
		grid = append(grid, v)
	}
	sort.Slice(grid, func(i, j int) bool { return grid[i] < grid[j] })
	for _, l := range grid {
		var sumDp int64
		for _, r := range pods {
			sumDp += at(r, l)
		}
		ps := share * float64(sumDp) / float64(sumD)
		p := Prediction{MilliCPU: l, Share: ps, P99Ns: p99Ns * (1 - share + ps)}
		res.Curve = append(res.Curve, p)
		if res.Suggested == nil && ps < maxShare {
			pp := p
			res.Suggested = &pp
		}
	}
	if res.Suggested == nil {
		res.CantTell = true
		res.Reason = "no limit up to the measured parallelism reaches the target; run trial"
	}
	return res
}

// at returns a pod's ΣD′ at limit l: its own entry, else its next-lower entry
// (conservative, since D′ does not grow with the limit), else its last entry
// above its node's CPU count; a pod without a grid adds its ΣD.
func at(r wire.Runs, l int64) int64 {
	if r.NoGrid || len(r.Grid) == 0 {
		return r.SumDNs
	}
	best := int64(-1)
	for _, g := range r.Grid {
		if g.MilliCPU <= l {
			best = g.SumDNs
		}
	}
	if best < 0 {
		return r.SumDNs // below the pod's first entry: as today
	}
	return best
}
