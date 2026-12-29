// SPDX-License-Identifier: GPL-3.0-or-later

package stats

import (
	"math/rand/v2"
	"testing"

	"github.com/shirzady1934/kubectl-throttle/internal/hist"
)

// pod makes blocks of n requests each, latencies around base with a tail.
func pod(rng *rand.Rand, name string, blocks, n int, baseMs, tailMs float64, trialTailMs float64) Pod {
	mk := func(tail float64) []*hist.H {
		out := make([]*hist.H, blocks)
		for b := range out {
			h := &hist.H{}
			for range n {
				v := baseMs * (0.8 + 0.4*rng.Float64())
				if rng.Float64() < 0.02 {
					v = tail * (0.9 + 0.2*rng.Float64())
				}
				h.AddBucket(hist.Bucket(uint64(v*1e6)), 1, 0)
			}
			out[b] = h
		}
		return out
	}
	return Pod{Name: name, Baseline: mk(tailMs), Trial: mk(trialTailMs)}
}

func TestDiDFindsEffect(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	var resized, control []Pod
	for i := range 3 {
		resized = append(resized, pod(rng, "r", 30, 500, 5, 100, 40))
		control = append(control, pod(rng, "c", 30, 500, 5, 100, 100))
		_ = i
	}
	r := DiD(resized, control, Options{Seed: 7, Resamples: 300})
	if r.Inconclusive || r.HighNs >= 0 || r.DiDNs > -40e6 {
		t.Fatalf("%+v", r)
	}
	if !r.FewPods {
		t.Fatal("3 pods per arm must warn")
	}
}

func TestDiDNoEffectIsInconclusive(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	var resized, control []Pod
	for range 3 {
		resized = append(resized, pod(rng, "r", 30, 500, 5, 100, 100))
		control = append(control, pod(rng, "c", 30, 500, 5, 100, 100))
	}
	r := DiD(resized, control, Options{Seed: 9, Resamples: 300})
	if !r.Inconclusive {
		t.Fatalf("A/A came out conclusive: %+v", r)
	}
}

func TestDiDGuards(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	one := []Pod{pod(rng, "a", 5, 10, 5, 50, 50)}
	if r := DiD(one, one, Options{Resamples: 10}); !r.Inconclusive {
		t.Fatal("one pod per arm")
	}
	small := []Pod{pod(rng, "a", 5, 10, 5, 50, 20), pod(rng, "b", 5, 10, 5, 50, 20)}
	if r := DiD(small, small, Options{Resamples: 10}); !r.Inconclusive || r.Requests[0] >= 10000 {
		t.Fatalf("few requests: %+v", r)
	}
	gaps := pod(rng, "g", 6, 10, 5, 50, 50)
	gaps.Trial[2] = nil
	if got := movingBlocks(rand.New(rand.NewPCG(1, 1)), gaps.Trial, 3); len(got) != 6 {
		t.Fatal("moving blocks keep the length")
	}
}
