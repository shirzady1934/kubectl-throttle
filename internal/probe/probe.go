// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

// Package probe is the node-side program: it finds the target cgroups, loads
// and attaches the eBPF program, and writes the NDJSON record stream.
package probe

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/ringbuf"
	"golang.org/x/sys/unix"

	"github.com/shirzady1934/kubectl-throttle/internal/bpfload"
	"github.com/shirzady1934/kubectl-throttle/internal/bpfobj"
	"github.com/shirzady1934/kubectl-throttle/internal/cgroupfs"
	"github.com/shirzady1934/kubectl-throttle/internal/hist"
	"github.com/shirzady1934/kubectl-throttle/internal/probeenv"
	"github.com/shirzady1934/kubectl-throttle/internal/runs"
	"github.com/shirzady1934/kubectl-throttle/internal/wire"
)

// HostCgroupRoot is where the host's cgroup v2 tree is mounted. A variable
// only so hack/probecheck can point it at a VM's own tree.
var HostCgroupRoot = "/host/sys/fs/cgroup"

const (
	sampleEvery = 10 * time.Millisecond
	readGrace   = 100 * time.Millisecond
	nslots      = 3
	maxCtrs     = 64
	checkpoint  = 30 // deltas between cumulative checkpoints
)

// target is one container the probe measures.
type target struct {
	idx        uint32
	pod        probeenv.Pod
	ctr        probeenv.Container
	status     wire.TargetStatus
	dir        string
	podDir     string
	cgid       uint64
	max        cgroupfs.CPUMax
	tracker    *runs.Tracker
	startStat  cgroupfs.CPUStat
	lastStat   cgroupfs.CPUStat
	lastEvents uint64
	lastPodThr int64
	lastZero   uint64
	checked    bool // selfCheck ran once, so the last* fields are set
	restarted  bool
}

// stuckRun reports a throttled run that stayed open from the last check to
// this one with no throttle event and no throttled period in cpu.stat.
func stuckRun(open bool, nthrottled uint32, events, lastEvents uint64, periods int64, checked bool) bool {
	return checked && open && nthrottled > 0 && events == lastEvents && periods == 0
}

func setCPUs(bits [16]uint64) []int {
	var out []int
	for w, v := range bits {
		for i := 0; i < 64; i++ {
			if v&(1<<i) != 0 {
				out = append(out, w*64+i)
			}
		}
	}
	return out
}

type corrKey struct {
	ctr    uint16
	port   uint16
	kind   uint8
	block  uint32
	bucket uint32
}

type corrVal struct{ count, exp int64 }

// Probe is the running probe.
type Probe struct {
	cfg     *probeenv.Config
	out     *wire.Writer
	bpf     *bpfload.Probe
	targets []*target
	byIdx   map[uint32]*target

	monoStart int64 // counting start, monotonic ns
	monoStop  int64
	monoEnd   int64

	// missBase is each program's skipped runs at the counting start; the
	// records carry only the skips since then.
	missBase  map[string]uint64
	missTaken bool

	mu            sync.Mutex
	corr          map[corrKey]corrVal
	cum           map[wire.Key]*hist.H
	flagSent      map[int64]wire.BlockFlags
	notCov        string
	lowConfidence bool
	deltas        int
	lastRead      int64 // last block read from a slot
}

func monoNow() int64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return ts.Nano()
}

// wallToMono converts an API-server wall time (node clocks are NTP-synced
// to it) to this node's monotonic clock, which bpf_ktime_get_ns uses.
func wallToMono(wall int64) int64 {
	return monoNow() + (wall - time.Now().UnixNano())
}

func tick() (int64, string) {
	var ts unix.Timespec
	if err := unix.ClockGetres(unix.CLOCK_MONOTONIC_COARSE, &ts); err == nil && ts.Nano() > 0 {
		return ts.Nano(), "clock_getres(CLOCK_MONOTONIC_COARSE)"
	}
	return int64(10 * time.Millisecond), "fallback 10ms"
}

func kernelRelease() string {
	var u unix.Utsname
	if unix.Uname(&u) != nil {
		return ""
	}
	return unix.ByteSliceToString(u.Release[:])
}

// Resolver finds a target's pod and container cgroup directories. The probe
// uses FindCgroups; tests point it at other cgroups.
type Resolver func(pod probeenv.Pod, c probeenv.Container) (podDir, ctrDir string, err error)

// podDirs caches pod directories: finding one walks the cgroup tree.
var podDirs = map[string]string{}

// FindCgroups resolves pods by UID and containers by container ID under the
// host's cgroup root.
func FindCgroups(pod probeenv.Pod, c probeenv.Container) (string, string, error) {
	podDir, ok := podDirs[pod.UID]
	if !ok {
		var err error
		podDir, err = cgroupfs.FindPod(HostCgroupRoot, pod.UID)
		if err != nil {
			return "", "", err
		}
		podDirs[pod.UID] = podDir
	}
	dir, err := cgroupfs.FindContainer(podDir, c.ContainerID)
	return podDir, dir, err
}

// Run runs the probe until the end time or ctx is cancelled.
func Run(ctx context.Context, cfg *probeenv.Config, stdout io.Writer) error {
	return RunWith(ctx, cfg, stdout, FindCgroups)
}

// RunWith is Run with another cgroup resolver.
func RunWith(ctx context.Context, cfg *probeenv.Config, stdout io.Writer, resolve Resolver) error {
	p := &Probe{
		cfg:      cfg,
		out:      wire.NewWriter(stdout),
		byIdx:    map[uint32]*target{},
		corr:     map[corrKey]corrVal{},
		cum:      map[wire.Key]*hist.H{},
		flagSent: map[int64]wire.BlockFlags{},
		lastRead: -1,
	}
	tickNs, tickSrc := tick()
	nohz, _ := os.ReadFile("/sys/devices/system/cpu/nohz_full")
	hdr := wire.Header{
		Kind: wire.KindHeader, Schema: wire.Schema, Node: cfg.Node, Kernel: kernelRelease(),
		TickNs: tickNs, TickSource: tickSrc,
		NohzFull: strings.TrimSpace(string(nohz)),
	}
	fail := func(err error) error {
		hdr.Error = err.Error()
		_ = p.out.Write(0, &hdr)
		return err
	}

	if _, err := os.Stat(HostCgroupRoot + "/cgroup.controllers"); err != nil {
		return fail(fmt.Errorf("the node does not use cgroup v2 (no %s/cgroup.controllers)", HostCgroupRoot))
	}
	if err := p.findTargets(resolve); err != nil {
		return fail(err)
	}
	for _, t := range p.targets {
		hdr.Targets = append(hdr.Targets, t.status)
	}

	bp, err := bpfload.Load()
	if err != nil {
		if errors.Is(err, unix.EPERM) || strings.Contains(err.Error(), "operation not permitted") {
			err = fmt.Errorf("EPERM (lockdown, capabilities or seccomp): %w", err)
		}
		return fail(err)
	}
	p.bpf = bp
	defer bp.Close()
	hdr.PerCPUCfsRq = bp.Kernel.PerCPUCfsRq
	hdr.TaskThrottle = bp.Kernel.TaskThrottling
	queuedOnly := !bp.Kernel.HasBWConstrain && hdr.NohzFull != ""
	hdr.LowConfidence = queuedOnly
	p.lowConfidence = queuedOnly

	p.monoStart = wallToMono(cfg.CountStartWall)
	p.monoStop = wallToMono(cfg.CountStopWall)
	p.monoEnd = wallToMono(cfg.EndWallNs)
	for _, t := range p.targets {
		if !t.status.Found || !t.status.Quota {
			continue
		}
		t.tracker = runs.New(runs.Config{
			TickNs: tickNs, PeriodNs: t.status.PeriodUs * 1000, CountStartNs: p.monoStart, CountStopNs: p.monoStop,
			GridMilli: t.ctr.GridMilli, QueuedOnly: queuedOnly,
		})
	}
	if err := p.fillMaps(); err != nil {
		return fail(err)
	}
	if err := bp.Attach(); err != nil {
		return fail(err)
	}
	hdr.Hooks = bp.Hooks // in attach order
	hdr.AttachWallNs = time.Now().UnixNano()
	if err := p.out.Write(0, &hdr); err != nil {
		return err
	}
	return p.loop(ctx)
}

// findTargets locates every target container's cgroup.
func (p *Probe) findTargets(resolve Resolver) error {
	shared, _ := cgroupfs.ReadCpuset("/sys/fs/cgroup")
	var idx uint32
	for _, pod := range p.cfg.Pods {
		for _, c := range pod.Containers {
			if idx >= maxCtrs {
				return fmt.Errorf("more than %d target containers on one node", maxCtrs)
			}
			t := &target{idx: idx, pod: pod, ctr: c}
			t.status = wire.TargetStatus{Pod: pod.Name, Container: c.Name}
			idx++
			p.targets = append(p.targets, t)
			p.byIdx[t.idx] = t
			podDir, dir, err := resolve(pod, c)
			if err != nil {
				t.status.Error = err.Error()
				continue
			}
			t.podDir, t.dir = podDir, dir
			t.cgid, err = cgroupfs.ID(dir)
			if err != nil {
				t.status.Error = err.Error()
				continue
			}
			podMax := cgroupfs.CPUMax{QuotaUs: -1}
			if podDir != dir {
				if m, err := cgroupfs.ReadCPUMax(podDir); err == nil {
					podMax = m
				}
			}
			t.max, err = cgroupfs.ReadCPUMax(dir)
			if err != nil {
				t.status.Error = "read cpu.max: " + err.Error()
				continue
			}
			if b, err := cgroupfs.ReadCPUMaxBurst(dir); err == nil && b > 0 {
				t.status.BurstUs = b
			}
			t.status.Found = true
			t.status.Quota = t.max.Limited() || podMax.Limited()
			if t.max.Limited() {
				t.status.QuotaUs = t.max.QuotaUs
				t.status.PeriodUs = t.max.PeriodUs
			} else {
				t.status.PeriodUs = podMax.PeriodUs
			}
			if t.status.PeriodUs <= 0 {
				t.status.PeriodUs = 100000
			}
			cs, _ := cgroupfs.ReadCpuset(dir)
			t.status.Exclusive = cgroupfs.Exclusive(cs, shared)
		}
	}
	return nil
}

func addrKey(s string) (bpfobj.ProbeAddrKey, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return bpfobj.ProbeAddrKey{}, false
	}
	return bpfobj.ProbeAddrKey{A: a.As16()}, true
}

// fillMaps writes the configuration into the maps before attaching.
func (p *Probe) fillMaps() error {
	m := p.bpf.Coll.Maps
	zero := uint32(0)
	rc := bpfobj.ProbeRunCfg{
		CountStartNs: uint64(p.monoStart), CountStopNs: uint64(p.monoStop),
		BlockNs: uint64(p.cfg.BlockNs), MaxRequestNs: uint64(p.cfg.MaxRequestNs),
	}
	if err := m["cfg"].Put(zero, rc); err != nil {
		return fmt.Errorf("cfg: %w", err)
	}
	for s := uint32(0); s < nslots; s++ {
		if err := m["slot_tags"].Put(s, uint64(s)); err != nil {
			return err
		}
	}
	for _, a := range p.cfg.NodeAddrs {
		if k, ok := addrKey(a); ok {
			if err := m["node_addrs"].Put(k, uint8(1)); err != nil {
				return err
			}
		}
	}
	for _, t := range p.targets {
		if !t.status.Found || !t.status.Quota {
			continue
		}
		cc := bpfobj.ProbeCtrCfg{PeriodNs: uint64(t.status.PeriodUs) * 1000, Used: 1, OnlyPort: uint32(t.ctr.OnlyPort)}
		if err := m["ctr_cfgs"].Put(t.idx, cc); err != nil {
			return err
		}
		if err := m["targets"].Put(t.cgid, bpfobj.ProbeTargetVal{Ctr: t.idx, Own: 1}); err != nil {
			return err
		}
		for _, child := range cgroupfs.Children(t.dir, 2) {
			if id, err := cgroupfs.ID(child); err == nil {
				_ = m["targets"].Put(id, bpfobj.ProbeTargetVal{Ctr: t.idx, Own: 0})
			}
		}
		for _, port := range t.ctr.Ports {
			k := bpfobj.ProbePortKey{Ctr: t.idx, Port: uint32(port.Port)}
			if err := m["ports"].Put(k, uint32(port.Flags)); err != nil {
				return err
			}
		}
		t.startStat, _ = cgroupfs.ReadCPUStat(t.dir)
		t.lastStat = t.startStat
		if t.podDir != t.dir {
			if ps, err := cgroupfs.ReadCPUStat(t.podDir); err == nil {
				t.lastPodThr = ps.NrThrottled // the self-check compares deltas
			}
		}
	}
	return nil
}

func (p *Probe) keyOf(ctr uint16, port uint16, kind uint8) (wire.Key, bool) {
	t := p.byIdx[uint32(ctr)]
	if t == nil {
		return wire.Key{}, false
	}
	return wire.Key{Pod: t.pod.Name, Container: t.ctr.Name, Port: int(port), TLSFirst: kind == 1}, true
}

func (p *Probe) curBlock(now int64) int64 {
	if now < p.monoStart {
		return -1
	}
	return (now - p.monoStart) / p.cfg.BlockNs
}

func (p *Probe) loop(ctx context.Context) error {
	rd, err := ringbuf.NewReader(p.bpf.Coll.Maps["corrections"])
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p.readCorrections(rd)
	}()

	sample := time.NewTicker(sampleEvery)
	defer sample.Stop()
	nextRead := int64(2) // first read: slot of block 0, during block 2
	for {
		now := monoNow()
		if now >= p.monoEnd {
			break
		}
		if !p.missTaken && now >= p.monoStart {
			p.missBase, p.missTaken = p.bpf.Misses(), true
		}
		select {
		case <-ctx.Done():
			now = p.monoEnd
		case <-sample.C:
		}
		if ctx.Err() != nil {
			break
		}
		p.sampleAll()
		cur := p.curBlock(now)
		blockStart := p.monoStart + nextRead*p.cfg.BlockNs
		if cur >= nextRead && now >= blockStart+int64(readGrace) {
			p.readBlock(nextRead-2, nextRead)
			p.selfCheck()
			nextRead++
		}
	}

	// Exit order: detach, wait for in-flight programs, empty the ring
	// buffer, then read the open slots and write the summary.
	p.bpf.Detach()
	time.Sleep(200 * time.Millisecond) // let programs already running finish
	_ = rd.Flush()                     // wakes the reader: it reads what is left, then gets ErrFlushed
	wg.Wait()
	_ = rd.Close()
	cur := p.curBlock(monoNow())
	for b := nextRead - 2; b <= cur; b++ {
		if b >= 0 {
			p.readSlot(b)
		}
	}
	p.takeCorrections()
	return p.writeCumulative(wire.KindSummary, true)
}

func (p *Probe) readCorrections(rd *ringbuf.Reader) {
	var ev bpfobj.ProbeCorrEvent
	for {
		rec, err := rd.Read()
		if err != nil {
			return // closed
		}
		if len(rec.RawSample) < 32 {
			continue
		}
		if err := binary.Read(bytes.NewReader(rec.RawSample), binary.LittleEndian, &ev); err != nil {
			continue
		}
		k := corrKey{ctr: ev.Ctr, port: ev.Port, kind: ev.Kind, block: ev.Block, bucket: ev.Bucket}
		p.mu.Lock()
		v := p.corr[k]
		v.count += ev.Dcount
		v.exp += ev.Dexposure
		p.corr[k] = v
		p.mu.Unlock()
	}
}

// sampleAll takes one 10 ms sample of every container.
func (p *Probe) sampleAll() {
	states := p.bpf.Coll.Maps["states"]
	for _, t := range p.targets {
		if t.tracker == nil {
			continue
		}
		var st bpfobj.ProbeCtrState
		if err := states.LookupWithFlags(t.idx, &st, ebpf.LookupLock); err != nil {
			continue
		}
		cs, err := cgroupfs.ReadCPUStat(t.dir)
		if err != nil {
			t.restarted = true
			continue
		}
		now := monoNow()
		s := runs.Sample{
			T: now, UsageUs: cs.UsageUs, Open: st.Open != 0, RunStart: int64(st.RunStart),
			RunNo: st.RunNo, MaxWait: st.MaxWait, Events: st.Events, NThrottled: st.Nthrottled,
			LastClosed: runs.Closed{Start: int64(st.LastClosed.Start), End: int64(st.LastClosed.End),
				MaxWait: st.LastClosed.MaxWait, RunNo: st.LastClosed.RunNo},
		}
		// The lazy close, applied to the copy (user space can't run code
		// under the lock).
		period := t.status.PeriodUs * 1000
		if s.Open && st.Nthrottled == 0 && now-int64(st.LastUnthrottle) > period {
			s.Open = false
			s.LastClosed = runs.Closed{Start: s.RunStart, End: int64(st.LastUnthrottle) + period,
				MaxWait: st.MaxWait, RunNo: st.RunNo}
		}
		t.tracker.Add(s)
	}
}

// selfCheck marks the node not covered when the hooks miss throttles that
// cpu.stat shows (container or pod), or read a zero count right after a
// throttle (an unexpected cfs_rq layout).
func (p *Probe) selfCheck() {
	states := p.bpf.Coll.Maps["states"]
	covs := p.bpf.Coll.Maps["covs"]
	for _, t := range p.targets {
		if t.tracker == nil || p.notCov != "" {
			continue
		}
		cs, err := cgroupfs.ReadCPUStat(t.dir)
		if err != nil {
			continue
		}
		var podThr int64
		if t.podDir != t.dir {
			if ps, err := cgroupfs.ReadCPUStat(t.podDir); err == nil {
				podThr = ps.NrThrottled
			}
		}
		var st bpfobj.ProbeCtrState
		if err := states.LookupWithFlags(t.idx, &st, ebpf.LookupLock); err != nil {
			continue
		}
		var cv bpfobj.ProbeCov
		if err := covs.Lookup(t.idx, &cv); err == nil && cv.ZeroAfterThrottle > t.lastZero {
			p.notCov = "the throttle count read after a throttle was 0 (unexpected cfs_rq layout)"
			t.lastZero = cv.ZeroAfterThrottle
		}
		periods := (cs.NrThrottled - t.lastStat.NrThrottled) + (podThr - t.lastPodThr)
		if periods >= 3 && st.Events == t.lastEvents {
			p.notCov = fmt.Sprintf("cpu.stat shows %d throttled periods the hooks did not see (inlined tg_throttle_down?)", periods)
		}
		// The opposite: a run held open over a whole block with no new
		// throttle and none in cpu.stat. A throttled cfs_rq is refilled and
		// throttled again every period, so this is an unthrottle the hooks
		// missed, and every request since would look throttled.
		if stuckRun(st.Open != 0, st.Nthrottled, st.Events, t.lastEvents, periods, t.checked) {
			p.notCov = fmt.Sprintf("the hooks kept CPUs %v marked throttled for a whole block while cpu.stat counted no throttling (a missed unthrottle)", setCPUs(st.Bits))
		}
		t.checked = true
		t.lastStat = cs
		t.lastPodThr = podThr
		t.lastEvents = st.Events
	}
}

// readSlot reads and zeroes the slot of block b, adding it to the totals,
// and returns the block's histograms.
func (p *Probe) readSlot(b int64) []wire.KeyHist {
	hm := p.bpf.Coll.Maps["hists"]
	slot := uint8(b % nslots)
	// Walk the keys only: each value is 14 KB.
	var keys []bpfobj.ProbeHistKey
	var k, next bpfobj.ProbeHistKey
	var prev any
	for hm.NextKey(prev, &next) == nil {
		k = next
		if k.Slot == slot {
			keys = append(keys, k)
		}
		prev = k
	}
	var v bpfobj.ProbeHist
	var out []wire.KeyHist
	var zero bpfobj.ProbeHist
	for _, key := range keys {
		if err := hm.Lookup(key, &v); err != nil {
			continue
		}
		_ = hm.Update(key, &zero, ebpf.UpdateExist)
		wk, ok := p.keyOf(key.Ctr, key.Port, key.Kind)
		if !ok {
			continue
		}
		var h hist.H
		for i := 0; i < hist.NBuckets; i++ {
			h.Count[i] = int64(v.Count[i])
			h.Exposure[i] = int64(v.Exposure[i])
		}
		if h.Total() == 0 && len(h.Sparse()) == 0 {
			continue
		}
		p.addCum(wk, &h)
		out = append(out, wire.KeyHist{Key: wk, Buckets: h.Sparse()})
	}
	// Retag: the slot's next occupant is block b+3.
	_ = p.bpf.Coll.Maps["slot_tags"].Put(uint32(slot), uint64(b+nslots))
	return out
}

func (p *Probe) addCum(k wire.Key, h *hist.H) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.cum[k]
	if c == nil {
		c = &hist.H{}
		p.cum[k] = c
	}
	c.Add(h)
}

// readBlock emits the delta for final block b, read during block cur.
func (p *Probe) readBlock(b, cur int64) {
	d := wire.Delta{Kind: wire.KindDelta, Block: b, CurBlock: cur, WallNs: time.Now().UnixNano()}
	d.Hists = p.readSlot(b)
	d.Corrections = p.takeCorrections()
	d.Flags = p.changedFlags(cur + 1)
	d.Marks = p.marks(cur)
	d.NotCovered = p.notCov
	d.Seq = p.out.NextSeq()
	_ = p.out.Write(d.Seq, &d)
	p.deltas++
	if p.deltas%checkpoint == 0 {
		_ = p.writeCumulative(wire.KindCheckpoint, false)
	}
}

func (p *Probe) takeCorrections() []wire.Correction {
	p.mu.Lock()
	taken := p.corr
	p.corr = map[corrKey]corrVal{}
	p.mu.Unlock()
	var out []wire.Correction
	for k, v := range taken {
		if v.count == 0 && v.exp == 0 {
			continue
		}
		wk, ok := p.keyOf(k.ctr, k.port, k.kind)
		if !ok {
			continue
		}
		out = append(out, wire.Correction{Key: wk, Block: int64(k.block), Bucket: int(k.bucket), Count: v.count, ExpNs: v.exp})
		var h hist.H
		h.AddBucket(int(k.bucket), v.count, v.exp)
		p.addCum(wk, &h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Block != out[j].Block {
			return out[i].Block < out[j].Block
		}
		return out[i].Key.Less(out[j].Key)
	})
	return out
}

// changedFlags returns the per-block counters that changed, up to block last.
func (p *Probe) changedFlags(last int64) []wire.BlockFlags {
	bm := p.bpf.Coll.Maps["blocks"]
	var out []wire.BlockFlags
	for b := int64(0); b <= last && b < wire.MaxBlocks; b++ {
		var v bpfobj.ProbeBlkCtr
		if bm.Lookup(uint32(b), &v) != nil {
			continue
		}
		f := wire.BlockFlags{Block: b, LateWrites: int64(v.LateWrites), FailedReserves: int64(v.FailedReserves), SlowReader: int64(v.SlowReader)}
		if f.LateWrites == 0 && f.FailedReserves == 0 && f.SlowReader == 0 {
			continue
		}
		if p.flagSent[b] == f {
			continue
		}
		p.flagSent[b] = f
		out = append(out, f)
	}
	return out
}

// marks re-reads every target's cpu.max and records changes in block cur.
func (p *Probe) marks(cur int64) []wire.Mark {
	var out []wire.Mark
	for _, t := range p.targets {
		if !t.status.Found {
			continue
		}
		m, err := cgroupfs.ReadCPUMax(t.dir)
		if err != nil {
			if _, statErr := os.Stat(t.dir); statErr != nil {
				t.restarted = true
			}
			continue
		}
		if m != t.max {
			t.max = m
			out = append(out, wire.Mark{Pod: t.pod.Name, Container: t.ctr.Name, Block: cur, QuotaUs: m.QuotaUs, PeriodUs: m.PeriodUs})
		}
	}
	return out
}

func (p *Probe) writeCumulative(kind string, final bool) error {
	c := wire.Cumulative{Kind: kind, WallNs: time.Now().UnixNano(), Final: final, NotCovered: p.notCov,
		HookMisses: p.missesSinceStart()}
	p.mu.Lock()
	keys := make([]wire.Key, 0, len(p.cum))
	for k := range p.cum {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Less(keys[j]) })
	for _, k := range keys {
		c.Hists = append(c.Hists, wire.KeyHist{Key: k, Buckets: p.cum[k].Sparse()})
	}
	p.mu.Unlock()
	covs := p.bpf.Coll.Maps["covs"]
	for _, t := range p.targets {
		if t.tracker == nil {
			continue
		}
		c.Runs = append(c.Runs, t.tracker.Summary(t.pod.Name, t.ctr.Name, p.lowConfidence))
		var cv bpfobj.ProbeCov
		_ = covs.Lookup(t.idx, &cv)
		cs, _ := cgroupfs.ReadCPUStat(t.dir)
		c.Coverage = append(c.Coverage, wire.Coverage{
			Pod: t.pod.Name, Container: t.ctr.Name,
			NewConns: int64(cv.NewConns), Adopted: int64(cv.Adopted), Requests: int64(cv.Requests),
			HealthExcluded: int64(cv.HealthExcluded), TooLong: int64(cv.TooLong), NoSend: int64(cv.NoSend),
			Corrections: int64(cv.Corrections), EarlyData: int64(cv.EarlyData), ThrottleEvents: int64(cv.ThrottleEvents),
			ZeroAfterThrottle: int64(cv.ZeroAfterThrottle), HookGaps: int64(cv.HookGaps),
			ThrottledPeriods: cs.NrThrottled - t.startStat.NrThrottled,
			ThrottledUs:      cs.ThrottledUs - t.startStat.ThrottledUs,
			Restarted:        t.restarted,
		})
	}
	for b := int64(0); b < wire.MaxBlocks; b++ {
		if f, ok := p.flagSent[b]; ok {
			c.Flags = append(c.Flags, f)
		}
	}
	if final {
		c.Flags = append(c.Flags[:0], p.changedFlagsAll()...)
	}
	c.Seq = p.out.NextSeq()
	return p.out.Write(c.Seq, &c)
}

func (p *Probe) changedFlagsAll() []wire.BlockFlags {
	_ = p.changedFlags(wire.MaxBlocks - 1)
	var out []wire.BlockFlags
	for b := int64(0); b < wire.MaxBlocks; b++ {
		if f, ok := p.flagSent[b]; ok {
			out = append(out, f)
		}
	}
	return out
}

// Main is the probe binary's entry point.
func Main() int {
	cfg, err := probeenv.FromEnv()
	if err != nil {
		w := wire.NewWriter(os.Stdout)
		_ = w.Write(0, &wire.Header{Kind: wire.KindHeader, Schema: wire.Schema, Error: err.Error()})
		return 2
	}
	ctx, stop := signalContext()
	defer stop()
	if err := Run(ctx, cfg, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		return 1
	}
	return 0
}

// missesSinceStart returns each program's skipped runs since the counting
// start (none before it).
func (p *Probe) missesSinceStart() map[string]uint64 {
	if !p.missTaken {
		return nil
	}
	var out map[string]uint64
	for name, n := range p.bpf.Misses() {
		if d := n - p.missBase[name]; d > 0 {
			if out == nil {
				out = map[string]uint64{}
			}
			out[name] = d
		}
	}
	return out
}
