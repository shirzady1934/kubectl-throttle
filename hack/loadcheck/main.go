// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

// Command loadcheck loads and attaches the probe on the running kernel and
// prints what the loader found. CI runs it on every kernel of the matrix.
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/shirzady1934/kubectl-throttle/internal/bpfload"
)

func main() {
	p, err := bpfload.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
	defer p.Close()
	if err := p.Attach(); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
	fmt.Printf("OK: %+v\nhooks: %v\n", p.Kernel, p.Hooks)
	time.Sleep(500 * time.Millisecond)
}
