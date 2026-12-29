// SPDX-License-Identifier: GPL-3.0-or-later

// Package stats computes the trial's difference-in-differences of p99 and
// its 95% interval with a two-level bootstrap: pods resampled within each
// arm, then a moving-block bootstrap of 10-second blocks within each pod.
package stats

import (
	"math"
	"math/rand/v2"
	"sort"

	"github.com/shirzady1934/kubectl-throttle/internal/hist"
)

// Pod holds one pod's per-block histograms for the two windows. A nil entry
// is a dropped block (missing line, lost corrections, late write): a gap.
type Pod struct {
	Name     string
	Baseline []*hist.H
	Trial    []*hist.H
}

// Options tune the bootstrap.
type Options struct {
	Resamples int     // default 2000
	BlockLen  int     // moving-block length in 10 s blocks, default 3
	Seed      uint64  // recorded in the output for reproduction
	Quantile  float64 // default 0.99
}

// Result is the trial's estimate.
type Result struct {
	DiDNs        float64  `json:"didNs"` // (resized − control) p99 in the trial minus the same in the baseline
	LowNs        float64  `json:"lowNs"`
	HighNs       float64  `json:"highNs"`
	Inconclusive bool     `json:"inconclusive"`
	Reason       string   `json:"reason,omitempty"`
	FewPods      bool     `json:"fewPods,omitempty"`
	Requests     [4]int64 `json:"requests"` // resized-baseline, resized-trial, control-baseline, control-trial
	Seed         uint64   `json:"seed"`
}

func merge(blocks []*hist.H) *hist.H {
	var out hist.H
	for _, b := range blocks {
		if b != nil {
			out.Add(b)
		}
	}
	return &out
}

func armP99(pods []Pod, trial bool, q float64) (float64, int64) {
	var all hist.H
	for _, p := range pods {
		if trial {
			all.Add(merge(p.Trial))
		} else {
			all.Add(merge(p.Baseline))
		}
	}
	return all.Quantile(q), all.Total()
}

func did(resized, control []Pod, q float64) float64 {
	rt, _ := armP99(resized, true, q)
	rb, _ := armP99(resized, false, q)
	ct, _ := armP99(control, true, q)
	cb, _ := armP99(control, false, q)
	return (rt - ct) - (rb - cb)
}

// DiD computes the estimate and interval.
func DiD(resized, control []Pod, opt Options) Result {
	if opt.Resamples == 0 {
		opt.Resamples = 2000
	}
	if opt.BlockLen == 0 {
		opt.BlockLen = 3
	}
	if opt.Quantile == 0 {
		opt.Quantile = 0.99
	}
	res := Result{Seed: opt.Seed}
	_, res.Requests[0] = armP99(resized, false, opt.Quantile)
	_, res.Requests[1] = armP99(resized, true, opt.Quantile)
	_, res.Requests[2] = armP99(control, false, opt.Quantile)
	_, res.Requests[3] = armP99(control, true, opt.Quantile)
	res.DiDNs = did(resized, control, opt.Quantile)
	if len(resized) < 2 || len(control) < 2 {
		res.Inconclusive = true
		res.Reason = "an arm has fewer than 2 pods"
		return res
	}
	res.FewPods = len(resized) < 4 || len(control) < 4
	for _, n := range res.Requests {
		if n < 10000 {
			res.Inconclusive = true
			res.Reason = "an arm has under 10,000 requests in a window"
		}
	}

	rng := rand.New(rand.NewPCG(opt.Seed, opt.Seed^0x9e3779b97f4a7c15))
	samples := make([]float64, 0, opt.Resamples)
	for i := 0; i < opt.Resamples; i++ {
		r := resampleArm(rng, resized, opt.BlockLen)
		c := resampleArm(rng, control, opt.BlockLen)
		samples = append(samples, did(r, c, opt.Quantile))
	}
	sort.Float64s(samples)
	lo := samples[int(0.025*float64(len(samples)))]
	hi := samples[int(math.Min(float64(len(samples)-1), 0.975*float64(len(samples))))]
	res.LowNs, res.HighNs = lo, hi
	if lo <= 0 && hi >= 0 {
		res.Inconclusive = true
		if res.Reason == "" {
			res.Reason = "the interval contains 0"
		}
	}
	return res
}

func resampleArm(rng *rand.Rand, pods []Pod, blockLen int) []Pod {
	out := make([]Pod, len(pods))
	for i := range pods {
		p := pods[rng.IntN(len(pods))]
		out[i] = Pod{Name: p.Name, Baseline: movingBlocks(rng, p.Baseline, blockLen), Trial: movingBlocks(rng, p.Trial, blockLen)}
	}
	return out
}

// movingBlocks draws runs of blockLen consecutive blocks with replacement
// until the original length is reached; gaps stay gaps.
func movingBlocks(rng *rand.Rand, blocks []*hist.H, l int) []*hist.H {
	n := len(blocks)
	if n == 0 {
		return nil
	}
	l = min(l, n)
	out := make([]*hist.H, 0, n)
	for len(out) < n {
		s := rng.IntN(n - l + 1)
		for j := s; j < s+l && len(out) < n; j++ {
			out = append(out, blocks[j])
		}
	}
	return out
}
