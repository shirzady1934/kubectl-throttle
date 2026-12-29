// SPDX-License-Identifier: GPL-3.0-or-later

// Package wire is the NDJSON protocol from the probe (stdout, read through
// pods/log) to the CLI. Every record is one JSON document; a document longer
// than MaxLine is split into parts of at most MaxLine bytes including the
// newline, because CRI-O splits log lines at 8 KiB (containerd at 16 KiB) and
// a reconnect or a log rotation can start in the middle of a split line.
package wire

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"unicode/utf8"
)

// Schema is the major version; the CLI refuses a probe with another.
const Schema = 1

// BlockLen is the length of a block; MaxBlocks bounds the per-block counters
// (bpf/probe.bpf.c MAX_BLOCKS): about 11 hours.
const (
	BlockLen  = 10_000_000_000 // ns
	MaxBlocks = 4096
)

// MaxLine is the longest line written, including the newline.
const MaxLine = 8191

// Record kinds.
const (
	KindHeader     = "header"
	KindDelta      = "delta"
	KindCheckpoint = "checkpoint"
	KindSummary    = "summary"
)

// TargetStatus describes one target container as the probe found it.
type TargetStatus struct {
	Pod       string `json:"pod"`
	Container string `json:"container"`
	Found     bool   `json:"found"`
	Quota     bool   `json:"quota"`             // cpu.max of the container or pod is not "max"
	QuotaUs   int64  `json:"quotaUs"`           // container quota, 0 when "max"
	PeriodUs  int64  `json:"periodUs"`          // period used for runs
	Exclusive bool   `json:"exclusive"`         // exclusive CPUs (static CPU manager)
	BurstUs   int64  `json:"burstUs,omitempty"` // cpu.max.burst; Kubernetes never sets it
	Error     string `json:"error,omitempty"`
}

// Header is the probe's first record.
type Header struct {
	Kind          string         `json:"kind"`
	Schema        int            `json:"schema"`
	Node          string         `json:"node"`
	Kernel        string         `json:"kernel"`
	AttachWallNs  int64          `json:"attachWallNs"` // node wall clock when the hooks were attached
	TickNs        int64          `json:"tickNs"`
	TickSource    string         `json:"tickSource"`
	PerCPUCfsRq   bool           `json:"perCPUCfsRq"`
	TaskThrottle  bool           `json:"taskThrottle"`
	NohzFull      string         `json:"nohzFull,omitempty"`
	LowConfidence bool           `json:"lowConfidence"` // nohz_full CPUs on a kernel without cfs_task_bw_constrained
	Hooks         []string       `json:"hooks"`
	Targets       []TargetStatus `json:"targets"`
	Error         string         `json:"error,omitempty"` // the probe could not run; nothing else follows
}

// Key names one histogram: a container port, and whether it holds the first
// two windows of TLS connections.
type Key struct {
	Pod       string `json:"pod"`
	Container string `json:"container"`
	Port      int    `json:"port"`
	TLSFirst  bool   `json:"tlsFirst,omitempty"`
}

// Less orders keys for stable output.
func (k Key) Less(o Key) bool {
	if k.Pod != o.Pod {
		return k.Pod < o.Pod
	}
	if k.Container != o.Container {
		return k.Container < o.Container
	}
	if k.Port != o.Port {
		return k.Port < o.Port
	}
	return !k.TLSFirst && o.TLSFirst
}

// KeyHist is a sparse histogram: [bucket, count, exposure ns] triples.
type KeyHist struct {
	Key
	Buckets [][3]int64 `json:"b"`
}

// Correction is a summed change to a block that was already read.
type Correction struct {
	Key
	Block  int64 `json:"block"`
	Bucket int   `json:"bucket"`
	Count  int64 `json:"count"`
	ExpNs  int64 `json:"expNs"`
}

// BlockFlags are the per-block counters that make the CLI drop a block.
type BlockFlags struct {
	Block          int64 `json:"block"`
	LateWrites     int64 `json:"lateWrites,omitempty"`
	FailedReserves int64 `json:"failedReserves,omitempty"`
	SlowReader     int64 `json:"slowReader,omitempty"`
}

// Mark records that a container's cpu.max changed, seen by the read made
// during Block.
type Mark struct {
	Pod       string `json:"pod"`
	Container string `json:"container"`
	Block     int64  `json:"block"`
	QuotaUs   int64  `json:"quotaUs"`
	PeriodUs  int64  `json:"periodUs"`
}

// Delta carries one final block, the corrections read since the last
// record, and the marks seen since then.
type Delta struct {
	Kind        string       `json:"kind"`
	Seq         int64        `json:"seq"`
	WallNs      int64        `json:"wallNs"`
	Block       int64        `json:"block"` // -1: no final block yet
	CurBlock    int64        `json:"curBlock"`
	Hists       []KeyHist    `json:"hists,omitempty"`
	Corrections []Correction `json:"corrections,omitempty"`
	Flags       []BlockFlags `json:"flags,omitempty"`
	Marks       []Mark       `json:"marks,omitempty"`
	NotCovered  string       `json:"notCovered,omitempty"` // set once the self-check fails
}

// GridEntry is ΣD′ at one absolute limit.
type GridEntry struct {
	MilliCPU int64 `json:"m"`
	SumDNs   int64 `json:"d"`
}

// Runs summarises the throttled runs of one container.
type Runs struct {
	Pod           string      `json:"pod"`
	Container     string      `json:"container"`
	Count         int64       `json:"count"`
	Missed        int64       `json:"missed"`
	SumDNs        int64       `json:"sumDNs"`
	NoWaitSumDNs  int64       `json:"noWaitSumDNs"`
	Grid          []GridEntry `json:"grid,omitempty"`
	NoGrid        bool        `json:"noGrid,omitempty"` // limit ≥ node CPUs
	LowConfidence bool        `json:"lowConfidence,omitempty"`
}

// Coverage is the probe's coverage counters for one container.
type Coverage struct {
	Pod               string `json:"pod"`
	Container         string `json:"container"`
	NewConns          int64  `json:"newConns"`
	Adopted           int64  `json:"adopted"`
	Requests          int64  `json:"requests"`
	HealthExcluded    int64  `json:"healthExcluded"`
	TooLong           int64  `json:"tooLong"`
	NoSend            int64  `json:"noSend"`
	Corrections       int64  `json:"corrections"`
	EarlyData         int64  `json:"earlyData"`
	ThrottleEvents    int64  `json:"throttleEvents"`
	ThrottledPeriods  int64  `json:"throttledPeriods"` // nr_throttled delta over the window
	ThrottledUs       int64  `json:"throttledUs"`      // throttled_usec delta
	ZeroAfterThrottle int64  `json:"zeroAfterThrottle"`
	HookGaps          int64  `json:"hookGaps"` // windows dropped: a skipped hook run hid a boundary
	Restarted         bool   `json:"restarted,omitempty"`
}

// Cumulative is a checkpoint or the final summary: totals since the
// counting start, with every correction applied.
type Cumulative struct {
	Kind       string       `json:"kind"`
	Seq        int64        `json:"seq"`
	WallNs     int64        `json:"wallNs"`
	Hists      []KeyHist    `json:"hists,omitempty"`
	Runs       []Runs       `json:"runs,omitempty"`
	Coverage   []Coverage   `json:"coverage,omitempty"`
	Flags      []BlockFlags `json:"flags,omitempty"`
	NotCovered string       `json:"notCovered,omitempty"`
	// HookMisses counts, per BPF program, the runs the kernel skipped
	// because the program was already running on that CPU. A request whose
	// boundary a skipped receive or send hook hid is left out and counted in
	// Coverage.HookGaps.
	HookMisses map[string]uint64 `json:"hookMisses,omitempty"`
	Final      bool              `json:"final"`
}

// part is the envelope of a split record.
type part struct {
	Kind  string `json:"kind"` // "part"
	Seq   int64  `json:"seq"`
	Index int    `json:"i"`
	Count int    `json:"n"`
	Data  string `json:"d"`
}

// Writer writes records as lines, splitting long ones.
type Writer struct {
	w   io.Writer
	seq int64
}

// NewWriter returns a Writer on w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// NextSeq returns the next record sequence number.
func (w *Writer) NextSeq() int64 {
	w.seq++
	return w.seq
}

// Write writes one record with sequence seq.
func (w *Writer) Write(seq int64, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b)+1 <= MaxLine {
		_, err = w.w.Write(append(b, '\n'))
		return err
	}
	lines, err := split(seq, string(b))
	if err != nil {
		return err
	}
	for _, l := range lines {
		if _, err := w.w.Write(l); err != nil {
			return err
		}
	}
	return nil
}

func split(seq int64, doc string) ([][]byte, error) {
	var chunks []string
	for len(doc) > 0 {
		n := min(len(doc), MaxLine-200)
		for {
			b, _ := json.Marshal(part{Kind: "part", Seq: seq, Index: 99999, Count: 99999, Data: doc[:n]})
			if len(b)+1 <= MaxLine {
				break
			}
			n = n * 3 / 4
			if n == 0 {
				return nil, errors.New("cannot split record")
			}
		}
		for n < len(doc) && n > 0 && !utf8.RuneStart(doc[n]) {
			n-- // never cut inside a UTF-8 sequence
		}
		chunks = append(chunks, doc[:n])
		doc = doc[n:]
	}
	out := make([][]byte, 0, len(chunks))
	for i, c := range chunks {
		b, err := json.Marshal(part{Kind: "part", Seq: seq, Index: i, Count: len(chunks), Data: c})
		if err != nil {
			return nil, err
		}
		out = append(out, append(b, '\n'))
	}
	return out, nil
}

// Record is one decoded record.
type Record struct {
	Kind       string
	Seq        int64
	Header     *Header
	Delta      *Delta
	Cumulative *Cumulative
}

// Reader reassembles records from lines. It deduplicates by (sequence,
// part), so a reconnect that replays lines is harmless, and it reports a
// record whose parts went missing.
type Reader struct {
	seen   map[int64]bool
	parts  map[int64]map[int]string
	nparts map[int64]int
}

// NewReader returns an empty Reader.
func NewReader() *Reader {
	return &Reader{seen: map[int64]bool{}, parts: map[int64]map[int]string{}, nparts: map[int64]int{}}
}

type probeKind struct {
	Kind string `json:"kind"`
	Seq  int64  `json:"seq"`
}

// Line feeds one line. It returns a record when one is complete and new.
func (r *Reader) Line(line []byte) (*Record, error) {
	var pk probeKind
	if err := json.Unmarshal(line, &pk); err != nil {
		return nil, fmt.Errorf("bad line: %w", err)
	}
	if pk.Kind == "part" {
		var p part
		if err := json.Unmarshal(line, &p); err != nil {
			return nil, err
		}
		if r.seen[p.Seq] {
			return nil, nil
		}
		m := r.parts[p.Seq]
		if m == nil {
			m = map[int]string{}
			r.parts[p.Seq] = m
		}
		m[p.Index] = p.Data
		r.nparts[p.Seq] = p.Count
		if len(m) < p.Count {
			return nil, nil
		}
		doc := make([]byte, 0, p.Count*MaxLine)
		for i := 0; i < p.Count; i++ {
			s, ok := m[i]
			if !ok {
				return nil, nil
			}
			doc = append(doc, s...)
		}
		delete(r.parts, p.Seq)
		delete(r.nparts, p.Seq)
		return r.decode(doc)
	}
	return r.decode(line)
}

func (r *Reader) decode(doc []byte) (*Record, error) {
	var pk probeKind
	if err := json.Unmarshal(doc, &pk); err != nil {
		return nil, err
	}
	if pk.Kind != KindHeader {
		if r.seen[pk.Seq] {
			return nil, nil
		}
		r.seen[pk.Seq] = true
	}
	rec := &Record{Kind: pk.Kind, Seq: pk.Seq}
	switch pk.Kind {
	case KindHeader:
		rec.Header = &Header{}
		if err := json.Unmarshal(doc, rec.Header); err != nil {
			return nil, err
		}
		if rec.Header.Schema != Schema {
			return nil, fmt.Errorf("probe speaks schema %d, this CLI speaks %d: use matching versions", rec.Header.Schema, Schema)
		}
	case KindDelta:
		rec.Delta = &Delta{}
		if err := json.Unmarshal(doc, rec.Delta); err != nil {
			return nil, err
		}
	case KindCheckpoint, KindSummary:
		rec.Cumulative = &Cumulative{}
		if err := json.Unmarshal(doc, rec.Cumulative); err != nil {
			return nil, err
		}
	default:
		return nil, nil
	}
	return rec, nil
}

// Incomplete lists sequences with parts still missing, for the final report.
func (r *Reader) Incomplete() []int64 {
	var out []int64
	for s := range r.parts {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Scan feeds every line of rd to r and calls fn for each record.
func (r *Reader) Scan(rd io.Reader, fn func(*Record) error) error {
	sc := bufio.NewScanner(rd)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		rec, err := r.Line(line)
		if err != nil {
			return err
		}
		if rec != nil {
			if err := fn(rec); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}
