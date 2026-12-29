// SPDX-License-Identifier: GPL-3.0-or-later

package bpfload

import (
	"slices"
	"testing"

	"github.com/shirzady1934/kubectl-throttle/internal/bpfobj"
)

func TestAttachOrderUnthrottleBeforeThrottle(t *testing.T) {
	spec, err := bpfobj.LoadProbe()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range spec.Programs {
		names = append(names, n)
	}
	for i := 0; i < 20; i++ { // map order differs between runs
		got := attachOrder(names)
		if got[0] != "on_unthrottle_up_exit" || got[len(got)-1] != "on_throttle_down" {
			t.Fatalf("attach order %v", got)
		}
		if !slices.Equal(got, attachOrder(slices.Clone(got))) {
			t.Fatalf("order not stable: %v", got)
		}
		slices.Reverse(names)
	}
}
