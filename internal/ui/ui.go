// SPDX-License-Identifier: GPL-3.0-or-later

// Package ui draws the human-readable output: boxed sections, key/value
// blocks and tables, aligned and wrapped to a fixed width. It uses no colour,
// so the output reads the same in a pipe, a log and to colour-blind readers;
// verdicts carry a symbol next to the word instead.
package ui

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// Width is the widest a box of text gets, borders included; longer text
// wraps. A table is never wrapped, so its box grows to fit its rows.
const Width = 100

const inner = Width - 4 // "│ " and " │"

// A Section is one box: a title and its body lines.
type Section struct {
	Title string
	lines []line
}

type line struct {
	text string
	raw  bool // a table row: drawn as is, never wrapped
}

// Add appends text, wrapped to the box when it is printed. A newline in it
// starts a new line; tabs become spaces.
func (s *Section) Add(format string, a ...any) {
	for l := range strings.SplitSeq(clean(fmt.Sprintf(format, a...)), "\n") {
		s.lines = append(s.lines, line{text: l})
	}
}

// Blank appends an empty line, a separator inside the box.
func (s *Section) Blank() { s.lines = append(s.lines, line{}) }

// Empty reports whether the section has no lines.
func (s *Section) Empty() bool { return len(s.lines) == 0 }

// minValue is the narrowest a key/value block lets its value column get;
// with a longer key, values start on their own line under the key.
const minValue = 30

// KV appends key/value rows with the values in one column. A value too long
// for the box wraps under itself, not under the key.
func (s *Section) KV(rows ...[2]string) {
	kw := 0
	for _, r := range rows {
		kw = max(kw, width(r[0]))
	}
	if inner-kw-2 < minValue {
		for _, r := range rows {
			s.Add("%s", r[0])
			for l := range strings.SplitSeq(clean(r[1]), "\n") {
				s.Add("    %s", l)
			}
		}
		return
	}
	pad := strings.Repeat(" ", kw+2)
	for _, r := range rows {
		first := true
		for v := range strings.SplitSeq(clean(r[1]), "\n") {
			for _, l := range wrapIndent(v, inner-kw-2, "") {
				if first {
					s.lines = append(s.lines, line{text: r[0] + strings.Repeat(" ", kw-width(r[0])) + "  " + l})
					first = false
				} else {
					s.lines = append(s.lines, line{text: pad + l})
				}
			}
		}
	}
}

// Table appends a table: a header row, a rule, then the rows. Columns listed
// in right are right-aligned (numbers); the others are left-aligned. Table
// lines are never wrapped: a wrapped row would lose its columns.
func (s *Section) Table(header []string, rows [][]string, right ...int) {
	clip := func(c string) string { return strings.ReplaceAll(clean(c), "\n", " ") }
	ws := make([]int, len(header))
	for i, h := range header {
		ws[i] = width(h)
	}
	for _, r := range rows {
		for i, c := range r {
			ws[i] = max(ws[i], width(clip(c)))
		}
	}
	isRight := map[int]bool{}
	for _, i := range right {
		isRight[i] = true
	}
	row := func(cells []string) string {
		var b strings.Builder
		for i, c := range cells {
			c = clip(c)
			if i > 0 {
				b.WriteString("   ")
			}
			pad := strings.Repeat(" ", ws[i]-width(c))
			switch {
			case isRight[i]:
				b.WriteString(pad)
				b.WriteString(c)
			case i < len(cells)-1:
				b.WriteString(c)
				b.WriteString(pad)
			default:
				b.WriteString(c)
			}
		}
		return b.String()
	}
	total := 3 * (len(ws) - 1)
	for _, w := range ws {
		total += w
	}
	s.lines = append(s.lines, line{text: row(header), raw: true}, line{text: strings.Repeat("─", total), raw: true})
	for _, r := range rows {
		s.lines = append(s.lines, line{text: row(r), raw: true})
	}
}

// Print draws the sections as boxes, each as wide as its widest line, one
// after another.
func Print(w io.Writer, sections ...Section) {
	for i, s := range sections {
		if i > 0 {
			fmt.Fprintln(w)
		}
		draw(w, s)
	}
}

func draw(w io.Writer, s Section) {
	title := clean(strings.ReplaceAll(s.Title, "\n", " "))
	if width(title) > inner-2 {
		title = string([]rune(title)[:inner-3]) + "…"
	}
	var text []string
	in := 0
	for _, l := range s.lines {
		if l.raw {
			text = append(text, l.text)
			in = max(in, width(l.text))
			continue
		}
		for _, p := range wrap(l.text, inner) {
			text = append(text, p)
			in = max(in, width(p))
		}
	}
	in = max(in, width(title)+2) // "─ Title ─": the title and a rule after it
	top := "╭─"
	if title != "" {
		top += " " + title + " "
	}
	top += strings.Repeat("─", max(in+3-width(top), 0)) + "╮"
	fmt.Fprintln(w, top)
	for _, l := range text {
		fmt.Fprintf(w, "│ %s%s │\n", l, strings.Repeat(" ", in-width(l)))
	}
	fmt.Fprintf(w, "╰%s╯\n", strings.Repeat("─", in+2))
}

// wrap breaks a line at spaces so no piece is wider than n, indenting its
// continuation lines two more than the line. A word wider than n is cut.
func wrap(l string, n int) []string {
	indent := l[:len(l)-len(strings.TrimLeft(l, " "))]
	return wrapIndent(l, n, indent+"  ")
}

// wrapIndent is wrap with the continuation indent given.
func wrapIndent(l string, n int, hang string) []string {
	n = max(n, 1)
	if width(l) <= n {
		return []string{l}
	}
	indent := l[:len(l)-len(strings.TrimLeft(l, " "))]
	if width(indent) >= n/2 {
		indent = ""
	}
	if width(hang) >= n/2 {
		hang = ""
	}
	var out []string
	cur := indent
	for word := range strings.FieldsSeq(l) {
		for width(word) > n-width(hang) {
			if strings.TrimSpace(cur) != "" {
				out = append(out, cur)
				cur = hang
			}
			cut := max(n-width(cur), 1)
			r := []rune(word)
			out = append(out, cur+string(r[:cut]))
			cur, word = hang, string(r[cut:])
		}
		switch {
		case strings.TrimSpace(cur) == "":
			cur += word
		case width(cur)+1+width(word) <= n:
			cur += " " + word
		default:
			out = append(out, cur)
			cur = hang + word
		}
	}
	if strings.TrimSpace(cur) != "" {
		out = append(out, cur)
	}
	return out
}

// clean turns tabs into spaces and drops carriage returns and other control
// characters, which would break the box borders.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case r == '\n':
			return r
		case r < 0x20 || r == 0x7f:
			return -1
		}
		return r
	}, s)
}

// Mark puts a symbol before a verdict, so it reads without colour.
func Mark(verdict string) string {
	switch verdict {
	case "suspect":
		return "▲ suspect"
	case "minor":
		return "△ minor"
	case "clear":
		return "✓ clear"
	}
	return "· " + verdict
}

// width is the number of terminal columns of s: every character the tool
// prints (letters, digits, µ, →, ×, box drawing) is one column wide.
func width(s string) int { return utf8.RuneCountInString(s) }
