// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

// Command probecheck runs the probe against one cgroup directory given on
// the command line, for testing the kernel side outside Kubernetes:
//
//	probecheck [-root /sys/fs/cgroup] [-report] <cgroup dir> <port> <seconds>
//
// With -report it prints the report the CLI would build from the probe's
// lines (JSON) instead of the lines themselves; test/kernels/vm.sh uses it.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/shirzady1934/kubectl-throttle/internal/probe"
	"github.com/shirzady1934/kubectl-throttle/internal/probeenv"
	"github.com/shirzady1934/kubectl-throttle/internal/report"
	"github.com/shirzady1934/kubectl-throttle/internal/session"
	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

func main() {
	root := flag.String("root", "/sys/fs/cgroup", "the cgroup v2 root (in a probe pod: "+probe.HostCgroupRoot+")")
	asReport := flag.Bool("report", false, "print the report instead of the probe's lines")
	flag.Parse()
	if flag.NArg() != 3 {
		fmt.Fprintln(os.Stderr, "usage: probecheck [-root dir] [-report] <cgroup dir> <port> <seconds>")
		os.Exit(2)
	}
	probe.HostCgroupRoot = *root
	dir := flag.Arg(0)
	port, err := strconv.Atoi(flag.Arg(1))
	if err != nil || port <= 0 || port > 65535 {
		fmt.Fprintf(os.Stderr, "bad port %q\n", flag.Arg(1))
		os.Exit(2)
	}
	secs, err := strconv.Atoi(flag.Arg(2))
	if err != nil || secs < 5 {
		fmt.Fprintf(os.Stderr, "bad seconds %q (at least 5)\n", flag.Arg(2))
		os.Exit(2)
	}
	now := time.Now()
	cfg := &probeenv.Config{
		Session:        "check",
		Node:           "local",
		CountStartWall: now.Add(2 * time.Second).UnixNano(),
		CountStopWall:  now.Add(time.Duration(secs-1) * time.Second).UnixNano(),
		EndWallNs:      now.Add(time.Duration(secs) * time.Second).UnixNano(),
		BlockNs:        int64(10 * time.Second),
		MaxRequestNs:   int64(30 * time.Second),
		Pods: []probeenv.Pod{{Name: "check", UID: "x", Containers: []probeenv.Container{{
			Name: "app", Ports: []probeenv.Port{{Port: port, Flags: probeenv.PortListen}},
			GridMilli: []int64{350, 400, 500, 750, 1000, 2000},
		}}}},
	}
	resolve := func(probeenv.Pod, probeenv.Container) (string, string, error) { return dir, dir, nil }
	var buf bytes.Buffer
	var out io.Writer = os.Stdout
	if *asReport {
		out = &announce{w: &buf}
	}
	if err := probe.RunWith(context.Background(), cfg, out, resolve); err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		os.Exit(1)
	}
	if !*asReport {
		return
	}
	n := &session.Node{Name: "local"}
	err = wire.NewReader().Scan(&buf, func(r *wire.Record) error {
		switch {
		case r.Header != nil:
			n.Header = r.Header
		case r.Delta != nil:
			n.Deltas = append(n.Deltas, r.Delta)
		case r.Kind == wire.KindSummary:
			n.Summary = r.Cumulative
		case r.Cumulative != nil:
			n.Checkpoint = r.Cumulative
		}
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "decode:", err)
		os.Exit(1)
	}
	rep := report.Build(map[string]*session.Node{"local": n}, 0.10, false)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(struct {
		Header *wire.Header   `json:"header"`
		Report *report.Report `json:"report"`
	}{n.Header, rep})
}

// announce prints "attached" on stderr at the probe's first line (its header,
// written once the programs are attached), so a caller can start its load.
type announce struct {
	w    io.Writer
	done bool
}

func (a *announce) Write(b []byte) (int, error) {
	if !a.done {
		a.done = true
		fmt.Fprintln(os.Stderr, "attached")
	}
	return a.w.Write(b)
}
