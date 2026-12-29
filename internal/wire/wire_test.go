// SPDX-License-Identifier: GPL-3.0-or-later

package wire

import (
	"bytes"
	"strings"
	"testing"
)

func bigDelta(seq int64) *Delta {
	d := &Delta{Kind: KindDelta, Seq: seq, Block: 7}
	for p := 0; p < 4; p++ {
		kh := KeyHist{Key: Key{Pod: "pod-" + strings.Repeat("x", 40), Container: "app", Port: 8080 + p}}
		for b := 0; b < 864; b++ {
			kh.Buckets = append(kh.Buckets, [3]int64{int64(b), 123456, 987654321})
		}
		d.Hists = append(d.Hists, kh)
	}
	return d
}

func TestSplitAndReassemble(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	d := bigDelta(w.NextSeq())
	if err := w.Write(d.Seq, d); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected a split record, got %d lines", len(lines))
	}
	for _, l := range lines {
		if len(l)+1 > MaxLine {
			t.Fatalf("line of %d bytes", len(l)+1)
		}
	}
	r := NewReader()
	var got []*Record
	// Feed every line twice, as a reconnect would.
	for _, l := range append(lines, lines...) {
		rec, err := r.Line([]byte(l))
		if err != nil {
			t.Fatal(err)
		}
		if rec != nil {
			got = append(got, rec)
		}
	}
	if len(got) != 1 || got[0].Delta == nil || len(got[0].Delta.Hists) != 4 || len(got[0].Delta.Hists[3].Buckets) != 864 {
		t.Fatalf("reassembled %d records", len(got))
	}
}

func TestMissingPartIsReported(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	d := bigDelta(w.NextSeq())
	_ = w.Write(d.Seq, d)
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	r := NewReader()
	for _, l := range lines[1:] {
		if rec, _ := r.Line([]byte(l)); rec != nil {
			t.Fatal("completed without its first part")
		}
	}
	if inc := r.Incomplete(); len(inc) != 1 || inc[0] != d.Seq {
		t.Fatalf("incomplete %v", inc)
	}
}

func TestSchemaMismatch(t *testing.T) {
	r := NewReader()
	if _, err := r.Line([]byte(`{"kind":"header","schema":99}`)); err == nil {
		t.Fatal("accepted another schema")
	}
}

func TestSmallRecordsAndDedup(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	_ = w.Write(0, &Header{Kind: KindHeader, Schema: Schema, Node: "n1"})
	s := w.NextSeq()
	_ = w.Write(s, &Delta{Kind: KindDelta, Seq: s, Block: -1})
	_ = w.Write(s, &Delta{Kind: KindDelta, Seq: s, Block: -1})
	r := NewReader()
	n := 0
	if err := r.Scan(&buf, func(rec *Record) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("got %d records, want header + one delta", n)
	}
}
