// SPDX-License-Identifier: GPL-3.0-or-later

package observe

import (
	"testing"

	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

func TestNoQuota(t *testing.T) {
	h := func(ts ...wire.TargetStatus) map[string]*wire.Header {
		return map[string]*wire.Header{"n": {Targets: ts}}
	}
	if !noQuota(h(wire.TargetStatus{Found: true})) {
		t.Fatal("found, no quota")
	}
	if noQuota(h(wire.TargetStatus{Found: false})) {
		t.Fatal("a target the probe did not find says nothing about quotas")
	}
	if noQuota(h(wire.TargetStatus{Found: true, Quota: true})) || noQuota(h()) {
		t.Fatal("a quota, or no targets")
	}
	if noQuota(map[string]*wire.Header{"n": {Error: "EPERM"}}) {
		t.Fatal("a failed probe is not 'no quota'")
	}
}
