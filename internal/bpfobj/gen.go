// SPDX-License-Identifier: GPL-3.0-or-later

// Package bpfobj embeds the compiled probe program and its generated Go
// types. Regenerate with `go generate ./internal/bpfobj` (needs clang).
package bpfobj

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -target bpfel -no-strip -cflags "-O2 -g -mcpu=v3 -Wall -Werror -I../../bpf -I../../bpf/include" -type ctr_state -type run_slot -type hist_key -type hist -type corr_event -type sock_state -type run_cfg -type ctr_cfg -type target_val -type port_key -type addr_key -type blk_ctr -type cov Probe ../../bpf/probe.bpf.c
