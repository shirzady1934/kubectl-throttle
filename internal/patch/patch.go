// SPDX-License-Identifier: GPL-3.0-or-later

// Package patch writes a new CPU limit into a local manifest or Helm values
// file. It only locates the scalar with the yaml.v3 node API and replaces
// those bytes, so comments, order and formatting stay as they were.
package patch

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Edit is one scalar to replace.
type Edit struct {
	Path     string // for messages
	Line     int    // 1-based
	Column   int    // 1-based
	Old      string // raw scalar bytes in the file
	New      string
	Inserted bool
}

// Request describes what to change.
type Request struct {
	Kind         string // the workload, matched in multi-document manifests
	Name         string
	Container    string
	Limit        resource.Quantity
	RaiseRequest bool               // Guaranteed pods: the request equals the limit
	LiveLimit    *resource.Quantity // the workload template's current limit
	Key          string             // Helm values path, e.g. app.resources.limits.cpu; empty for manifests
	RequestKey   string             // Helm values path of the request, when RaiseRequest
}

// ErrNotTheSource means the file's value differs from the live one.
var ErrNotTheSource = errors.New("this file's value differs from the live value, so it is not the file that sets it")

// Plan finds the edits for a file.
func Plan(src []byte, req Request) ([]Edit, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(src))
	var edits []Edit
	found := false
	for {
		doc = yaml.Node{}
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("parse: %w", err)
		}
		if len(doc.Content) == 0 {
			continue
		}
		root := doc.Content[0]
		var es []Edit
		var err error
		if req.Key != "" {
			es, err = planValues(root, req)
		} else {
			es, err = planManifest(root, req)
		}
		if err != nil {
			return nil, err
		}
		if len(es) > 0 {
			found = true
			edits = append(edits, es...)
		}
	}
	if !found {
		if req.Key != "" {
			return nil, fmt.Errorf("key %s not found", req.Key)
		}
		return nil, fmt.Errorf("no workload manifest with container %s in this file", req.Container)
	}
	return edits, nil
}

var workloadKinds = map[string]bool{"Deployment": true, "StatefulSet": true, "DaemonSet": true, "Rollout": true, "ReplicaSet": true}

func get(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func planManifest(root *yaml.Node, req Request) ([]Edit, error) {
	kind := get(root, "kind")
	if kind == nil || !workloadKinds[kind.Value] {
		return nil, nil
	}
	if req.Kind != "" && kind.Value != req.Kind {
		return nil, nil
	}
	if req.Name != "" {
		if n := get(get(root, "metadata"), "name"); n == nil || n.Value != req.Name {
			return nil, nil
		}
	}
	ctrs := get(get(get(get(root, "spec"), "template"), "spec"), "containers")
	if ctrs == nil || ctrs.Kind != yaml.SequenceNode {
		return nil, nil
	}
	for _, c := range ctrs.Content {
		if n := get(c, "name"); n == nil || n.Value != req.Container {
			continue
		}
		res := get(c, "resources")
		lim := get(get(res, "limits"), "cpu")
		if lim == nil {
			return nil, fmt.Errorf("container %s has no resources.limits.cpu to replace", req.Container)
		}
		var edits []Edit
		e, err := edit("resources.limits.cpu", lim, req.Limit, req.LiveLimit)
		if err != nil {
			return nil, err
		}
		edits = append(edits, e)
		if req.RaiseRequest {
			r := get(get(res, "requests"), "cpu")
			if r == nil {
				return nil, fmt.Errorf("container %s has no resources.requests.cpu to raise", req.Container)
			}
			e, err := edit("resources.requests.cpu", r, req.Limit, nil)
			if err != nil {
				return nil, err
			}
			edits = append(edits, e)
		}
		return edits, nil
	}
	return nil, nil
}

// lookup follows a dotted path with optional [n] indexes.
func lookup(root *yaml.Node, path string) (*yaml.Node, error) {
	cur := root
	for _, part := range strings.Split(path, ".") {
		name, idx := part, -1
		if i := strings.Index(part, "["); i >= 0 && strings.HasSuffix(part, "]") {
			n, err := strconv.Atoi(part[i+1 : len(part)-1])
			if err != nil {
				return nil, fmt.Errorf("bad index in %q", part)
			}
			name, idx = part[:i], n
		}
		if name != "" {
			cur = get(cur, name)
		}
		if cur != nil && idx >= 0 {
			if cur.Kind != yaml.SequenceNode || idx >= len(cur.Content) {
				return nil, fmt.Errorf("%s: no element %d", path, idx)
			}
			cur = cur.Content[idx]
		}
		if cur == nil {
			return nil, nil
		}
	}
	return cur, nil
}

func planValues(root *yaml.Node, req Request) ([]Edit, error) {
	n, err := lookup(root, req.Key)
	if err != nil || n == nil {
		return nil, err
	}
	e, err := edit(req.Key, n, req.Limit, req.LiveLimit)
	if err != nil {
		return nil, err
	}
	edits := []Edit{e}
	if req.RaiseRequest {
		if req.RequestKey == "" {
			return nil, errors.New("the pods are Guaranteed: pass --request-key for the CPU request too")
		}
		r, err := lookup(root, req.RequestKey)
		if err != nil || r == nil {
			return nil, fmt.Errorf("key %s not found", req.RequestKey)
		}
		e, err := edit(req.RequestKey, r, req.Limit, nil)
		if err != nil {
			return nil, err
		}
		edits = append(edits, e)
	}
	return edits, nil
}

func edit(path string, n *yaml.Node, limit resource.Quantity, live *resource.Quantity) (Edit, error) {
	if n.Kind != yaml.ScalarNode {
		return Edit{}, fmt.Errorf("%s is not a scalar", path)
	}
	if strings.Contains(n.Value, "{{") {
		return Edit{}, fmt.Errorf("%s is templated (%s)", path, n.Value)
	}
	cur, err := resource.ParseQuantity(n.Value)
	if err != nil {
		return Edit{}, fmt.Errorf("%s = %q is not a quantity", path, n.Value)
	}
	if live != nil && cur.Cmp(*live) != 0 {
		return Edit{}, fmt.Errorf("%s: %s here, %s live: %w", path, cur.String(), live.String(), ErrNotTheSource)
	}
	val := limit.String()
	if n.Style == yaml.DoubleQuotedStyle {
		val = `"` + val + `"`
	} else if n.Style == yaml.SingleQuotedStyle {
		val = "'" + val + "'"
	}
	return Edit{Path: path, Line: n.Line, Column: n.Column, New: val}, nil
}

// Apply replaces the scalars and returns the new file. Edits are applied
// from the end, so an earlier edit on the same line doesn't move a later
// one's column.
func Apply(src []byte, edits []Edit) ([]byte, error) {
	sorted := append([]Edit(nil), edits...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Line != sorted[j].Line {
			return sorted[i].Line > sorted[j].Line
		}
		return sorted[i].Column > sorted[j].Column
	})
	lines := strings.SplitAfter(string(src), "\n")
	for _, e := range sorted {
		if e.Line < 1 || e.Line > len(lines) {
			return nil, fmt.Errorf("%s: line %d out of range", e.Path, e.Line)
		}
		l := lines[e.Line-1]
		col := e.Column - 1
		if col < 0 || col > len(l) {
			return nil, fmt.Errorf("%s: column %d out of range", e.Path, e.Column)
		}
		end := scalarEnd(l, col)
		lines[e.Line-1] = l[:col] + e.New + l[end:]
	}
	return []byte(strings.Join(lines, "")), nil
}

// scalarEnd returns the end of a plain or quoted scalar starting at col.
func scalarEnd(l string, col int) int {
	if col < len(l) && (l[col] == '"' || l[col] == '\'') {
		q := l[col]
		for i := col + 1; i < len(l); i++ {
			if l[i] == '\\' && q == '"' {
				i++
				continue
			}
			if l[i] == q {
				return i + 1
			}
		}
		return len(l)
	}
	i := col
	for i < len(l) && l[i] != '\n' && l[i] != '\r' && l[i] != ' ' && l[i] != '\t' && l[i] != ',' && l[i] != '}' && l[i] != '#' {
		i++
	}
	return i
}

// Diff returns a unified diff of the changed lines, with 3 lines of
// context and overlapping hunks merged. Edits never add or remove lines.
func Diff(name string, a, b []byte) string {
	al := strings.SplitAfter(string(a), "\n")
	bl := strings.SplitAfter(string(b), "\n")
	const context = 3
	var changed []int
	for i := 0; i < len(al) && i < len(bl); i++ {
		if al[i] != bl[i] {
			changed = append(changed, i)
		}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", name, name)
	for i := 0; i < len(changed); {
		lo := max(changed[i]-context, 0)
		j := i
		for j+1 < len(changed) && changed[j+1]-changed[j] <= 2*context {
			j++
		}
		hi := min(changed[j]+context+1, len(al))
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", lo+1, hi-lo, lo+1, hi-lo)
		for k := lo; k < hi; k++ {
			if al[k] != bl[k] {
				fmt.Fprintf(&sb, "-%s\n+%s\n", noNL(al[k]), noNL(bl[k]))
			} else {
				fmt.Fprintf(&sb, " %s\n", noNL(al[k]))
			}
		}
		i = j + 1
	}
	return sb.String()
}

func noNL(s string) string { return strings.TrimRight(s, "\r\n") }
