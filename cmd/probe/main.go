// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

// Command probe is the node-side program started by kubectl-throttle. It
// reads its configuration from KT_CONFIG and writes NDJSON to stdout.
package main

import (
	"os"

	"github.com/shirzady1934/kubectl-throttle/internal/probe"
)

func main() { os.Exit(probe.Main()) }
