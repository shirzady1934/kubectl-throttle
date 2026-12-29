// SPDX-License-Identifier: GPL-3.0-or-later

package hist

import (
	"math"
	"testing"
)

// bucketRef is a direct transcription of bucket_of/fls64 in probe.bpf.c.
func bucketRef(ns uint64) int {
	us := ns / 1000
	if us == 0 {
		return 0
	}
	fls := func(v uint64) uint32 {
		var n uint32
		if v >= 1<<32 {
			n += 32
			v >>= 32
		}
		if v >= 1<<16 {
			n += 16
			v >>= 16
		}
		if v >= 1<<8 {
			n += 8
			v >>= 8
		}
		if v >= 1<<4 {
			n += 4
			v >>= 4
		}
		if v >= 1<<2 {
			n += 2
			v >>= 2
		}
		if v >= 1<<1 {
			n++
			v >>= 1
		}
		return n + uint32(v)
	}
	e := fls(us) - 1
	if e >= 27 {
		return NBuckets - 1
	}
	sub := ((us - (1 << e)) << 5) >> e
	return int(e)*32 + int(sub)
}

func TestBucketMatchesKernel(t *testing.T) {
	vals := []uint64{0, 1, 999, 1000, 1999, 2000, 31000, 32000, 33000, 1e6, 1e9, 30e9, 120e9, 134e9, 135e9, 1 << 62}
	for v := uint64(1000); v < 1<<40; v = v*3/2 + 7 {
		vals = append(vals, v, v+1, v-1)
	}
	for _, v := range vals {
		if got, want := Bucket(v), bucketRef(v); got != want {
			t.Fatalf("Bucket(%d) = %d, kernel gives %d", v, got, want)
		}
	}
}

func TestBucketRange(t *testing.T) {
	if NBuckets != 864 {
		t.Fatalf("NBuckets = %d", NBuckets)
	}
	if b := Bucket(120e9); b >= NBuckets-1 {
		t.Fatalf("120 s falls in the clamp bucket %d", b)
	}
	prev := -1
	for us := uint64(1); us < 1<<27; us = us*101/100 + 1 {
		b := Bucket(us * 1000)
		if b < prev {
			t.Fatalf("not monotone at %d µs", us)
		}
		prev = b
		lo := Lower(b)
		if float64(us) < lo-1e-9 {
			t.Fatalf("%d µs below its bucket's lower edge %f", us, lo)
		}
		hi := Lower(b) + math.Ldexp(1, b/Sub)/Sub
		if float64(us) >= hi+1e-9 && b%Sub != Sub-1 && us >= 32 {
			t.Fatalf("%d µs above bucket %d upper edge %f", us, b, hi)
		}
	}
}

func TestMidpointError(t *testing.T) {
	for us := uint64(32); us < 1<<26; us = us*13/10 + 1 {
		b := Bucket(us * 1000)
		m := Midpoint(b) / 1000
		if rel := math.Abs(m-float64(us)) / float64(us); rel > 1.0/64+1e-9 {
			t.Fatalf("%d µs: midpoint %f off by %.4f", us, m, rel)
		}
	}
}

func TestQuantileAndShare(t *testing.T) {
	var h H
	// 990 requests at 1 ms without exposure, 10 at 100 ms with 40 ms each.
	h.AddBucket(Bucket(1e6), 990, 0)
	b := Bucket(100e6)
	h.AddBucket(b, 10, 10*40e6)
	if got := h.QuantileBucket(0.99); got != Bucket(1e6) {
		t.Fatalf("p99 bucket %d", got)
	}
	if got := h.QuantileBucket(0.995); got != b {
		t.Fatalf("p99.5 bucket %d, want %d", got, b)
	}
	s := h.Share(0.995)
	if math.Abs(s-0.4) > 0.02 {
		t.Fatalf("share %f, want about 0.4", s)
	}
	var empty H
	if empty.QuantileBucket(0.99) != -1 || empty.Share(0.99) != 0 {
		t.Fatal("empty histogram")
	}
}

func TestShareClamped(t *testing.T) {
	var h H
	h.AddBucket(Bucket(1e6), 1, 5e6) // exposure larger than latency
	if s := h.Share(0.5); s != 1 {
		t.Fatalf("share %f not clamped", s)
	}
}

func TestSparseRoundTripAndClamp(t *testing.T) {
	var h H
	h.AddBucket(3, 2, 100)
	h.AddBucket(700, -1, -5)
	var g H
	g.FromSparse(h.Sparse())
	if g != h {
		t.Fatal("round trip")
	}
	if n := g.Clamp(); n != 1 || g.Count[700] != 0 || g.Exposure[700] != 0 {
		t.Fatalf("clamp changed %d", n)
	}
	if g.Total() != 2 {
		t.Fatal("total")
	}
}
