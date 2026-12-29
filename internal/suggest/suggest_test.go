// SPDX-License-Identifier: GPL-3.0-or-later

package suggest

import (
	"testing"

	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

func TestGrid(t *testing.T) {
	g := Grid(500, 4000)
	if g[0] != 550 || g[len(g)-1] != 4000 {
		t.Fatalf("grid %v", g)
	}
	if Grid(550, 8000)[0] != 600 {
		t.Fatal("a limit on a 50m multiple must start one step above it")
	}
	big := Grid(500, 64000)
	if big[63] != 550+63*50 || big[64] != big[63]+250 || big[len(big)-1] != 64000 {
		t.Fatalf("coarse steps: %v", big[60:66])
	}
	if Grid(4000, 4000) != nil {
		t.Fatal("no grid when the limit ≥ node CPUs")
	}
	if g := Grid(3990, 4000); len(g) != 1 || g[0] != 4000 {
		t.Fatalf("grid %v", g)
	}
}

func TestVerdict(t *testing.T) {
	cases := []struct {
		req   int64
		share float64
		want  string
	}{
		{9999, 0.5, NotEnoughData},
		{10000, 0.10, Suspect},
		{10000, 0.099, Minor},
		{10000, 0.01, Minor},
		{10000, 0.009, Clear},
	}
	for _, c := range cases {
		if got := Verdict(c.req, c.share, 0.10); got != c.want {
			t.Fatalf("Verdict(%d, %v) = %s, want %s", c.req, c.share, got, c.want)
		}
	}
}

func TestSuggestPicksSmallestAndUsesNextLower(t *testing.T) {
	pods := []wire.Runs{
		{SumDNs: 1000, Grid: []wire.GridEntry{{MilliCPU: 550, SumDNs: 800}, {MilliCPU: 600, SumDNs: 400}, {MilliCPU: 2000, SumDNs: 0}}},
		// A smaller node: its grid ends at 1000m.
		{SumDNs: 1000, Grid: []wire.GridEntry{{MilliCPU: 550, SumDNs: 800}, {MilliCPU: 600, SumDNs: 300}, {MilliCPU: 1000, SumDNs: 100}}},
	}
	r := Suggest(0.30, 100e6, 0.10, pods)
	if r.CantTell || r.Suggested == nil {
		t.Fatalf("%+v", r)
	}
	// At 600m: (400+300)/2000 × 0.30 = 0.105 ≥ 0.10. At 1000m: pod 1 uses
	// its 600m entry (400), pod 2 its own (100): 500/2000 × 0.3 = 0.075.
	if r.Suggested.MilliCPU != 1000 {
		t.Fatalf("suggested %+v curve %+v", r.Suggested, r.Curve)
	}
	if got := r.Suggested.P99Ns; got < 77e6 || got > 78e6 {
		t.Fatalf("p99 %v, want 100 ms × (1 − 0.30 + 0.075)", got)
	}
}

func TestSuggestCantTell(t *testing.T) {
	r := Suggest(0.5, 1e8, 0.10, []wire.Runs{{SumDNs: 100, NoWaitSumDNs: 100, Grid: []wire.GridEntry{{MilliCPU: 600, SumDNs: 100}}}})
	if !r.CantTell || r.NoWaitShare != 1 {
		t.Fatalf("%+v", r)
	}
	if r := Suggest(0.5, 1e8, 0.1, []wire.Runs{{SumDNs: 100, NoGrid: true}}); !r.CantTell {
		t.Fatal("no grid anywhere")
	}
	if r := Suggest(0.5, 1e8, 0.1, nil); !r.CantTell {
		t.Fatal("no runs")
	}
}
