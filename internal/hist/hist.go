// SPDX-License-Identifier: GPL-3.0-or-later

// Package hist is the latency histogram shared by the probe and the CLI:
// 32 log-linear sub-buckets per power of two of microseconds, from 1 µs to
// 2^27 µs (about 134 s). Bucket must match bucket_of in bpf/probe.bpf.c.
package hist

import (
	"math"
	"math/bits"
)

const (
	SubBits  = 5
	Sub      = 1 << SubBits
	Powers   = 27
	NBuckets = Powers * Sub // 864
)

// Bucket returns the bucket of a latency in nanoseconds.
func Bucket(ns uint64) int {
	us := ns / 1000
	if us == 0 {
		return 0
	}
	e := 63 - bits.LeadingZeros64(us)
	if e >= Powers {
		return NBuckets - 1
	}
	sub := ((us - (1 << e)) << SubBits) >> e
	return e*Sub + int(sub)
}

// Lower returns the lower edge of bucket b in microseconds.
func Lower(b int) float64 {
	e := b / Sub
	s := b % Sub
	base := math.Ldexp(1, e)
	return base + base*float64(s)/Sub
}

// Midpoint returns the middle of bucket b in nanoseconds. Bucket 0 also
// holds latencies under 1 µs; its midpoint is taken as 1.5 µs like the rest
// of the [1 µs, 2 µs) power.
func Midpoint(b int) float64 {
	e := b / Sub
	width := math.Ldexp(1, e) / Sub
	width = max(width, 1.0/Sub)
	return (Lower(b) + width/2) * 1000
}

// H is a histogram: per-bucket request counts and summed exposure (ns).
type H struct {
	Count    [NBuckets]int64
	Exposure [NBuckets]int64
}

// Add adds o into h.
func (h *H) Add(o *H) {
	for i := range h.Count {
		h.Count[i] += o.Count[i]
		h.Exposure[i] += o.Exposure[i]
	}
}

// AddBucket adds a single bucket change; a negative count is a correction.
func (h *H) AddBucket(b int, count, exposure int64) {
	if b < 0 || b >= NBuckets {
		return
	}
	h.Count[b] += count
	h.Exposure[b] += exposure
}

// Clamp sets negative buckets to zero and returns how many it changed.
// A late write can let a correction take a bucket of a dropped block
// below zero.
func (h *H) Clamp() int {
	n := 0
	for i := range h.Count {
		if h.Count[i] < 0 {
			h.Count[i] = 0
			n++
		}
		if h.Exposure[i] < 0 {
			h.Exposure[i] = 0
		}
	}
	return n
}

// Total returns the number of requests.
func (h *H) Total() int64 {
	var n int64
	for _, c := range h.Count {
		if c > 0 {
			n += c
		}
	}
	return n
}

// QuantileBucket returns the bucket holding quantile q (0..1), or -1 when
// the histogram is empty.
func (h *H) QuantileBucket(q float64) int {
	total := h.Total()
	if total == 0 {
		return -1
	}
	rank := int64(math.Ceil(q * float64(total)))
	if rank < 1 {
		rank = 1
	}
	var seen int64
	for i, c := range h.Count {
		if c <= 0 {
			continue
		}
		seen += c
		if seen >= rank {
			return i
		}
	}
	return NBuckets - 1
}

// Quantile returns quantile q in nanoseconds (bucket midpoint), or 0.
func (h *H) Quantile(q float64) float64 {
	b := h.QuantileBucket(q)
	if b < 0 {
		return 0
	}
	return Midpoint(b)
}

// Share returns summed exposure ÷ summed latency (bucket midpoint × count)
// over the buckets at or above quantile q, clamped to [0, 1].
func (h *H) Share(q float64) float64 {
	b := h.QuantileBucket(q)
	if b < 0 {
		return 0
	}
	var exp, lat float64
	for i := b; i < NBuckets; i++ {
		if h.Count[i] <= 0 {
			continue
		}
		exp += float64(max(h.Exposure[i], 0))
		lat += Midpoint(i) * float64(h.Count[i])
	}
	if lat == 0 {
		return 0
	}
	s := exp / lat
	return math.Max(0, math.Min(1, s))
}

// Sparse returns the non-zero buckets as [index, count, exposure] triples.
func (h *H) Sparse() [][3]int64 {
	var out [][3]int64
	for i := range h.Count {
		if h.Count[i] != 0 || h.Exposure[i] != 0 {
			out = append(out, [3]int64{int64(i), h.Count[i], h.Exposure[i]})
		}
	}
	return out
}

// FromSparse adds sparse triples into h.
func (h *H) FromSparse(triples [][3]int64) {
	for _, t := range triples {
		h.AddBucket(int(t[0]), t[1], t[2])
	}
}
