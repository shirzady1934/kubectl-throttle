// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import "testing"

func TestStuckRun(t *testing.T) {
	cases := []struct {
		name       string
		open       bool
		nthr       uint32
		ev, lastEv uint64
		periods    int64
		checked    bool
		want       bool
	}{
		{"bit left set, nothing throttles", true, 1, 40, 40, 0, true, true},
		{"really throttled: new events", true, 1, 41, 40, 0, true, false},
		{"really throttled: cpu.stat counts", true, 1, 40, 40, 5, true, false},
		{"run closing (no CPU throttled)", true, 0, 40, 40, 0, true, false},
		{"no run", false, 0, 40, 40, 0, true, false},
		{"first check", true, 1, 40, 0, 0, false, false},
	}
	for _, c := range cases {
		if got := stuckRun(c.open, c.nthr, c.ev, c.lastEv, c.periods, c.checked); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
	if got := setCPUs([16]uint64{1 << 3, 1}); len(got) != 2 || got[0] != 3 || got[1] != 64 {
		t.Errorf("setCPUs %v", got)
	}
}
