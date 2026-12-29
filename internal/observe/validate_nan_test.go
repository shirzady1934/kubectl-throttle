// SPDX-License-Identifier: GPL-3.0-or-later

package observe

import (
	"math"
	"strings"
	"testing"
)

// NaN passes both "< 0.01" and "> 1"; it must still be refused.
func TestMaxShareNaNIsRefused(t *testing.T) {
	o := Options{MaxShare: math.NaN()}
	if err := o.Validate(); err == nil || !strings.Contains(err.Error(), "--max-share") {
		t.Fatalf("Validate: %v", err)
	}
}
