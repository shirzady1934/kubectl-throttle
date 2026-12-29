// SPDX-License-Identifier: GPL-3.0-or-later

package ui

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func texts(s Section) []string {
	var out []string
	for _, l := range s.lines {
		out = append(out, l.text)
	}
	return out
}

// boxes prints the sections and checks that every line of each box has the
// box's width; it returns the boxes' lines.
func boxes(t *testing.T, sections ...Section) [][]string {
	t.Helper()
	var b bytes.Buffer
	Print(&b, sections...)
	var out [][]string
	for _, box := range strings.Split(strings.TrimSpace(b.String()), "\n\n") {
		lines := strings.Split(box, "\n")
		for _, l := range lines {
			if width(l) != width(lines[0]) {
				t.Errorf("line %d wide in a %d-wide box: %q", width(l), width(lines[0]), l)
			}
		}
		out = append(out, lines)
	}
	return out
}

// Text wraps to Width, whatever the title, keys, values and words are.
func TestTextBoxesFitTheWidth(t *testing.T) {
	s := Section{Title: "a title"}
	s.KV([2]string{"k", "v"}, [2]string{"a longer key", strings.Repeat("word ", 40)})
	s.Add("x%s", strings.Repeat("y", 3*Width)) // one word wider than the box
	for _, b := range boxes(t, s, Section{Title: strings.Repeat("t", 3*Width)}) {
		if width(b[0]) > Width {
			t.Errorf("box %d wide: %q", width(b[0]), b[0])
		}
	}
}

// A table wider than Width keeps its columns: the box grows instead.
func TestWideTableIsNotWrapped(t *testing.T) {
	s := Section{Title: "Ports"}
	name := strings.Repeat("c", 90) // the row is 112 columns, wider than Width
	s.Table([]string{"CONTAINER", "PORT", "REQUESTS"}, [][]string{{name, "8443 TLS", "12"}, {"a", "80", "123456"}}, 2)
	b := boxes(t, s)[0]
	if len(b) != 6 { // top, header, rule, 2 rows, bottom
		t.Fatalf("table wrapped into %d lines:\n%s", len(b), strings.Join(b, "\n"))
	}
	if !strings.HasSuffix(strings.TrimSuffix(b[3], " │"), "12") || !strings.HasSuffix(strings.TrimSuffix(b[4], " │"), "123456") {
		t.Errorf("numbers not right-aligned:\n%s", strings.Join(b, "\n"))
	}
}

func TestKVWrapsUnderTheValue(t *testing.T) {
	s := Section{}
	s.KV([2]string{"key", strings.Repeat("abc ", 40)})
	l := texts(s)
	if len(l) < 2 {
		t.Fatalf("not wrapped: %q", l)
	}
	for _, c := range l[1:] {
		if !strings.HasPrefix(c, "     ") || strings.HasPrefix(c, "      ") {
			t.Errorf("continuation not under the value: %q", c)
		}
	}
}

// A key too long for a value column puts values on their own lines; it
// used to loop forever or panic.
func TestKVWithAVeryLongKey(t *testing.T) {
	done := make(chan Section)
	go func() {
		s := Section{}
		s.KV([2]string{strings.Repeat("k", 120), strings.Repeat("value ", 30)}, [2]string{"short", "v"})
		done <- s
	}()
	select {
	case s := <-done:
		boxes(t, s)
	case <-time.After(5 * time.Second):
		t.Fatal("KV did not return")
	}
}

// Newlines start new lines and tabs become spaces, so error text never
// breaks a border.
func TestControlCharactersKeepTheBorder(t *testing.T) {
	s := Section{Title: "t\nitle"}
	s.Add("first\nsecond\tthird\r")
	s.KV([2]string{"k", "a\nb"})
	s.Table([]string{"A"}, [][]string{{"x\ny"}})
	b := boxes(t, s)[0]
	for _, l := range b[1 : len(b)-1] {
		if !strings.HasPrefix(l, "│ ") || !strings.HasSuffix(l, " │") {
			t.Errorf("border broken: %q", l)
		}
	}
}

func TestTableAlignsNumbersRight(t *testing.T) {
	s := Section{}
	s.Table([]string{"NAME", "N"}, [][]string{{"a", "5"}, {"bb", "123"}}, 1)
	want := []string{"NAME     N", "──────────", "a        5", "bb     123"}
	if got := texts(s); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestWrapKeepsIndent(t *testing.T) {
	got := wrap("  "+strings.Repeat("word ", 10), 20)
	for i, l := range got {
		if width(l) > 20 {
			t.Errorf("line %q wider than 20", l)
		}
		if i > 0 && !strings.HasPrefix(l, "    ") {
			t.Errorf("continuation %q lost the hanging indent", l)
		}
	}
}
