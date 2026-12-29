// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

// Package bpfload loads the probe program into the running kernel: it reads
// the kernel's BTF to pick the cfs_rq layout and optional hooks, patches the
// per-CPU `runqueues` loads to BTF-ID loads, and attaches every program.
package bpfload

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/btf"
	"github.com/cilium/ebpf/link"
	"golang.org/x/sys/unix"

	"github.com/shirzady1934/kubectl-throttle/internal/bpfobj"
)

// pseudoBTFID is BPF_PSEUDO_BTF_ID: an ld_imm64 whose immediate is a vmlinux
// BTF ID of a kernel variable, resolved by the kernel itself.
const pseudoBTFID = asm.R3

// Kernel describes what the loader found in the kernel's BTF.
type Kernel struct {
	PerCPUCfsRq    bool // task_group::cfs_rq is one per-CPU pointer
	HasHNrQueued   bool // cfs_rq::h_nr_queued (6.14+), else h_nr_running
	TaskThrottling bool // task-based throttling (task_struct::throttle_node)
	HasBWConstrain bool // cfs_task_bw_constrained (keeps the tick on nohz_full, 6.6+)
	OptionalHooks  map[string]bool
}

// Probe holds the loaded collection and its links.
type Probe struct {
	Coll   *ebpf.Collection
	links  []link.Link
	Kernel Kernel
	Hooks  []string
}

// optional names programs whose attach targets may be missing.
var optional = map[string]string{
	"on_sendpages":        "do_tcp_sendpages",
	"on_sendpages_begin":  "tcp_sendpage",
	"on_fastopen_add_skb": "tcp_fastopen_add_skb",
	"on_try_fastopen":     "tcp_try_fastopen",
}

// Inspect reads the kernel BTF facts the program depends on.
func Inspect(kspec *btf.Spec) (Kernel, error) {
	var k Kernel
	var tg *btf.Struct
	if err := kspec.TypeByName("task_group", &tg); err != nil {
		return k, fmt.Errorf("kernel BTF has no task_group: %w", err)
	}
	m, err := member(tg, "cfs_rq")
	if err != nil {
		return k, fmt.Errorf("task_group has no cfs_rq (kernel without CONFIG_FAIR_GROUP_SCHED?): %w", err)
	}
	ptr, ok := btf.UnderlyingType(m.Type).(*btf.Pointer)
	if !ok {
		return k, fmt.Errorf("task_group::cfs_rq is %T, want a pointer", m.Type)
	}
	switch target := btf.UnderlyingType(ptr.Target).(type) {
	case *btf.Pointer:
		k.PerCPUCfsRq = false
	case *btf.Struct:
		k.PerCPUCfsRq = true
		if target.Name != "cfs_rq" {
			return k, fmt.Errorf("task_group::cfs_rq points at %s", target.Name)
		}
		var st *btf.Struct
		if err := kspec.TypeByName("cfs_tg_state", &st); err == nil {
			sm, err := member(st, "cfs_rq")
			if err != nil || sm.Offset != 0 {
				return k, errors.New("cfs_tg_state::cfs_rq is not at offset 0")
			}
		}
	default:
		return k, fmt.Errorf("task_group::cfs_rq points at %T", target)
	}

	var cfs *btf.Struct
	if err := kspec.TypeByName("cfs_rq", &cfs); err != nil {
		return k, err
	}
	if _, err := member(cfs, "throttle_count"); err != nil {
		return k, errors.New("cfs_rq has no throttle_count (kernel without CONFIG_CFS_BANDWIDTH)")
	}
	_, err = member(cfs, "h_nr_queued")
	k.HasHNrQueued = err == nil

	var task *btf.Struct
	if err := kspec.TypeByName("task_struct", &task); err == nil {
		_, err := member(task, "throttle_node")
		k.TaskThrottling = err == nil
	}
	var fn *btf.Func
	k.HasBWConstrain = kspec.TypeByName("cfs_task_bw_constrained", &fn) == nil

	for _, required := range []string{"tg_throttle_down", "tg_unthrottle_up", "tcp_rcv_established",
		"tcp_rcv_state_process", "tcp_sendmsg_locked", "tcp_sendmsg", "tcp_recvmsg", "tcp_close"} {
		if err := kspec.TypeByName(required, &fn); err != nil {
			return k, fmt.Errorf("kernel BTF has no function %s (inlined?): %w", required, err)
		}
	}
	k.OptionalHooks = map[string]bool{}
	for prog, target := range optional {
		k.OptionalHooks[prog] = kspec.TypeByName(target, &fn) == nil
	}
	return k, nil
}

func member(s *btf.Struct, name string) (btf.Member, error) {
	for _, m := range s.Members {
		if m.Name == name {
			return m, nil
		}
	}
	return btf.Member{}, fmt.Errorf("%s has no member %s", s.Name, name)
}

// PatchKsym rewrites every load of the kernel variable `name` into a
// BPF_PSEUDO_BTF_ID load of its vmlinux BTF ID. It returns how many loads
// were patched.
func PatchKsym(spec *ebpf.CollectionSpec, kspec *btf.Spec, name string) (int, error) {
	var v *btf.Var
	if err := kspec.TypeByName(name, &v); err != nil {
		return 0, fmt.Errorf("kernel BTF has no variable %s: %w", name, err)
	}
	id, err := kspec.TypeID(v)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range spec.Programs {
		for i := range p.Instructions {
			ins := &p.Instructions[i]
			if !ins.OpCode.IsDWordLoad() || ins.Reference() != name {
				continue
			}
			// A fresh instruction drops the ksym metadata, so the
			// library does not try to resolve it through kallsyms.
			*ins = asm.Instruction{
				OpCode:   ins.OpCode,
				Dst:      ins.Dst,
				Src:      pseudoBTFID,
				Constant: int64(id),
			}
			n++
		}
	}
	return n, nil
}

// Load loads the probe without attaching it; fill the maps, then Attach.
func Load() (*Probe, error) {
	kspec, err := btf.LoadKernelSpec()
	if err != nil {
		return nil, fmt.Errorf("load kernel BTF: %w", err)
	}
	k, err := Inspect(kspec)
	if err != nil {
		return nil, err
	}
	spec, err := bpfobj.LoadProbe()
	if err != nil {
		return nil, err
	}
	for prog, ok := range k.OptionalHooks {
		if !ok {
			delete(spec.Programs, prog)
		}
	}
	consts := map[string]uint32{
		"cfs_layout":      b2u(k.PerCPUCfsRq),
		"has_h_nr_queued": b2u(k.HasHNrQueued),
		"has_limbo":       b2u(k.TaskThrottling),
	}
	for name, val := range consts {
		v, ok := spec.Variables[name]
		if !ok {
			return nil, fmt.Errorf("program has no variable %s", name)
		}
		if err := v.Set(val); err != nil {
			return nil, fmt.Errorf("set %s: %w", name, err)
		}
	}
	n, err := PatchKsym(spec, kspec, "runqueues")
	if err != nil {
		return nil, err
	}
	if n == 0 && consts["cfs_layout"] == 1 {
		// Without the patch the library would resolve runqueues through
		// kallsyms, which reads zeros without CAP_SYSLOG.
		return nil, errors.New("no load of runqueues was patched; the program no longer matches the loader")
	}
	coll, err := ebpf.NewCollectionWithOptions(spec, ebpf.CollectionOptions{
		Programs: ebpf.ProgramOptions{KernelTypes: kspec, LogSizeStart: 1 << 20},
	})
	if err != nil {
		var ve *ebpf.VerifierError
		if errors.As(err, &ve) {
			return nil, fmt.Errorf("verifier rejected the probe: %+v", ve)
		}
		return nil, fmt.Errorf("load probe: %w", err)
	}
	return &Probe{Coll: coll, Kernel: k}, nil
}

// MaxTrampolineLinks is BPF_MAX_TRAMP_LINKS on x86-64: fentry and fexit
// programs on one kernel function, all of them together. Each probe puts
// one on each function it hooks, so a node runs at most 38 sessions at once.
const MaxTrampolineLinks = 38

// attachOrder puts the unthrottle hook first and the throttle hook last, the
// rest by name. A throttle seen before its unthrottle hook is live would
// leave that CPU marked throttled for the rest of the session (the run never
// closes, and every later request looks throttled); an unthrottle seen
// without its throttle is harmless.
func attachOrder(names []string) []string {
	rank := func(n string) int {
		switch n {
		case "on_unthrottle_up_exit":
			return 0
		case "on_throttle_down":
			return 2
		}
		return 1
	}
	out := slices.Clone(names)
	slices.SortFunc(out, func(a, b string) int {
		if c := cmp.Compare(rank(a), rank(b)); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	return out
}

// Attach attaches every program in attachOrder. Call it after the maps are
// filled: the socket hooks remember sockets that are not ours.
func (p *Probe) Attach() error {
	for _, name := range attachOrder(slices.Collect(maps.Keys(p.Coll.Programs))) {
		prog := p.Coll.Programs[name]
		l, err := link.AttachTracing(link.TracingOptions{Program: prog})
		if errors.Is(err, unix.E2BIG) {
			p.Detach()
			return fmt.Errorf("attach %s: the kernel allows %d BPF programs on one function, and other probe sessions or tools on this node already use them: %w",
				name, MaxTrampolineLinks, err)
		}
		if err != nil {
			p.Detach()
			return fmt.Errorf("attach %s: %w", name, err)
		}
		p.links = append(p.links, l)
		p.Hooks = append(p.Hooks, name)
	}
	return nil
}

// Detach closes every link in reverse attach order, so the throttle hook
// stops before the unthrottle hook and no throttle is left without its
// unthrottle; the programs stop running new invocations.
func (p *Probe) Detach() {
	for _, l := range slices.Backward(p.links) {
		_ = l.Close()
	}
	p.links = nil
}

// Misses returns, per program, the runs the kernel skipped since load because
// another run of the same program was in progress on that CPU (preempted, or
// interrupted by a softirq hitting the same hook; Linux 5.12+, zero before).
// Only programs with skips are listed.
func (p *Probe) Misses() map[string]uint64 {
	var m map[string]uint64
	for name, prog := range p.Coll.Programs {
		st, err := prog.Stats()
		if err != nil || st.RecursionMisses == 0 {
			continue
		}
		if m == nil {
			m = map[string]uint64{}
		}
		m[name] = st.RecursionMisses
	}
	return m
}

// Close detaches and releases the collection.
func (p *Probe) Close() {
	p.Detach()
	if p.Coll != nil {
		p.Coll.Close()
	}
}

func b2u(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}
