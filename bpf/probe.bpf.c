// SPDX-License-Identifier: GPL-3.0-or-later
//
// kubectl-throttle probe: ties each server-side request of the target
// containers to the time those containers spent inside a CFS-bandwidth
// throttled run. See docs/design.md, "Measurement", for the model.

#include "types.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>
#include <bpf/bpf_core_read.h>

char LICENSE[] SEC("license") = "GPL";

#define MAX_CTRS 64
#define MAX_CPUS 1024
#define CPU_WORDS (MAX_CPUS / 64)
#define NBUCKETS 864
#define SUB_BITS 5
#define NSLOTS 3
#define MAX_BLOCKS 4096
#define NO_BLOCK 0xffffffffffffffffULL

/* Set by the loader before load. */
volatile const __u32 cfs_layout = 0; /* 0: struct cfs_rq **, 1: per-CPU pointer */
volatile const __u32 has_h_nr_queued = 1;
volatile const __u32 has_limbo = 0;

/*
 * The per-CPU runqueues variable. cilium/ebpf only parses typeless ksyms,
 * so it is declared void; the loader rewrites its loads to typed BTF-ID
 * loads (BPF_PSEUDO_BTF_ID), which the kernel resolves from vmlinux BTF
 * without kallsyms.
 */
extern void runqueues __ksym;

/* ---------------------------------------------------------------- */
/* Configuration written by user space. */

struct run_cfg {
	__u64 count_start_ns; /* monotonic; windows starting before it are not counted */
	__u64 count_stop_ns;  /* monotonic; windows starting at or after it are not counted */
	__u64 block_ns;
	__u64 max_request_ns;
};

struct ctr_cfg {
	__u64 period_ns; /* cpu.max period of the container (or its pod) */
	__u32 used;
	__u32 only_port; /* 0: every listening port */
};

struct target_val {
	__u32 ctr;
	__u32 own; /* 1: the container's own cgroup, 0: a child cgroup */
};

struct port_key {
	__u32 ctr;
	__u32 port;
};

#define PORT_LISTEN 1
#define PORT_SKIP 2
#define PORT_HEALTH 4
#define PORT_TLS 8

struct addr_key {
	__u8 a[16];
};

/* ---------------------------------------------------------------- */
/* Throttle state. */

struct run_slot {
	__u64 start;
	__u64 end;
	__u32 max_wait;
	__u32 run_no;
};

struct ctr_state {
	struct bpf_spin_lock lock;
	__u32 nthrottled;
	__u64 bits[CPU_WORDS];      /* CPUs on which the container is throttled */
	__u64 wait_bits[CPU_WORDS]; /* those of them that had queued work when throttled */
	__u32 wait_count;           /* popcount of wait_bits */
	__u32 open;
	__u64 run_start;
	__u64 last_unthrottle;
	__u32 max_wait;
	__u32 run_no;
	__u64 r_ns;
	__u64 events;
	struct run_slot last_closed;
};

/* ---------------------------------------------------------------- */
/* Request histograms. */

struct hist_key {
	__u16 ctr;
	__u16 port;
	__u8 kind; /* 0: requests, 1: first two windows of a TLS connection */
	__u8 slot;
	__u16 pad;
};

struct hist {
	__u64 count[NBUCKETS];
	__u64 exposure[NBUCKETS];
};

struct corr_event {
	__u16 ctr;
	__u16 port;
	__u8 kind;
	__u8 pad[3];
	__u32 bucket;
	__u32 block;
	__s64 dcount;
	__s64 dexposure;
};

struct blk_ctr {
	__u64 late_writes;
	__u64 failed_reserves;
	__u64 slow_reader;
};

struct cov {
	__u64 new_conns;
	__u64 adopted;
	__u64 requests;
	__u64 health_excluded;
	__u64 too_long;
	__u64 no_send;
	__u64 corrections;
	__u64 early_data;
	__u64 throttle_events;
	__u64 zero_after_throttle;
	__u64 hook_gaps; /* windows dropped because a skipped hook run hid a boundary */
};

#define ST_IDLE 0
#define ST_RECV 1
#define ST_SENT 2
#define ST_ADOPT_WAIT 3
#define ST_EXCLUDED 4
#define ST_TOOLONG 5

#define F_COUNT 1    /* this window is counted */
#define F_RECORDED 2 /* this window is in a slot or a correction */
#define F_TAINT 4    /* data before this window went by unseen: its start is unknown */

struct sock_state {
	__u64 start_ns;
	__u64 r_start;
	__u64 rec_block;
	__u64 rec_exp;
	__u32 rec_bucket;
	__u32 win_index;
	/*
	 * The highest sequence end of data a hook saw, and the write_seq after
	 * the last send a hook saw. The kernel skips a tracing program while
	 * another run of it is preempted on the same CPU; these show that a
	 * request or a response went by unseen.
	 */
	__u32 rcv_seen;
	__u32 snd_seen;
	__u16 ctr;
	__u16 port;
	__u8 state;
	__u8 flags;
	__u8 kind;
	__u8 tls;
};

/* ---------------------------------------------------------------- */
/* Maps. */

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct run_cfg);
} cfg SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, MAX_CTRS);
	__type(key, __u32);
	__type(value, struct ctr_cfg);
} ctr_cfgs SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 1024);
	__type(key, __u64);
	__type(value, struct target_val);
} targets SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 4096);
	__type(key, struct port_key);
	__type(value, __u32);
} ports SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 256);
	__type(key, struct addr_key);
	__type(value, __u8);
} node_addrs SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, MAX_CTRS);
	__type(key, __u32);
	__type(value, struct ctr_state);
} states SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 768);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct hist_key);
	__type(value, struct hist);
} hists SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct hist);
} zero_hist SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, NSLOTS);
	__type(key, __u32);
	__type(value, __u64);
} slot_tags SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, MAX_BLOCKS);
	__type(key, __u32);
	__type(value, struct blk_ctr);
} blocks SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, MAX_CTRS);
	__type(key, __u32);
	__type(value, struct cov);
} covs SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_RINGBUF);
	__uint(max_entries, 1 << 22);
} corrections SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 65536);
	__type(key, __u64);
	__type(value, struct sock_state);
} socks SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 65536);
	__type(key, __u64);
	__type(value, __u8);
} not_ours SEC(".maps");

/* Keep the generated Go types for user space. */
const struct corr_event *unused_corr_event __attribute__((unused));
const struct hist_key *unused_hist_key __attribute__((unused));
const struct sock_state *unused_sock_state __attribute__((unused));

/* ---------------------------------------------------------------- */
/* Helpers. */

static __always_inline struct cov *cov_of(__u32 ctr)
{
	return bpf_map_lookup_elem(&covs, &ctr);
}

#define COV_INC(ctr, field)                                       \
	do {                                                      \
		struct cov *__c = cov_of(ctr);                    \
		if (__c)                                          \
			__sync_fetch_and_add(&__c->field, 1);      \
	} while (0)

static __always_inline __u32 fls64(__u64 v)
{
	/* Index of the highest set bit, 1-based; 0 for v == 0. */
	__u32 n = 0;
	if (v >= (1ULL << 32)) { n += 32; v >>= 32; }
	if (v >= (1ULL << 16)) { n += 16; v >>= 16; }
	if (v >= (1ULL << 8)) { n += 8; v >>= 8; }
	if (v >= (1ULL << 4)) { n += 4; v >>= 4; }
	if (v >= (1ULL << 2)) { n += 2; v >>= 2; }
	if (v >= (1ULL << 1)) { n += 1; v >>= 1; }
	return n + (__u32)v;
}

/* Mirrors internal/hist.Bucket: 32 sub-buckets per power of two of microseconds. */
static __always_inline __u32 bucket_of(__u64 ns)
{
	__u64 us = ns / 1000;
	if (us == 0)
		return 0;
	__u32 e = fls64(us) - 1;
	if (e >= 27)
		return NBUCKETS - 1;
	__u64 sub = ((us - (1ULL << e)) << SUB_BITS) >> e;
	return e * (1 << SUB_BITS) + (__u32)sub;
}

static __always_inline struct run_cfg *get_cfg(void)
{
	__u32 zero = 0;
	return bpf_map_lookup_elem(&cfg, &zero);
}

/* Returns NO_BLOCK before the counting start. */
static __always_inline __u64 block_of(struct run_cfg *c, __u64 t)
{
	if (!c->block_ns || t < c->count_start_ns)
		return NO_BLOCK;
	return (t - c->count_start_ns) / c->block_ns;
}

/* Applies the lazy close; the caller holds the lock. */
static __always_inline void lazy_close(struct ctr_state *s, __u64 period, __u64 now)
{
	if (!s->open || s->nthrottled)
		return;
	if (now < s->last_unthrottle || now - s->last_unthrottle <= period)
		return;
	__u64 end = s->last_unthrottle + period;
	if (end > s->run_start)
		s->r_ns += end - s->run_start;
	s->last_closed.start = s->run_start;
	s->last_closed.end = end;
	s->last_closed.max_wait = s->max_wait;
	s->last_closed.run_no = s->run_no;
	s->open = 0;
}

static __always_inline __u64 period_of(__u32 ctr)
{
	struct ctr_cfg *cc = bpf_map_lookup_elem(&ctr_cfgs, &ctr);
	if (!cc || !cc->period_ns)
		return 100000000ULL;
	return cc->period_ns;
}

/* R(t): nanoseconds the container has spent inside throttled runs. */
static __always_inline __u64 read_r(__u32 ctr, __u64 now)
{
	struct ctr_state *s = bpf_map_lookup_elem(&states, &ctr);
	if (!s)
		return 0;
	__u64 period = period_of(ctr);
	__u64 r;
	bpf_spin_lock(&s->lock);
	lazy_close(s, period, now);
	r = s->r_ns;
	if (s->open && now > s->run_start)
		r += now - s->run_start;
	bpf_spin_unlock(&s->lock);
	return r;
}

/* The container's cfs_rq on `cpu`, or 0 when it can't be reached. */
static __always_inline __u64 cfs_rq_of(struct task_group *tg, __u32 cpu)
{
	__u64 field = (__u64)BPF_CORE_READ(tg, cfs_rq);
	if (!field || cpu >= MAX_CPUS)
		return 0;
	if (cfs_layout == 0) {
		__u64 p = 0;
		bpf_probe_read_kernel(&p, sizeof(p), (void *)(field + (__u64)cpu * 8));
		return p;
	}
	void *mine = bpf_per_cpu_ptr(&runqueues, cpu);
	if (!mine)
		return 0;
	/*
	 * pointer - pointer gives the CPU's per-CPU offset as a scalar
	 * (allowed with CAP_PERFMON); the barriers stop the compiler from
	 * reordering it into scalar - pointer, which the verifier rejects.
	 */
	__u64 a = (__u64)mine;
	__u64 b = (__u64)&runqueues;
	asm volatile("" : "+r"(a));
	asm volatile("" : "+r"(b));
	__u64 off = a - b;
	asm volatile("" : "+r"(off));
	return field + off;
}

static __always_inline int throttle_count_of(__u64 cfs)
{
	int cnt = 0;
	if (!cfs)
		return -1;
	bpf_probe_read_kernel(&cnt, sizeof(cnt),
			      (void *)(cfs + bpf_core_field_offset(struct cfs_rq, throttle_count)));
	return cnt;
}

static __always_inline bool queued_work(__u64 cfs)
{
	if (!cfs)
		return false;
	__u32 n = 0;
	if (has_h_nr_queued)
		bpf_probe_read_kernel(&n, sizeof(n),
				      (void *)(cfs + bpf_core_field_offset(struct cfs_rq, h_nr_queued)));
	else
		bpf_probe_read_kernel(&n, sizeof(n),
				      (void *)(cfs + bpf_core_field_offset(struct cfs_rq, h_nr_running)));
	if (n)
		return true;
	if (has_limbo) {
		__u64 head = cfs + bpf_core_field_offset(struct cfs_rq, throttled_limbo_list);
		__u64 next = 0;
		bpf_probe_read_kernel(&next, sizeof(next), (void *)head);
		if (next && next != head)
			return true;
	}
	return false;
}

static __always_inline struct target_val *target_of_tg(struct task_group *tg)
{
	__u64 id = BPF_CORE_READ(tg, css.cgroup, kn, id);
	return bpf_map_lookup_elem(&targets, &id);
}

static __always_inline __u32 rq_cpu(void *data)
{
	struct rq *rq = data;
	return (__u32)BPF_CORE_READ(rq, cpu);
}

/* ---------------------------------------------------------------- */
/* Throttle hooks. */

/*
 * A CPU counts toward the parallelism bound while it is throttled and had
 * queued work when it was throttled: a throttled cfs_rq can't run, so those
 * tasks wait together until the unthrottle. A runqueue that throttles
 * because its only task blocked has nothing queued and does not count.
 */
SEC("fexit/tg_throttle_down")
int BPF_PROG(on_throttle_down, struct task_group *tg, void *data, int ret)
{
	struct target_val *tv = target_of_tg(tg);
	if (!tv || !tv->own)
		return 0;
	__u32 ctr = tv->ctr;
	__u32 cpu = rq_cpu(data);
	if (cpu >= MAX_CPUS)
		return 0;
	__u64 cfs = cfs_rq_of(tg, cpu);
	int cnt = throttle_count_of(cfs);
	bool waiting = queued_work(cfs);
	__u64 now = bpf_ktime_get_ns();
	__u64 period = period_of(ctr);
	struct ctr_state *s = bpf_map_lookup_elem(&states, &ctr);
	if (!s)
		return 0;
	COV_INC(ctr, throttle_events);
	if (cnt == 0)
		COV_INC(ctr, zero_after_throttle);
	if (cnt <= 0)
		return 0;
	__u32 w = (cpu / 64) & (CPU_WORDS - 1);
	__u64 bit = 1ULL << (cpu % 64);
	bpf_spin_lock(&s->lock);
	s->events++;
	lazy_close(s, period, now);
	if (!s->open) {
		s->open = 1;
		s->run_start = now;
		s->run_no++;
		s->max_wait = s->wait_count;
	}
	if (!(s->bits[w] & bit)) {
		s->bits[w] |= bit;
		s->nthrottled++;
	}
	if (waiting && !(s->wait_bits[w] & bit)) {
		s->wait_bits[w] |= bit;
		s->wait_count++;
	}
	if (s->wait_count > s->max_wait)
		s->max_wait = s->wait_count;
	bpf_spin_unlock(&s->lock);
	return 0;
}

SEC("fexit/tg_unthrottle_up")
int BPF_PROG(on_unthrottle_up_exit, struct task_group *tg, void *data, int ret)
{
	struct target_val *tv = target_of_tg(tg);
	if (!tv || !tv->own)
		return 0;
	__u32 ctr = tv->ctr;
	__u32 cpu = rq_cpu(data);
	if (cpu >= MAX_CPUS)
		return 0;
	int cnt = throttle_count_of(cfs_rq_of(tg, cpu));
	if (cnt != 0)
		return 0;
	__u64 now = bpf_ktime_get_ns();
	struct ctr_state *s = bpf_map_lookup_elem(&states, &ctr);
	if (!s)
		return 0;
	__u32 w = (cpu / 64) & (CPU_WORDS - 1);
	__u64 bit = 1ULL << (cpu % 64);
	bpf_spin_lock(&s->lock);
	if (s->bits[w] & bit) {
		s->bits[w] &= ~bit;
		if (s->nthrottled)
			s->nthrottled--;
	}
	if (s->wait_bits[w] & bit) {
		s->wait_bits[w] &= ~bit;
		if (s->wait_count)
			s->wait_count--;
	}
	s->last_unthrottle = now;
	bpf_spin_unlock(&s->lock);
	return 0;
}

/* ---------------------------------------------------------------- */
/* Request windows. */

static __always_inline void block_inc(__u64 block, int which)
{
	if (block >= MAX_BLOCKS)
		return;
	__u32 k = (__u32)block;
	struct blk_ctr *b = bpf_map_lookup_elem(&blocks, &k);
	if (!b)
		return;
	if (which == 0)
		__sync_fetch_and_add(&b->late_writes, 1);
	else if (which == 1)
		__sync_fetch_and_add(&b->failed_reserves, 1);
	else
		__sync_fetch_and_add(&b->slow_reader, 1);
}

static __always_inline void emit_correction(struct sock_state *ss, __u64 block, __u32 bucket,
					    __s64 dcount, __s64 dexp)
{
	struct corr_event *e = bpf_ringbuf_reserve(&corrections, sizeof(*e), 0);
	if (!e) {
		block_inc(block, 1);
		return;
	}
	e->ctr = ss->ctr;
	e->port = ss->port;
	e->kind = ss->kind;
	e->pad[0] = e->pad[1] = e->pad[2] = 0;
	e->bucket = bucket;
	e->block = (__u32)block;
	e->dcount = dcount;
	e->dexposure = dexp;
	bpf_ringbuf_submit(e, 0);
	COV_INC(ss->ctr, corrections);
}

/*
 * Adds (dcount, dexp) for one window at `bucket` of `block`: into the
 * block's slot while it is writable, otherwise as a correction event.
 */
static __always_inline void put(struct run_cfg *c, struct sock_state *ss, __u64 block,
				__u32 bucket, __s64 dcount, __s64 dexp)
{
	if (bucket >= NBUCKETS)
		bucket = NBUCKETS - 1;
	__u64 now = bpf_ktime_get_ns();
	__u64 cur = block_of(c, now);
	if (cur == NO_BLOCK || block + 1 < cur) {
		emit_correction(ss, block, bucket, dcount, dexp);
		return;
	}
	__u32 slot = (__u32)(block % NSLOTS);
	__u64 *tag = bpf_map_lookup_elem(&slot_tags, &slot);
	if (!tag || *tag != block) {
		/* The reader has not retagged this slot yet. */
		block_inc(block, 2);
		emit_correction(ss, block, bucket, dcount, dexp);
		return;
	}
	struct hist_key k = {
		.ctr = ss->ctr,
		.port = ss->port,
		.kind = ss->kind,
		.slot = (__u8)slot,
	};
	struct hist *h = bpf_map_lookup_elem(&hists, &k);
	if (!h) {
		__u32 zero = 0;
		struct hist *z = bpf_map_lookup_elem(&zero_hist, &zero);
		if (!z)
			return;
		bpf_map_update_elem(&hists, &k, z, BPF_NOEXIST);
		h = bpf_map_lookup_elem(&hists, &k);
		if (!h) {
			emit_correction(ss, block, bucket, dcount, dexp);
			return;
		}
	}
	/* Bound the index again right at the access, for the verifier only:
	 * the clamp at the top already holds, so this never returns. Verifiers
	 * before 6.6 lose that bound by here and reject the program as an
	 * unbounded map access (seen on 5.15 and 6.1 in on_sendpages). The
	 * barrier keeps clang from dropping the check as redundant. */
	barrier_var(bucket);
	if (bucket >= NBUCKETS)
		return;
	__sync_fetch_and_add(&h->count[bucket], (__u64)dcount);
	__sync_fetch_and_add(&h->exposure[bucket], (__u64)dexp);
	/* Recheck: the read of this slot starts at block + 2 plus a grace. */
	__u64 after = block_of(c, bpf_ktime_get_ns());
	if (after != NO_BLOCK && after >= block + 2) {
		for (int i = 0; i < 8; i++) {
			__u64 b = block + (__u64)i * NSLOTS;
			if (b > after + 1)
				break;
			block_inc(b, 0);
		}
	}
}

/* Records the window at its current latency, moving it if it was recorded. */
static __always_inline void record(struct run_cfg *c, struct sock_state *ss, __u64 now)
{
	__u64 lat = now > ss->start_ns ? now - ss->start_ns : 0;
	__u64 r = read_r(ss->ctr, now);
	__u64 exp = r > ss->r_start ? r - ss->r_start : 0;
	if (exp > lat)
		exp = lat;
	__u64 block = block_of(c, ss->start_ns);
	if (block == NO_BLOCK)
		return;
	if (lat > c->max_request_ns) {
		if (ss->flags & F_RECORDED)
			put(c, ss, ss->rec_block, ss->rec_bucket, -1, -(__s64)ss->rec_exp);
		ss->flags &= ~F_RECORDED;
		ss->state = ST_TOOLONG;
		COV_INC(ss->ctr, too_long);
		return;
	}
	__u32 b = bucket_of(lat);
	if (ss->flags & F_RECORDED) {
		if (b == ss->rec_bucket && exp == ss->rec_exp)
			return;
		put(c, ss, ss->rec_block, ss->rec_bucket, -1, -(__s64)ss->rec_exp);
	} else {
		COV_INC(ss->ctr, requests);
	}
	put(c, ss, block, b, 1, (__s64)exp);
	ss->flags |= F_RECORDED;
	ss->rec_block = block;
	ss->rec_bucket = b;
	ss->rec_exp = exp;
}

static __always_inline void start_window(struct run_cfg *c, struct sock_state *ss, __u64 now)
{
	ss->start_ns = now;
	ss->r_start = read_r(ss->ctr, now);
	ss->state = ST_RECV;
	ss->flags = 0;
	if (now >= c->count_start_ns && now < c->count_stop_ns)
		ss->flags |= F_COUNT;
	ss->kind = (ss->tls && ss->win_index < 2) ? 1 : 0;
	ss->win_index++;
}

static __always_inline bool ours(struct sock *sk, __u32 *ctr_out, __u32 *port_flags,
				 __u16 *lport_out)
{
	__u64 id = BPF_CORE_READ(sk, sk_cgrp_data.cgroup, kn, id);
	struct target_val *tv = bpf_map_lookup_elem(&targets, &id);
	if (!tv)
		return false;
	__u16 lport = BPF_CORE_READ(sk, __sk_common.skc_num);
	struct ctr_cfg *cc = bpf_map_lookup_elem(&ctr_cfgs, &tv->ctr);
	if (!cc || !cc->used)
		return false;
	if (cc->only_port && cc->only_port != lport)
		return false;
	struct port_key pk = { .ctr = tv->ctr, .port = lport };
	__u32 *pf = bpf_map_lookup_elem(&ports, &pk);
	__u32 flags = pf ? *pf : 0;
	if ((flags & PORT_SKIP) && !cc->only_port)
		return false;
	*ctr_out = tv->ctr;
	*port_flags = flags;
	*lport_out = lport;
	return true;
}

static __always_inline bool peer_is_node(struct sock *sk)
{
	struct addr_key k = {};
	__u16 fam = BPF_CORE_READ(sk, __sk_common.skc_family);
	if (fam == AF_INET) {
		__u32 a = BPF_CORE_READ(sk, __sk_common.skc_daddr);
		k.a[10] = 0xff;
		k.a[11] = 0xff;
		__builtin_memcpy(&k.a[12], &a, 4);
	} else {
		bpf_core_read(&k.a, 16, &sk->__sk_common.skc_v6_daddr);
	}
	return bpf_map_lookup_elem(&node_addrs, &k) != NULL;
}

/* Creates the tracked entry for a server socket of a target container. */
static __always_inline struct sock_state *track(struct sock *sk, __u64 cookie, __u8 state,
						 bool require_listen)
{
	__u32 ctr = 0, pflags = 0;
	__u16 lport = 0;
	if (!ours(sk, &ctr, &pflags, &lport)) {
		__u8 one = 1;
		bpf_map_update_elem(&not_ours, &cookie, &one, BPF_ANY);
		return NULL;
	}
	if (require_listen && !(pflags & PORT_LISTEN)) {
		__u8 one = 1;
		bpf_map_update_elem(&not_ours, &cookie, &one, BPF_ANY);
		return NULL;
	}
	struct sock_state ns = {};
	ns.ctr = (__u16)ctr;
	ns.port = lport;
	ns.state = state;
	ns.tls = (pflags & PORT_TLS) ? 1 : 0;
	ns.rec_block = NO_BLOCK;
	ns.rcv_seen = BPF_CORE_READ((struct tcp_sock *)sk, rcv_nxt);
	ns.snd_seen = BPF_CORE_READ((struct tcp_sock *)sk, write_seq);
	if ((pflags & PORT_HEALTH) && peer_is_node(sk)) {
		ns.state = ST_EXCLUDED;
		COV_INC(ctr, health_excluded);
	}
	bpf_map_update_elem(&socks, &cookie, &ns, BPF_NOEXIST);
	return bpf_map_lookup_elem(&socks, &cookie);
}

static __always_inline void learn_listen_port(struct sock *sk)
{
	__u64 id = BPF_CORE_READ(sk, sk_cgrp_data.cgroup, kn, id);
	struct target_val *tv = bpf_map_lookup_elem(&targets, &id);
	if (!tv)
		return;
	__u16 lport = BPF_CORE_READ(sk, __sk_common.skc_num);
	struct port_key pk = { .ctr = tv->ctr, .port = lport };
	__u32 *pf = bpf_map_lookup_elem(&ports, &pk);
	if (pf) {
		__sync_fetch_and_or(pf, PORT_LISTEN);
		return;
	}
	__u32 v = PORT_LISTEN;
	bpf_map_update_elem(&ports, &pk, &v, BPF_NOEXIST);
}

/* New data beyond rcv_nxt; retransmissions and pure ACKs carry none. */
static __always_inline bool new_data(struct sock *sk, struct sk_buff *skb, bool syn_ok)
{
	__u32 seqs[2] = {};
	__u8 flags = 0;
	bpf_core_read(&seqs, sizeof(seqs), &skb->cb);
	bpf_core_read(&flags, 1, &skb->cb[12]);
	__u32 len = seqs[1] - seqs[0];
	if (flags & TCPHDR_SYN) {
		if (!syn_ok)
			return false;
		len -= 1;
	}
	if (flags & TCPHDR_FIN)
		len -= 1;
	if ((__s32)len <= 0)
		return false;
	if (syn_ok)
		return true;
	struct tcp_sock *tp = (struct tcp_sock *)sk;
	__u32 rcv_nxt = BPF_CORE_READ(tp, rcv_nxt);
	return (__s32)(seqs[1] - rcv_nxt) > 0;
}

/*
 * The send in progress on this task: tcp_sendmsg_locked() can process
 * received segments of its own socket before its fexit (backlog flushes),
 * and those compare with write_seq at the start of the send. It is kept per
 * task, so it follows the task to another CPU, and it is used only while the
 * send has bytes left to copy (write_seq - ws0 < size): a send whose fexit
 * was skipped leaves a record that no later receive matches once it copied
 * everything. A partial send with a skipped fexit is cleared by the task's
 * next recvmsg, close or send.
 */
struct sending {
	__u64 cookie;
	__u32 ws0;
	__u32 size;
};

struct {
	__uint(type, BPF_MAP_TYPE_TASK_STORAGE);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, int);
	__type(value, struct sending);
} sending SEC(".maps");

/* write_seq less the send in progress, which its fexit will see. */
static __always_inline __u32 sent_seq(struct sock *sk, __u64 cookie)
{
	__u32 ws = BPF_CORE_READ((struct tcp_sock *)sk, write_seq);
	struct sending *sn = bpf_task_storage_get(&sending, bpf_get_current_task_btf(), 0, 0);
	/* The send holds the socket lock while it flushes the backlog. */
	if (sn && sn->cookie == cookie && ws - sn->ws0 < sn->size && BPF_CORE_READ(sk, sk_lock.owned))
		return sn->ws0;
	return ws;
}

SEC("tp_btf/inet_sock_set_state")
int BPF_PROG(on_set_state, const struct sock *csk, const int oldstate, const int newstate)
{
	struct sock *sk = (struct sock *)csk;
	if (newstate == TCP_LISTEN) {
		learn_listen_port(sk);
		return 0;
	}
	__u64 cookie = bpf_get_socket_cookie(sk);
	if ((newstate == TCP_FIN_WAIT1 || newstate == TCP_LAST_ACK) && oldstate != newstate) {
		/*
		 * The app closed or shut down its side: tcp_send_fin() adds one
		 * to write_seq for the FIN. It is not a response.
		 */
		struct sock_state *ss = bpf_map_lookup_elem(&socks, &cookie);
		if (ss)
			ss->snd_seen++;
		return 0;
	}
	if (newstate == TCP_CLOSE) {
		struct sock_state *ss = bpf_map_lookup_elem(&socks, &cookie);
		if (ss && ss->state == ST_RECV && (ss->flags & (F_COUNT | F_RECORDED | F_TAINT)) == F_COUNT) {
			if ((__s32)(sent_seq(sk, cookie) - ss->snd_seen) > 0)
				COV_INC(ss->ctr, hook_gaps); /* answered, but no send hook ran */
			else
				COV_INC(ss->ctr, no_send); /* a request that got no response */
		} else if (ss && ss->state == ST_SENT &&
			   (ss->flags & (F_COUNT | F_RECORDED)) == (F_COUNT | F_RECORDED) &&
			   (__s32)(sent_seq(sk, cookie) - ss->snd_seen) > 0) {
			/*
			 * The response went on after the last send a hook saw (its
			 * FIN is already in snd_seen), so its recorded end is too
			 * early: take it out.
			 */
			struct run_cfg *c = get_cfg();
			if (c) {
				put(c, ss, ss->rec_block, ss->rec_bucket, -1, -(__s64)ss->rec_exp);
				COV_INC(ss->ctr, hook_gaps);
			}
		}
		bpf_map_delete_elem(&socks, &cookie);
		bpf_map_delete_elem(&not_ours, &cookie);
		return 0;
	}
	if (oldstate == TCP_SYN_RECV && newstate == TCP_ESTABLISHED) {
		/* A passive open: a server socket for certain. */
		learn_listen_port(sk);
		struct sock_state *ss = bpf_map_lookup_elem(&socks, &cookie);
		if (ss) {
			/* Tracked by an early-data hook already. */
			COV_INC(ss->ctr, new_conns);
			return 0;
		}
		ss = track(sk, cookie, ST_IDLE, false);
		if (!ss)
			return 0;
		COV_INC(ss->ctr, new_conns);
		/*
		 * Data came with the SYN (TFO) and no early hook saw it: a request
		 * the probe cannot time. track() put rcv_seen past it already.
		 */
		if (ss->state == ST_IDLE && BPF_CORE_READ((struct tcp_sock *)sk, bytes_received) > 0) {
			struct run_cfg *c = get_cfg();
			__u64 now = bpf_ktime_get_ns();
			if (c && now >= c->count_start_ns && now < c->count_stop_ns)
				COV_INC(ss->ctr, hook_gaps);
		}
	}
	return 0;
}

static __always_inline int on_data(struct sock *sk, struct sk_buff *skb, bool early)
{
	__u64 cookie = bpf_get_socket_cookie(sk);
	struct sock_state *ss = bpf_map_lookup_elem(&socks, &cookie);
	if (!ss) {
		if (bpf_map_lookup_elem(&not_ours, &cookie))
			return 0;
		if (early) {
			if (!new_data(sk, skb, true))
				return 0;
			ss = track(sk, cookie, ST_IDLE, false);
			if (ss)
				COV_INC(ss->ctr, early_data);
		} else if (BPF_CORE_READ((struct tcp_sock *)sk, bytes_received) == 0) {
			/*
			 * Opened before the probe started (or its open was missed),
			 * but nothing was received yet: this data starts the first
			 * request, so it is counted.
			 */
			ss = track(sk, cookie, ST_IDLE, true);
			if (ss && ss->state == ST_IDLE)
				COV_INC(ss->ctr, adopted);
		} else {
			/*
			 * Opened and used before the probe started: the data may be
			 * the middle of a request, so windows start after its first
			 * send.
			 */
			ss = track(sk, cookie, ST_ADOPT_WAIT, true);
			if (ss && ss->state == ST_ADOPT_WAIT)
				COV_INC(ss->ctr, adopted);
			return 0;
		}
		if (!ss)
			return 0;
	}
	if (ss->state == ST_EXCLUDED)
		return 0;
	struct tcp_sock *tp = (struct tcp_sock *)sk;
	__u32 seqs[2] = {};
	bpf_core_read(&seqs, sizeof(seqs), &skb->cb);
	__u32 old_rcv = ss->rcv_seen;
	/*
	 * In-order data the kernel took before this segment that no hook saw
	 * (rcv_nxt is not yet moved by this segment at fentry). Out-of-order
	 * segments do not move rcv_nxt, so reordering is not mistaken for it.
	 */
	bool rcv_unseen = (__s32)(BPF_CORE_READ(tp, rcv_nxt) - old_rcv) > 0;
	bool nd = new_data(sk, skb, early);
	/*
	 * Every segment a hook sees moves rcv_seen, data or not (a FIN), except
	 * that one without data must not hide data that went by unseen before
	 * it: the next send has to find it.
	 */
	if ((__s32)(seqs[1] - old_rcv) > 0 && (nd || !rcv_unseen))
		ss->rcv_seen = seqs[1];
	if (ss->state == ST_ADOPT_WAIT)
		return 0;
	if (!nd)
		return 0;
	/*
	 * new_data cannot compare with rcv_nxt before ESTABLISHED; a
	 * retransmitted SYN or segment there carries nothing new.
	 */
	if (early && (__s32)(seqs[1] - old_rcv) <= 0)
		return 0;
	struct run_cfg *c = get_cfg();
	if (!c)
		return 0;
	__u32 ws = sent_seq(sk, cookie);
	bool snd_unseen = (__s32)(ws - ss->snd_seen) > 0;
	if (ss->state == ST_RECV) {
		if (!snd_unseen)
			return 0; /* more of the same request */
		/*
		 * The app sent since this window started, but no send hook ran:
		 * its end is unknown, so drop it rather than merge it with this
		 * new request.
		 */
		if ((ss->flags & (F_COUNT | F_TAINT)) == F_COUNT)
			COV_INC(ss->ctr, hook_gaps);
	} else if (ss->state == ST_SENT && snd_unseen) {
		/*
		 * The previous response went on after the last send a hook saw,
		 * so its recorded end is too early: take it out.
		 */
		if ((ss->flags & (F_COUNT | F_RECORDED)) == (F_COUNT | F_RECORDED)) {
			put(c, ss, ss->rec_block, ss->rec_bucket, -1, -(__s64)ss->rec_exp);
			COV_INC(ss->ctr, hook_gaps);
		}
	}
	/* Never back: a send hook may have moved it past the record's start. */
	if ((__s32)(ws - ss->snd_seen) > 0)
		ss->snd_seen = ws;
	start_window(c, ss, bpf_ktime_get_ns());
	if (!early && rcv_unseen) {
		/* This request's first bytes went by unseen: its start is unknown. */
		ss->flags |= F_TAINT;
		if (ss->flags & F_COUNT)
			COV_INC(ss->ctr, hook_gaps);
	}
	return 0;
}

SEC("fentry/tcp_rcv_established")
int BPF_PROG(on_rcv_established, struct sock *sk, struct sk_buff *skb)
{
	return on_data(sk, skb, false);
}

SEC("fentry/tcp_rcv_state_process")
int BPF_PROG(on_rcv_state_process, struct sock *sk, struct sk_buff *skb)
{
	if (BPF_CORE_READ(sk, __sk_common.skc_state) != TCP_SYN_RECV)
		return 0;
	return on_data(sk, skb, true);
}

/*
 * A passive TFO open: tcp_try_fastopen() returns the child it created for a
 * SYN carrying data, with the data already queued. tcp_fastopen_add_skb()
 * cannot be relied on for this: GCC splits it (tcp_fastopen_add_skb.part.0)
 * and the TFO path calls the split-off part, past the fentry.
 */
SEC("fexit/tcp_try_fastopen")
int BPF_PROG(on_try_fastopen, struct sock *sk, struct sk_buff *skb, void *req, void *foc,
	     void *dst, struct sock *child)
{
	if (!child)
		return 0;
	__u64 cookie = bpf_get_socket_cookie(child);
	if (bpf_map_lookup_elem(&socks, &cookie))
		return 0; /* the fentry on tcp_fastopen_add_skb already saw it */
	__u32 seqs[2] = {};
	__u8 tflags = 0;
	bpf_core_read(&seqs, sizeof(seqs), &skb->cb);
	bpf_core_read(&tflags, 1, &skb->cb[12]);
	/* end_seq counts the SYN and a FIN as one each. */
	if ((__s32)(seqs[1] - seqs[0] - 1 - ((tflags & TCPHDR_FIN) ? 1 : 0)) <= 0)
		return 0; /* no data beyond the SYN */
	struct sock_state *ss = track(child, cookie, ST_IDLE, false);
	if (!ss || ss->state != ST_IDLE)
		return 0;
	COV_INC(ss->ctr, early_data);
	struct run_cfg *c = get_cfg();
	if (!c)
		return 0;
	ss->rcv_seen = seqs[1];
	ss->snd_seen = BPF_CORE_READ((struct tcp_sock *)child, write_seq);
	start_window(c, ss, bpf_ktime_get_ns());
	return 0;
}

SEC("fentry/tcp_fastopen_add_skb")
int BPF_PROG(on_fastopen_add_skb, struct sock *sk, struct sk_buff *skb)
{
	return on_data(sk, skb, true);
}

static __always_inline void send_clear(struct sock *sk)
{
	struct sending *sn = bpf_task_storage_get(&sending, bpf_get_current_task_btf(), 0, 0);
	if (sn && sn->cookie == bpf_get_socket_cookie(sk))
		sn->cookie = 0;
}

static __always_inline int send_begin(struct sock *sk, __u64 size)
{
	/*
	 * Every send, tracked or not: a backlog flush inside it can start
	 * tracking its socket.
	 */
	struct sending *sn = bpf_task_storage_get(&sending, bpf_get_current_task_btf(), 0,
						  BPF_LOCAL_STORAGE_GET_F_CREATE);
	if (!sn)
		return 0;
	sn->cookie = bpf_get_socket_cookie(sk);
	sn->ws0 = BPF_CORE_READ((struct tcp_sock *)sk, write_seq);
	sn->size = size > 0x7fffffff ? 0x7fffffff : (__u32)size;
	return 0;
}

static __always_inline int on_send(struct sock *sk, long ret)
{
	__u64 cookie = bpf_get_socket_cookie(sk);
	send_clear(sk);
	if (ret <= 0)
		return 0;
	struct sock_state *ss = bpf_map_lookup_elem(&socks, &cookie);
	if (!ss)
		return 0;
	struct tcp_sock *tp = (struct tcp_sock *)sk;
	__u32 ws = BPF_CORE_READ(tp, write_seq);
	/* write_seq before this send: anything past snd_seen went out unseen. */
	bool send_unseen = (__s32)(ws - (__u32)ret - ss->snd_seen) > 0;
	ss->snd_seen = ws;
	__u32 rn = BPF_CORE_READ(tp, rcv_nxt);
	bool unseen = (__s32)(rn - ss->rcv_seen) > 0;
	/* Never lower it: with a hole, rcv_seen may already be past rcv_nxt. */
	if (unseen)
		ss->rcv_seen = rn;
	if (ss->state == ST_ADOPT_WAIT) {
		ss->state = ST_IDLE;
		return 0;
	}
	if (unseen && (ss->state == ST_SENT || ss->state == ST_IDLE ||
		       (ss->state == ST_RECV && send_unseen))) {
		/*
		 * A request arrived that no receive hook saw, and this is its
		 * response (or, in RECV, the previous response also went out
		 * unseen, so this window would span two requests): leave what
		 * was recorded and ignore sends until the next request.
		 */
		__u64 now = bpf_ktime_get_ns();
		struct run_cfg *c = get_cfg();
		/* In RECV the open window's own request is lost too. */
		if (ss->state == ST_RECV && (ss->flags & (F_COUNT | F_TAINT)) == F_COUNT)
			COV_INC(ss->ctr, hook_gaps);
		/* In SENT with the last response's tail unseen, its end is too early. */
		if (c && ss->state == ST_SENT && send_unseen &&
		    (ss->flags & (F_COUNT | F_RECORDED)) == (F_COUNT | F_RECORDED)) {
			put(c, ss, ss->rec_block, ss->rec_bucket, -1, -(__s64)ss->rec_exp);
			ss->flags &= ~F_RECORDED;
			COV_INC(ss->ctr, hook_gaps);
		}
		if (c && now >= c->count_start_ns && now < c->count_stop_ns)
			COV_INC(ss->ctr, hook_gaps);
		ss->state = ST_IDLE;
		ss->win_index++;
		return 0;
	}
	if (ss->state != ST_RECV && ss->state != ST_SENT)
		return 0;
	ss->state = ST_SENT;
	if ((ss->flags & (F_COUNT | F_TAINT)) != F_COUNT)
		return 0;
	struct run_cfg *c = get_cfg();
	if (!c)
		return 0;
	record(c, ss, bpf_ktime_get_ns());
	return 0;
}

/*
 * The callers that take the socket lock, not the functions with the fexit:
 * the kernel allows 38 programs on one function's trampoline, and an fentry
 * next to the fexit would halve the sessions a node can run. kTLS calls
 * tcp_sendmsg_locked directly and gets no record.
 */
SEC("fentry/tcp_sendmsg")
int BPF_PROG(on_sendmsg_begin, struct sock *sk, struct msghdr *msg, __u64 size)
{
	return send_begin(sk, size);
}

SEC("fentry/tcp_sendpage")
int BPF_PROG(on_sendpages_begin, struct sock *sk, struct page *page, int offset, __u64 size)
{
	return send_begin(sk, size);
}

/* No send is in progress on this task here: drop a record a skipped fexit left. */
SEC("fentry/tcp_recvmsg")
int BPF_PROG(on_recvmsg_begin, struct sock *sk)
{
	send_clear(sk);
	return 0;
}

SEC("fentry/tcp_close")
int BPF_PROG(on_close_begin, struct sock *sk)
{
	send_clear(sk);
	return 0;
}

SEC("fexit/tcp_sendmsg_locked")
int BPF_PROG(on_sendmsg_locked, struct sock *sk, struct msghdr *msg, __u64 size, int ret)
{
	return on_send(sk, ret);
}

SEC("fexit/do_tcp_sendpages")
int BPF_PROG(on_sendpages, struct sock *sk, struct page *page, int offset, __u64 size, int flags,
	     long ret)
{
	return on_send(sk, ret);
}
