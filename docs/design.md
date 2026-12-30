# kubectl-throttle: architecture design

## Context
CPU limits on Kubernetes cause CFS-bandwidth throttling, which shows up as tail latency rather than as high CPU
usage. Teams argue "keep or remove CPU limits" without evidence. The per-cgroup totals the kernel already gives
(`cpu.stat` throttled time, `cpu.pressure`) say how much a container was throttled, not whether the slow requests
were the throttled ones; that per-request join is what this tool adds, and it is what justifies an eBPF probe.

Related work: Coroot (eBPF agent and UI) correlates throttling with service SLIs over time; Pixie and Grafana Beyla
(now OpenTelemetry eBPF Instrumentation) measure per-request latency with eBPF but do not attribute it to throttling;
VPA, Goldilocks, KRR and RightSizer size limits from CPU-usage percentiles. Inspektor Gadget needs an installed
DaemonSet, and `kubectl debug node` gives a hostPID, hostNetwork pod with the node's root filesystem at `/host`; both
break the no-install, least-privilege goal. No tool, from the command line and without installing a running
component, ties each request to throttling, suggests a limit for a target throttle share, tests it with an A/B
resize, and writes the change into the user's manifests.

Who runs it: SRE and platform engineers, on demand, when a service's tail latency is in question or before changing
CPU limits. Goal: a kubectl plugin (one binary, plus one probe image it starts) for that workflow. No dashboards, no
DaemonSet, no controller of its own. It is a portfolio project, so it must be honest about precision and safe to
point at production.

## Non-goals (v1)
Dashboards or exporters, a long-running controller, memory limits, cgroup v1, Windows nodes, request-level stats for
multiplexed protocols (HTTP/2, gRPC), lowering a live pod's limit below its original value, resizing pod-level
resources, before/after trials on a single group of pods, an approximate mode for kernels where the throttle hooks
can't attach (such nodes are reported as not covered), creating commits or PRs, load generation, nodes that forbid
these probe pods (GKE Autopilot, EKS Fargate), clusters below Kubernetes 1.30, and kernels below the support floor.

## Roadmap and done criteria
| Release | Contents | Done when |
|---|---|---|
| v0.1 | `observe` (hooks, request windows, report), `cleanup` | ground-truth exposure check and controls pass on the kernel matrix |
| v0.2 | the suggested limit in `observe` | predicted p99 reduction within 30% of the measured one on the ground-truth service |
| v0.3 | `trial` | A/A calibration (4–16 of 200), A/A smoke test and A/B coverage pass (Verification) |
| v0.4 | `patch`, Krew, README with demo and overhead numbers | published on Krew |

## Commands
| Command | Writes to the cluster |
|---|---|
| `observe <workload> [--for 5m] [--container c] [--port p] [--max-share 0.10] [--max-request 30s, at most 120s]` | probe Jobs only; prints the verdict, and for `suspect` the suggested limit and a `trial` command with it (with "can't tell", one at the first grid value, marked as a probe of the effect) |
| `observe --session <id>` | nothing: rebuilds the report from a finished session's final probe summaries |
| `trial <workload> [--container c] --limit X [--for 10m] [--baseline 5m, at least 1m, rounded up to 10 s] [--port p] [--max-request 30s, at most 120s] [--keep] [--seed n] [--force]` | prints its plan and asks; then one Lease, probe Jobs, in-place resize of half the pods |
| `patch <workload> [--container c] -f <file> [--key <yaml path>] --limit X [--write]` | nothing: prints the diff; writes the local file only with `--write` |
| `cleanup [--session <id>] [--dry-run]` | deletes this tool's finished probe Jobs past their 1h rebuild window (all of a session's with `--session`) and stale trial Leases; reverts trials whose Lease has expired, after a prompt; another user's live trial only with `--session` |

`--container` may be left out when exactly one container has a CPU limit and is required when there are several;
for `observe` with no container limit (a pod-level limit only) it is optional and every container is reported. Global:
`--output table|json`, `--tool-namespace` (default `kubectl-throttle`), `--image <ref@sha256:…>`, `--yes`, and the
standard kubeconfig flags from `k8s.io/cli-runtime`, whose `-n/--namespace` is the target namespace. `--max-share`
must be at least 1%.

## Architecture
```
 laptop                                       cluster
 kubectl-throttle ── create Job (nodeName) ─▶ probe Job per node (eBPF, aggregates in kernel maps)
   resolve, preflight ◀─ pods/log NDJSON ────
   report, suggest    ── pods/resize ──────▶ target pods (trial only)
                      ── Lease (renewed) ──▶ trial record and lock (trial only)
```
1. **Resolve** the workload to its top owner, pods, and each pod to node, UID, containers, listening ports and kubelet
   health-check ports. Ports declared as gRPC or HTTP/2 (names `grpc*`, `h2c*`, `http2*`; `appProtocol` `grpc`,
   `kubernetes.io/h2c`) and ports named `metrics`/`*-metrics` are skipped unless `--port` names them; the report lists
   what was skipped.
2. **Preflight**, one clear message per failure:
   - RBAC: SelfSubjectAccessReview for every verb the command needs (list in Security).
   - The tool namespace exists, holds no pods other than this tool's (it must be dedicated, since its policy denies
     every other pod), and a **server-side dry-run create of the probe Pod** (same spec and `nodeName` as the Jobs
     will use) passes. That runs Pod Security, the tool's own admission policy, LimitRange and other webhooks (Kyverno,
     Gatekeeper, jsPolicy) and prints their message; a dry-run of the Job would not, since Jobs create no pods in a
     dry-run. The dry-run Pod carries the Job's labels, but it is created as the user, not as the Job controller, so
     a policy that matches on the requester can still differ; the `FailedCreate` watch is the real check. A LimitRange that would add a CPU limit to the probe gives a warning. The tool never creates or labels
     the namespace; `docs/install.md` gives the YAML.
   - Targets have a CPU limit (container or pod level), and the probe confirms a real quota: `cpu.max` of the
     container or pod is not `max` (kubelet `--cpu-cfs-quota=false` or exclusive CPUs from the static CPU manager can
     remove it). No CPU limit in the spec: "no CPU limit", exit 0; a limit but no quota on the node: "no quota, so no
     throttling", exit 0. Both are distinct messages, tested separately.
   - A live trial Lease on the same workload makes `observe` warn that the arms will be mixed; stale Leases are listed.
   - Probe-side, once headers arrive: if no target has a real quota, `observe` deletes its Jobs at once and exits with
     "no quota, so no throttling"; when only some do, it lists the others and reports on the rest.
   - `trial` only: API server and the target nodes' kubelets ≥ 1.35 (in-place resize GA; kubelet version from node
     status).
3. **Probe Jobs**: one per node that runs a target pod.
   - **Ending**: the CLI passes every probe the same absolute end time, through an env value (the policy pins env
     names, not values): anchor + 2 min (image pull and attach) + the observation window. Probes attach at
     different times, so a relative window would end early on the first ones. The end time is in API-server time,
     not the laptop's, taken right before the Jobs are created: the Lease's `creationTimestamp` for `trial` (after the
     user answered the prompt), the last dry-run Pod's for `observe`. Node clocks kept by NTP are close enough to the
     API server at this scale, and node clocks place blocks: every line carries its node's wall-clock time.
     The laptop/server skew is printed as a warning above 30 s. A probe whose header shows (by its own node time) that
     it attached after the anchor + 2 min marks its node not covered. Every probe counts only windows that start at or
     after the anchor + 2 min, so all nodes cover the same window. At exit, windows that already had a send stay as last
     recorded (see Aggregation in the kernel), before the final summary. Jobs are always deleted with
     `propagationPolicy: Background`, so their pods go too. The probe exits 0 at the end time after writing its final summary, in the order given under Aggregation in the
     kernel (detach, grace period, empty the ring buffer, read slots). `activeDeadlineSeconds`
     = that total + 1 min margin is only a backstop: when it fires, the Job controller deletes the pod and its logs, so
     that session cannot be rebuilt, and the report says so. `ttlSecondsAfterFinished: 3600` (the `--session` rebuild
     window) lets the cluster remove finished Jobs even if the laptop dies. `backoffLimit: 0`. The CLI watches Job
     events and prints any `FailedCreate` message.
   - **Pod template**: `nodeName` set (no scheduler), every taint tolerated, `restartPolicy: Never`, one container,
     no init containers, `automountServiceAccountToken: false`, fixed `command` with per-run parameters in env values,
     `runAsUser: 0` (added capabilities are not effective for another UID), requests 20m CPU and 64Mi memory, 128Mi
     memory limit (BPF maps are charged to the probe's memory cgroup; the README publishes map sizes and the peak
     cgroup memory), no CPU limit (a tool that measures throttling must not be throttled itself), labels `app.kubernetes.io/name=kubectl-throttle`
     and `kubectl-throttle/session=<id>`.
   - **Security context**: not privileged; capabilities `BPF` and `PERFMON` only; seccomp `Unconfined` (default
     profiles differ by runtime version, and some block `bpf()`); AppArmor `Unconfined`; `seLinuxOptions.type: spc_t`
     always (ignored where SELinux is off); read-only root filesystem; one read-only hostPath, `/sys/fs/cgroup` mounted
     at `/host/sys/fs/cgroup` (the container's own `/sys/fs/cgroup` shows only its cgroup namespace); no hostPID,
     hostNetwork, hostIPC or host ports. The image is `scratch` plus one static binary.
   - Programs are attached by links the probe process owns and are never pinned, so they detach when it exits. The
     probe first checks BTF, cgroup v2 and the kernel floor, and reports a failure in its first log line; an `EPERM`
     at load is reported as "lockdown, capabilities or seccomp". A node whose probe fails, is rejected (OutOfcpu, OutOfpods) or can't attach the
     throttle hooks is listed as not covered; the report covers the rest.
4. **Data channel**: the probe writes NDJSON to stdout: a header (schema major version, kernel, hooks, attach time in
   node time, the tick length and its source, and per target container whether it has a real quota and exclusive
   CPUs), then every
   10 s one **delta** line per (pod, container, port) with a sequence number, the block it carries, only that block's
   non-zero histogram buckets (as `[index, count, exposure_ns]` triples) and the correction events read since the last
   line, summed per (block, bucket); a cumulative checkpoint every 30 lines (5 min); and a final cumulative summary on exit, written in one burst
   with a part count. Deltas keep a busy key well under the 10 MiB log rotation. Lines are at most 8191 bytes with the newline (CRI-O splits at 8 KiB, containerd at 16 KiB; the
   kubelet rejoins split lines, but a reconnect with `sinceTime` or a log rotation can start in the middle of one), by
   splitting by bucket range with a part number; a rebuild with a missing part fails loudly. The README publishes log
   bytes per hour per key against the default 10 MiB rotation. The CLI follows `pods/log`, deduplicates by (key,
   sequence, part) and keeps every line (a trial needs the 10 s blocks); a block with a missing line or part is left
   out of the bootstrap, and the totals are rebuilt from the next checkpoint. On a dropped stream it reconnects with `sinceTime` taken
   from the stream's own timestamps (`timestamps=true`), not from the laptop clock, truncated to the second (its API
   precision); dedup absorbs the overlap. Only aggregates leave
   the node: no per-request records, no payload bytes, no client addresses. If the CLI dies, `observe --session <id>`
   rebuilds the report from the final summaries alone, which usually survive log rotation (a summary that straddles
   a rotation makes the rebuild fail loudly); the 10 s blocks are needed only by a live trial.
5. **Report**: merge per-pod data, print table or JSON (with the session ID and seeds). Every run first lists
   unreverted trials.

## Measurement
Terms used everywhere below: **throttled run**, **exposure**, **throttle share**.

**Cgroups.** The probe finds each target pod's cgroup directory by pod UID (systemd and cgroupfs drivers, containerd
and CRI-O naming) and records the cgroup IDs of the target containers and of the pod. The runtime sets `cpu.max` on
the container; the kubelet sets it on the pod when every container has a CPU limit, or from the pod-level CPU limit
(`spec.resources`, beta since 1.34) when one is set. Processes may sit in a child
cgroup of the container's (some runtimes with cgroup namespaces), so matching walks up to two parents. The probe
reads each tracked cgroup's `cpu.max` (quota and period) at start and again every 10 s block, and records any change
with the number of the block in which the read was made (not the older blocks the same line carries), which is how a
trial dates its resize; these marks travel in every delta line. A container that restarts during the window is reported
as "partial: restarted".

**Throttle hooks.** Three programs: fexit on `tg_throttle_down`, fentry on `tg_unthrottle_up` (queued work, below)
and fexit on `tg_unthrottle_up`; both functions take `(struct task_group *tg, void *data)`
where `data` is the runqueue. The kernel passes them as function pointers to `walk_tg_tree_from`, so they normally
exist out of line (a Clang LTO build could inline them; the BTF check and self-check catch that), and a throttle of any task group calls them once for it and once for every descendant, on that
runqueue's CPU. The unthrottle programs are attached before the throttle program and detached after it, so no
throttle is seen without its unthrottle; a CPU that stays marked throttled for a whole block while `cpu.stat` counts
no throttled period marks the node not covered (a missed unthrottle). The CPU is read from the runqueue (`rq->cpu`), not from the current CPU: a throttle can be applied to a
remote runqueue during enqueue, and an unthrottle can come from a `cpu.max` writer elsewhere. After the call, the hook
reads the kernel's own count, `throttle_count` of the container's cfs_rq on that CPU: above 0 means the container is
throttled on that CPU by itself or by the pod. The tool mirrors nothing, so there is nothing to clamp. How to reach
that cfs_rq depends on the kernel: older kernels declare `task_group::cfs_rq` as `struct cfs_rq **` (an array of
pointers, one per CPU), newer ones as `struct cfs_rq *` pointing at one per-CPU allocation. GCC-built kernels carry no
per-CPU tag in BTF, so `bpf_per_cpu_ptr()` cannot be used on that field. The loader picks the layout by pointer depth
in BTF. The CPU's per-CPU offset comes from `runqueues` declared as a **typed** per-CPU ksym, which the kernel
resolves from vmlinux BTF: `bpf_per_cpu_ptr(&runqueues, cpu) − &runqueues`, after a NULL check (pointer
subtraction is allowed with `CAP_PERFMON`). The probe never reads `/proc/kallsyms`, whose addresses are zeros without
`CAP_SYSLOG`. New layout: `cfs_rq` = the address in `tg->cfs_rq` plus `offset` bytes (byte arithmetic; the per-CPU object is
`struct cfs_tg_state`, with `cfs_rq` at offset 0, which the loader checks in BTF); old layout: `bpf_core_read` of `tg->cfs_rq[cpu]`. The
pinned cilium/ebpf version must support typed per-CPU ksyms; this is checked on 5.15 in CI. All
kernel reads (`throttle_count`, queued work) are done with `bpf_core_read` before taking the spin lock, since no
helper may be called while it is held. Whether both hooks exist is checked in BTF at load; without them the node is not covered. On kernels with
task-based throttling (detected by `task_struct::throttle_node` in BTF; Linux 6.18+) the same walk and counts are still
used, but tasks stop only when they return to user space, so a throttle is marked slightly early.
**Self-check**, every 10 s: (a) the periods in which the hooks saw a throttle are compared with the change in
`nr_throttled` of the container and of the pod (a pod-level throttle moves only the pod's counter); when the hooks see
clearly fewer (an inlined or cloned copy can hide calls), or (b) the count read right after a `tg_throttle_down` for
the throttled task group itself is 0 (a wrong field layout), the node is marked not covered from that moment, the data
collected so far is kept but flagged, and the report says when it happened.

**Throttle state, one record per container**, held under a `bpf_spin_lock` (allowed in fentry, fexit and `tp_btf`
programs; refused in kprobe, tracepoint, raw tracepoint, perf-event and socket-filter programs): a bitmap of the CPUs
on which the container is throttled, whether a run is open, its start, the last unthrottle time, the most CPUs at once
that were throttled **with queued work** in the current run, and the counter `R` (nanoseconds inside a throttled run).
A runqueue also throttles when its only task blocks (the kernel then just reserves runtime for next time), so a CPU
counts as waiting only if the container's cfs_rq there has queued work: `h_nr_queued`, or `h_nr_running` on kernels
before 6.14 (chosen by CO-RE field existence); with task-based throttling, a non-empty `throttled_limbo_list` (tasks
stopped by throttling), ORed over the container's child cgroups, since that list is not hierarchical. At most once
per half period per record (at the first `tg_unthrottle_up` that maps to the record after that interval, so children
whose limbo lists drain first are still seen; a lower bound stays valid at any sampling time, so this only bounds the
cost), the hook reads this for every CPU in the record's
throttled bitmap (remote reads, outside the lock), and the count of waiting CPUs updates the run's maximum under the
lock: an instantaneous lower bound on parallelism. This runs with the runqueue lock held, so its cost is published at
64 and 128 CPUs. Throttle hooks map child cgroup IDs to their container's record, as the socket side does. Every hook and every reader first applies
the lazy close under the lock: if no CPU is throttled and the last unthrottle is more than one period old, the open run
ended at that unthrottle plus one period, its length is added to `R`, and it is written to the last-closed-run slot.
A throttle with no open run then opens a new one. BPF readers compute `R(t)` under the lock, including an open run up to `t`, clamped at 0 when `t` (taken before the
lock) is earlier than a start written by another CPU, so `R` never goes backwards. A run lasts
from the first throttle to one period after the last unthrottle, because work held back by throttling still runs late.

**CPU samples and runs.** Every 10 ms the probe reads `cpu.stat` (`usage_usec`, `nr_throttled`, `throttled_usec`) of
the target containers and their pods, and copies each container's throttle record with a `BPF_F_LOCK` lookup,
applying the lazy close to its copy (user space can copy a record under the lock but run no code under it). The
record also keeps a **last closed run** slot (start, end, most waiting CPUs, run number) and a throttle-event count,
so a run that opens and closes between two copies is not lost, and a gap in run numbers is counted as missed runs.
Three consecutive samples (two spans, about 20 ms, measured) count as unthrottled only when the event count did not change
and no CPU was throttled at either end. Spans use their measured monotonic timestamps, not nominal values, since a
low-weight probe's reads can slip on a saturated node. A `usage_usec` read does not force accounting on CPUs that are
running the container, so a delta can include up to one scheduler tick per running CPU from before the span; every
usage-based **lower bound** therefore divides by (span + one tick), the tick read from
`clock_getres(CLOCK_MONOTONIC_COARSE)` (it returns the tick length), with `CONFIG_HZ` from a kconfig extern as a
cross-check where the kernel config is readable and 10 ms as the last fallback; the header names the source. The
bound would fail on CPUs in `nohz_full` mode if the tick stopped while a target runs; since Linux 6.6 the kernel keeps
the tick for bandwidth-limited tasks (`cfs_task_bw_constrained`), so the bound holds there. On older kernels without
that function in BTF, the probe reads `/sys/devices/system/cpu/nohz_full`; runs on such CPUs use only the queued-CPU
bound for `P_run`, and the suggestion from that node is marked low confidence (the same lag can make `W` too low); the
report says so. From these the probe computes each run's `W`, `D` and `P_run`, and adds to its
checkpoints and final summary, once per container (not per port; split by entry range with part numbers when a line
would pass 8191 bytes), ΣD, the run count, the missed-run count, the share of ΣD from runs
with no waiting CPU, and ΣD′(L′) over a **grid of absolute limits the CLI passes in** (one pinned env name): from the
first multiple of 50m above the largest current limit among the pods, in 50m steps for 64 entries, then 250m steps up
to the node's CPU count, always ending with one entry at the node's CPU count. A node whose CPU count is at or below
the current limit gets no grid, adds its ΣD at every grid value (D′ = D, conservative), and the report names it.
When summing, the CLI uses a node's next-lower entry for a grid value the node lacks, which is conservative since D′
does not grow with L′; above a node's CPU count D′ cannot change, so its last value is carried forward. Entries are keyed by millicores, so the CLI adds the same limit across pods even when pods' limits differ
(after `--keep`, or mid-rollout; the report warns then). All these counters, like the request windows, start at the
counting start (anchor + 2 min). These samples also serve the self-check. Each read flushes the kernel's per-CPU statistics
and competes with kubelet and cAdvisor readers, so its cost for N tracked cgroups is part of the published overhead
numbers.

**Requests (HTTP/1.x-style request/response on TCP).** Server sockets of the target cgroups are tracked in an LRU map
keyed by socket cookie, and removed when the socket reaches `TCP_CLOSE`:
- new connections from the `sock:inet_sock_set_state` tracepoint (attached as `tp_btf`, TCP only, passive open to
  `ESTABLISHED`; the cgroup from the socket's `sk_cgrp_data`);
- connections already open when the probe starts (keep-alive from ingress, sidecars, client pools) are **adopted**
  when `tcp_rcv_established` first sees them: cgroup and local port are checked once, and sockets that aren't ours go
  into a small "not ours" LRU map keyed the same way. An adopted socket that has received nothing yet starts its
  first window at its first data; one that was already used starts its first window at the first new data after its
  first send;
- data on a child still in `SYN_RECV` (`TCP_DEFER_ACCEPT`, as with nginx `deferred`) is seen at fentry
  `tcp_rcv_state_process`, and TFO data carried by the SYN at fentry `tcp_fastopen_add_skb` (which checks the
  segment's `end_seq` itself, since the function returns early for a SYN without data). Both run before the
  `ESTABLISHED` tracepoint, and a TFO server may send its response while still in `SYN_RECV`, so these hooks check
  cgroup and port themselves and create the tracked entry with its start at once; the tracepoint only confirms it.
  A SYN followed by a reset ages out of the LRU;
- start: the first segment carrying new data (its end sequence beyond `rcv_nxt`) after the previous response, at
  fentry `tcp_rcv_established`, so time the app spent not reading, for example while throttled, is counted.
  Retransmissions, keepalive probes and zero-window probes start nothing;
- each send that returns a positive byte count: fexit `tcp_sendmsg_locked`, which also covers kTLS and, from 6.5,
  `sendfile`/splice; where BTF still has `do_tcp_sendpages`, that too;
- end: the next request's first new data, or the socket closing; the window runs from start to the last send. A
  window with no send (a TLS `close_notify` before close) is dropped.

Excluded and counted: **kubelet health-check connections** (the peer is the node itself: its `node.status.addresses`,
the first address of its pod CIDR, the CNI's host address from Cilium or Calico node annotations, and only
127.0.0.1 and ::1 for sidecars that rewrite health checks, never 127.0.0.6, from which Istio's sidecar forwards real
traffic; and the local port is a health-check port; compared in the kernel, nothing exported;
a miss only adds a few fast requests a second, and a large excluded share, as with SNAT'd NodePort traffic, gives a
warning), and windows longer than `--max-request` (default 30 s, so streams and websockets fall out of an API p99).
Bytes are never read, so: pipelined requests merge into one window; `Expect: 100-continue` splits one request in two;
with in-app TLS the handshake and TLS 1.3 session tickets make up to two windows at the start of a connection, so on
ports named `https*` or numbered 443/8443 the first two windows of each connection are reported separately and left
out of the headline. Segments that wait in the socket backlog while the app holds the socket lock are dated when
processed, an undercount the docs state. A port that carries undeclared multiplexed traffic gives wrong windows; the
docs say so. In a mesh pod the app container's own socket (from the sidecar over loopback) is measured. Latency is
server-side: from the request reaching the socket to the app's last write of the response.

**Exposure** of a request = `R(end) − R(start)`: the time, during the request, that the container was inside a
throttled run (throttling plus one period after it). It is an indicator, not a bound: it counts throttled time while
the request waited on a database, and it misses a backlog that lasts longer than one period, for example in an app
whose thread pool is smaller than its limit. A request with zero exposure did not overlap a throttled run as defined
here. Whether the limit causes the tail is answered only by `trial`.

**Aggregation in the kernel.** Per (container, port): a fixed log-linear latency histogram with 32 sub-buckets per
power of two (about 3% bucket width) from 1 µs to 2^27 µs (about 134 s, above the 120 s `--max-request` cap),
864 buckets, each holding a count and summed exposure (about 14 KB per slot per key).
Every probe uses the same buckets, so pods, nodes and 10-second blocks merge by addition. Coverage counters: new and
adopted connections, requests measured, health-check connections excluded, windows dropped as too long or without a
send, LRU evictions, throttle events, correction events, failed reserves, late writes, slow-reader blocks. User space
reads the slots every 10 s and the corrections ring buffer continuously; correction events carry only key, block,
bucket and deltas, and never leave the node. At probe exit the probe closes its links, waits one RCU-tasks grace
period, reads the ring buffer empty, then reads the open slots and the per-block counters and writes the final
summary; windows that already had a send stay as last recorded. New window starts stop counting at end −
`--max-request` (`trial` already extends its window by that much), so long requests near the end are not cut
short.
A window belongs to the 10 s block that holds its **start**, so a request served at the old limit never lands in a
trial block. It is recorded in that block's histogram at its first send, and on each later send it is moved (removed
from its old latency bucket, added to the new one with its exposure recomputed) while its start block is still open;
nothing waits for the client's next request. Blocks are numbered on the monotonic clock from the counting start, and
the kernel keeps three block slots (index mod 3). Whether a block is still writable is decided by the **clock**, not by
the slot: the hook computes the current block from `bpf_ktime_get_ns()` and the counting start (which user space puts
in a map), and writes into the start block's slot only when start block ≥ current block − 1. User space reads and
zeroes slot (b+1) mod 3, which holds block b−2, only after block b has begun plus 100 ms of grace (which absorbs
ordinary scheduling delay; correctness comes from the recheck below). Tracing programs can be preempted on
`PREEMPT_RCU` kernels, and a throttled target can sit preempted inside its own send hook for longer than the grace, so
after every slot write the hook reads the clock again (the same `CLOCK_MONOTONIC` user space uses; the counting start
is converted to node monotonic time once). If `current block ≥ start block + 2` at the recheck, the write may have
overlapped the read of its slot, and the hook counts a **late write** for every block b ≡ start block (mod 3) with
start block ≤ b ≤ current block + 1 (the start block and the slot's later occupants); the 100 ms grace dwarfs any
memory reordering, so correctness does not rest on barrier semantics, and the
CLI drops every flagged block from the bootstrap and marks the totals approximate. Per-block counters (late writes,
failed reserves, slow-reader blocks) live in an array map with one entry per block of the whole window, never
deleted, and travel in the delta lines like the `cpu.max` marks. Slot tags detect a slow reader: a reader that runs
late zeroes the buckets first and publishes the new tag in a separate store with release ordering, and a hook reads
the tag before its fully ordered atomic add, so a retag can't wipe a live write. **Any change
to a window whose start block is older than current − 1** (its first send arriving that late, a later send moving it
to another bucket or changing only its exposure, or a send crossing `--max-request`, which removes it) is written
instead as a signed **correction event** `(key, block, bucket, Δcount, Δexposure)` in a BPF ring buffer (Linux 5.8+,
usable from fentry, fexit and `tp_btf`). Events are never shared mutable state and nothing is deleted, so a window may
be corrected at any time, however long after its block; reserve and submit are safe across preemption (the consumer
waits at a reserved, uncommitted record), and a failed reserve is counted against the event's block. The socket entry
keeps the window's start block and its current bucket and exposure so each event is exact. User space reads the ring buffer
continuously, adds the events up per (key, block, bucket), and sends them in its next line; the CLI applies them to
their block and to the totals, and the final summary includes them. A failed reserve, a late write or a slot that
could not be claimed (a slow reader) is counted, and the CLI drops the affected block from the bootstrap and marks the
totals approximate. A window removed because a send crossed `--max-request` (a window can only cross it at a send;
nothing scans sockets) counts as "too long", so streams with any gap between sends fall out of the p99. After a late
write, a later correction can take a bucket of that dropped block below zero; the CLI clamps total buckets at 0 and
counts the clamps under coverage.

**Report per container and port**: requests, p50, p99, **throttle share** = summed exposure ÷ summed latency (bucket
midpoint × count, within about 1.5%) over the buckets at or above p99 (clamped to 0–100%), throttled periods from `cpu.stat`, coverage. Verdict, in this order:
- `not enough data`: under 10,000 requests, that is under 100 above p99;
- `suspect`: share at or above `--max-share` (default 10%: a tenth of the tail spent in throttled runs is worth a
  trial); prints the suggested limit and "run `trial` to measure the effect";
- `minor`: share at or above 1%;
- `clear`: below 1%.

**Overhead.** The socket hooks run on every TCP receive and send on the node and exit after one hash lookup for
sockets that aren't tracked. Send hooks run in the sender's context, so a target pays a small CPU cost against its own
quota; receive hooks mostly run in softirq, which is charged to no task with `CONFIG_IRQ_TIME_ACCOUNTING` and to the
interrupted task without it. The README publishes per-event cost, the `cpu.stat` sampling cost, and the p99 and CPU
cost on nginx at fixed rates; the report prints events per second so users can apply that cost.

## Suggested limit (estimate, `suspect` only)
Computed by the probe from the runs it sees (CPU samples and runs, above); the CLI only adds the per-pod sums.
For each throttled run: its CPU work `W` (`usage_usec` delta from the sample before the run to the sample after it,
the larger and conservative value) and length `D`. Its parallelism `P_run` is the largest of three lower bounds: the
run's mean usage (usage between the first and last sample inside the run ÷ (their span + one tick)); the most CPUs
throttled at once with queued work during the run (see the throttle state); and the highest usage over
three consecutive unthrottled samples inside the run (between its throttles or in its one-period tail) ÷ (their
span + one tick). At limit `L'` the run is
predicted to last `D' = min(D, W / min(L', P_run))` (a higher limit never makes the same work slower), and to vanish
when `D'` fits in one period. One exception: a run with no waiting CPU at any sample (including every `W = 0` run,
from a task that blocked) keeps `D' = D`, a deliberate, conservative floor; the report prints the share of ΣD from
such runs so the user sees why. With several `suspect`
ports in a container the suggestion is the largest per-port `L'`, and the report names that port. Exposure shrinks in
proportion, so:
- predicted share at `L'` = share × (ΣD' ÷ ΣD);
- predicted p99 at `L'` = p99 × (1 − share + predicted share), the same assumption the ground-truth check uses.
The suggestion is the smallest grid value (round values for manifests) whose predicted share is under
`--max-share`. With any pod-level
CPU limit, `observe` reports exposure but gives no suggestion or trial command and says why, and `patch` refuses
(container limits may not exceed it, and it would still cap the container). How grids from different nodes are
summed is defined once, under CPU samples and runs. A run already open at
the counting start is cut there for `W` and `D`, and its `P_run` uses only later samples. A `trial` command is printed
only when trial step 1 would accept it; otherwise the reason (for example "trial needs ≥ 4 ready pods"). Because `P_run` is a lower bound, the tool never claims the limit is not the
cause: when no `L'` up to the largest `P_run` reaches the target, it prints "can't tell; run `trial`". The model ignores the 5 ms
runtime slices that CPUs take from the quota and `cpu.max.burst` (Kubernetes does not set it; a non-zero value is
printed as a warning), so the output calls it an estimate, prints both predictions, and v0.2 measures its error.
Cost is the extra CPU each pod may now use, plus, for Guaranteed pods, the extra CPU it reserves on the node.
Runtimes that size thread pools from the limit at startup (the JVM, Go with automaxprocs, or `GOMAXPROCS` set in the
pod spec, which the CLI detects) won't use a limit raised in place, so for them a trial may understate the gain, and
the output says so; Go 1.25+ re-reads the limit.

## Trial (the only live change)
1. Refuse when: `--limit` is not above the chosen container's current limit in every pod; a VPA or other resize owner
   targets the workload (unless `--force`); an HPA scales on CPU and the trial must raise requests; the container's
   CPU `resizePolicy` is `RestartContainer`; the pod has a pod-level CPU limit; fewer than
   4 ready pods (2 per arm). Two more refusals need probe data and are checked in step 5: no real quota, and exclusive
   CPUs.
2. Draw the arms from the seed (with an odd count the control arm gets the extra pod), print the plan (pods in each
   arm, old and new values, baseline and trial durations, the revert command) and ask; `--yes` skips the question.
3. Take the lock: create Lease `trial-<hash of the resolved top owner>` in the tool namespace (creation fails if one
   exists; `deploy/foo` and its ReplicaSet map to the same owner). `holderIdentity` = session ID and user (from
   SelfSubjectReview), `leaseDurationSeconds` 60, renewed by the running CLI every 20 s; the label
   `app.kubernetes.io/name=kubectl-throttle` lets `cleanup` list all trial Leases; annotations hold the workload, each pod's UID, container, original request and limit, and the seed. Expiry is
   judged as client-go does: a Lease is expired only after its `renewTime` and `resourceVersion` stayed unchanged for
   `leaseDurationSeconds` on the observer's own clock, so `trial` and `cleanup` poll it with `get` for up to 60 s
   before acting on one; other commands only list Leases as "renewed N s ago (unverified)". The hash covers namespace, kind, name and
   UID of the owner. A CLI whose renew gets a conflict or 404 aborts and reverts.
   An expired Lease whose pods still exist blocks a new trial until `cleanup` reverts it; one whose recorded pods are
   all gone is stale, and the next `trial` or `cleanup` deletes it.
4. Start the probe Jobs with window = `--baseline` + 2 min (resize wait) + 40 s (the `cpu.max` re-read, the
   trial start alignment and the settle block) + `--for` + `--max-request` + 20 s (so corrections for the last trial blocks arrive before
   the probes end); the report prints the trial's real length. The CLI starts the resize on its own clock (server
   time via the measured skew) 5 s after the block boundary at anchor + 2 min + `--baseline`, without waiting for the
   log stream, whose lines run behind; it waits for step 5 to finish first and, if that takes longer, shifts the
   resize and prints the new time. `--baseline` is at least 1 min.
5. When every probe header has arrived or reached its deadline (anchor + 2 min, judged on laptop time + the measured
   skew + 15 s for log-stream lag; a later header whose own attach time is within the deadline still counts, and its
   checks run before step 6), check the probe-side refusals: each target container has a real quota, and
   none has exclusive CPUs (the probe compares the target's `cpuset.cpus.effective` with its own, since the
   Burstable probe runs in the node's shared pool). If one fails,
   or a node is not covered and an arm drops below 2 pods (pods on uncovered nodes are dropped, not redrawn), delete
   the Lease and the Jobs, resize nothing, and exit with the reason. Otherwise the baseline starts at anchor + 2 min,
   where every probe's counting starts, and observes both arms unresized for `--baseline` (default 5m).
6. Resize the pods of the resized arm through `pods/resize`, changing only the chosen container. Burstable pods: limit only. Guaranteed pods: request and limit
   together, since a resize cannot change QoS class; this also raises `cpu.weight`, so the report says that arm
   measured limit and weight together. Pre-check LimitRange and ResourceQuota. An `Infeasible` resize aborts the
   trial at once; one still `Deferred` or in progress after 2 minutes aborts it too; both revert, and the probes
   finish their window rather than being deleted. Each probe records the block in which its `cpu.max` read first saw
   the change, in node-local time; the change happened at most one block earlier, so the last baseline block is
   first mark − 2, and the trial window starts one settle block after the first full block after the last mark, so
   10–30 s after the change (the first seconds at the new limit carry the transition, such as a backlog built at the
   old limit draining). A baseline request that
   runs on into the resize affects only the resized arm and pulls the difference-in-differences toward 0, a
   conservative error the docs state. Laptop clocks
   never place a block.
7. Observe both arms for `--for`. Report a difference-in-differences: (resized − control) p99 during the trial minus
   the same difference during the baseline, which removes fixed differences between pods (node, neighbours). Its 95%
   interval comes from a two-level bootstrap: pods resampled within each arm, then a moving-block bootstrap of
   10-second blocks within each pod (a block's histogram is its delta line plus every correction for that block; a
   block with a missing line or part, or with lost corrections, is left out and treated as a gap; blocks are equal
   length). With 2 pods per arm the pod level captures only
   about half the between-pod variance; the difference-in-differences removes fixed pod effects, and if the A/A
   calibration rejects above its band, the pod-level variance is inflated by n/(n−1). Also each arm's throttle share. "Inconclusive" when the interval contains 0, an arm has
   under 10,000 requests in either window, an arm loses a pod, or the replica count changed (an HPA can react to the
   raised limit); with 2–3 pods per arm the interval carries a "few pods" warning. Pods created during the trial are
   left out and listed.
8. Revert the resized pods to the recorded values and delete the Lease. With `--keep`, only the Lease is deleted: the
   pods keep the new limit until their next rollout, and nothing will revert them.

**If the laptop dies mid-trial**, nothing in the cluster reverts the pods. This is a deliberate fail-safe choice: a
leftover is only a raised limit on half the pods, never a cut, and it ends at the next rollout. An in-cluster reverter
would need resize rights in every target namespace and a running component, which the tool avoids. The plan prints
the exact `cleanup` command, and every later run lists unreverted trials first. `cleanup` reverts only trials whose
Lease has expired; another user's live trial needs `--session`.

## Patch (writes nothing to the cluster)
Edits the chosen container's resources in a Deployment, StatefulSet, DaemonSet or Argo Rollout manifest, or the value
at `--key` in a Helm values file; raises the request too for Guaranteed pods. Refuses for pods with a pod-level CPU
limit, and when the value it would replace
differs from the workload template's live value for that container, compared as Kubernetes quantities (`1` =
`1000m`), since then the file is not the one that sets it (a Kustomize patch or an Argo CD parameter may win); it
prints the needed change instead. The yaml.v3 node API only locates the scalar's line and column; the tool replaces
those bytes and nothing else, so formatting and comments stay as they were. Prints a unified diff; writes the file
only with `--write`. Committing stays with the user.

## Security and RBAC
Running probe pods needs the tool namespace at the `privileged` Pod Security level, and anyone who can create pods
there could otherwise run a privileged pod on any node through `nodeName`, which is close to node root.
`docs/install.md` therefore ships, with the namespace (its name a parameter, matching `--tool-namespace`), a
ValidatingAdmissionPolicy (GA since 1.30) and its binding:
- it matches `pods` CREATE and UPDATE, `pods/ephemeralcontainers` UPDATE and `pods/resize` UPDATE (an in-place resize is held to the same resource limits) in the tool namespace, and denies every
  ephemeral container;
- it admits a pod only when: the image digest is in its parameter ConfigMap of allowed digests (`install` keeps
  every earlier release's until removed by hand); there is exactly one container and no init containers; `command` and `args` are the probe's; there
  is no `envFrom`, and every env entry has only a `value` (no `valueFrom`); the env names, the single read-only
  hostPath volume, its mount (path, `readOnly`, `mountPropagation: None`) and the security context match the probe's
  exactly; hostNetwork,
  hostPID and hostIPC are false; `runAsUser` is 0; there are no host ports, sysctls or service-account token; and
  `hostUsers` and `procMount` are unset; the binding sets `parameterNotFoundAction: Deny`;
- it runs inside the API server, so nothing new runs.
`docs/rbac.md` ships two roles, a ClusterRole for the cluster-scoped reads plus Roles, and says that `pods/exec`,
`pods/attach`, pod `update`/`patch` in the tool namespace, and write access to the allowed-digest ConfigMap must not be
granted to anyone who isn't trusted with node root. It also says that the observe role gives latency and throttle
aggregates for every workload on every node, whatever namespaces the user can otherwise read (probe targets are env
values), so it belongs to the platform team; teams that need isolation get separate tool namespaces and policies:
- **observe**: get/list nodes and namespaces; get/list/watch pods, Deployments, StatefulSets, DaemonSets,
  ReplicaSets, Rollouts, LimitRanges, ResourceQuotas, HPAs, VPAs; in the tool namespace create pods (for the dry-run
  preflight; the policy confines what any pod there can be), create/delete/get/list/watch Jobs, get/list/watch pods and events,
  get `pods/log`, and get/list Leases.
- **trial**: observe, plus patch `pods/resize` in the target namespace and create/update/delete Leases in the tool
  namespace. `cleanup` needs this role; `patch` needs only observe.
The eBPF programs read timings, socket state, cgroup IDs, and peer addresses only for the in-kernel health-check
comparison. The image is amd64-only until the arm64 kernel jobs run, has an SBOM and provenance and is cosign-signed (keyless, by the release workflow); `--image` must be a digest reference, and a
non-default one (a mirror with the same digest) is allowed by running `install` with that `--image`.

## Support floor
Kubernetes ≥ 1.30 (ValidatingAdmissionPolicy), ≥ 1.35 for `trial`. x86-64 kernels ≥ 5.15, the first LTS with
everything the probe uses: BTF and CO-RE, `tp_btf`, spin locks in fentry/fexit programs, and `bpf_get_socket_cookie`
in tracing programs (5.12); arm64 ≥ 6.0 (BPF trampolines for fentry/fexit). RHEL 9 (5.14 with backports) is supported only if its CI job passes with SELinux enforcing; Amazon
Linux 2 on its 5.10 kernel is not (its 5.15 kernel is).

## Release and versioning
One `vX.Y.Z` tag runs the whole CI on the tagged commit, then `release`: the probe image is built, pushed and
signed; the plugin archives are built with its digest as `jobspec.DefaultImage` (`-ldflags`, `make dist`), so the
source keeps the all-zero placeholder and a dev build refuses to start a probe without `--image`; the release carries
the archives, `install.yaml` allowing the image, `rbac.yaml`, `SHA256SUMS` and the Krew manifest, which is then
committed as `plugins/throttle.yaml` (this repository is its own Krew index). The plugin embeds `deploy/install.yaml`
and `deploy/rbac.yaml`: `kubectl throttle install` applies them with server-side apply and adds the release's image
to `probe-images.allowed` next to the images already there, so plugins not yet upgraded keep working; it refuses to
roll back a newer release's policy. The first release creates the GHCR package as private: make it public, since
every cluster pulls it anonymously. The CLI refuses a probe whose schema
major version differs. CI pins the clang used by `bpf2go`.

## Repository layout
`cmd/kubectl-throttle`, `cmd/probe`, `bpf/` (C, CO-RE, compiled with cilium/ebpf `bpf2go`), `internal/` one package
per command plus `resolve`, `preflight` and `probeclient`, `test/e2e`, `test/kernels`, `docs/`.

## Verification
- **Unit**: socket state machine (keep-alive, adopted sockets, deferred accept, TFO with the response sent before the
  final ACK, retransmits and keepalives, windows spanning the counting start,
  pipelining, 100-continue, TLS first windows, close mid-request, long windows), the run record's lazy close under
  concurrent updates, run reconstruction from 10 ms copies (last-closed-run slot, missed-run count, the unthrottled
  20 ms window rule), the estimate including a run whose task blocked (no waiting CPU, so `D' = D`), start-block
  assignment with moves on later sends, removal at `--max-request` (SSE-style heartbeats, first byte after 20 s),
  the 3-slot rotation, block tags and signed corrections (moves and removals after a block was read, a full
  ring buffer that fails to reserve, a slow reader, a hook preempted across the read of its slot or across a
  ring-buffer reserve, a stream removed long after its block), mixed per-pod limits
  summed on the absolute grid, tick measurement, verdict order on known histograms, the two-level bootstrap and
  difference-in-differences, quantity comparison, byte-exact YAML patching on golden files, NDJSON line splitting.
- **Ground-truth service** (kind on a cgroup v2 host): about 5 ms of CPU per request plus periodic bursts, about 60
  requests per second per pod (≈ 18,000 per pod in 5 minutes), tuned so 2–20% of requests overlap throttling at
  limit 500m; a single-threaded and a multi-threaded variant (the second checks the one-period run tail and the
  parallelism bound). The truth is the p99 difference between runs at limit 500m and at a limit far above usage
  (4 CPU), each repeated 3 times at the same load and reported with its interval.
  - v0.1: throttle share × p99 at 500m within 25% of the truth.
  - v0.2: predicted p99 reduction within 30% of the reduction measured (3 runs) at the suggested limit.
- **Controls**: the service at limit 4 CPU reports `clear` with zero throttle events; an I/O-bound service below its
  limit reports `clear`; a service with no limit exits at preflight with "no CPU limit"; a node with
  `--cpu-cfs-quota=false` gives "no quota, so no throttling".
- **Trial**:
  - A/A calibration: an 8-pod deployment of the ground-truth service, never resized, recorded for 50 hours; 200
    non-overlapping 15-minute windows, each with one random 2+2 split and a baseline/trial cut, run through the same
    difference-in-differences and two-level bootstrap. It must reject in 4 to 16 of the 200 windows (2–8%, the
    acceptance region of an exact binomial test of a 5% rate, 96.7% probability, tails 0.9% low and 2.4% high), and
    it is rerun whenever the method changes, including the n/(n−1) inflation;
  - live A/A smoke test: `trial --limit <current+50m>` on a service whose usage never reaches its limit, 5 runs, at
    most 1 conclusive;
  - A/B coverage: `trial --limit X` on 4 pods of the ground-truth service, against the 3-run truth at limit X versus
    500m; the interval contains it in at least 8 of 10 runs.
- **Hook cross-checks**: periods with a hook throttle against the change in `nr_throttled` (container and pod); hook
  throttle time, the sum over CPUs of the intervals in which the container's own `throttle_count` was above 0 (not
  `R`, which is wall-clock), must be at least `throttled_usec`, which is also a per-CPU sum but counts only time with
  a task actually stopped; the gap is reported rather than held to a tolerance.
- **Early-data hooks**: an e2e TFO case (response sent before the final ACK) and a deferred-accept case, because
  `tcp_fastopen_add_skb` can be inlined into its caller; a hook that never fires marks early-data coverage as missing
  for that kernel. Today they run on the e2e host kernel only; the plan is every matrix kernel.
- **Kernel matrix** in CI (little-vm-helper, `ci.yaml` `kernels`), versions pinned per release. Today, on x86-64:
  vanilla 5.15, 6.1, 6.6, 6.12, 6.18, the newest 7.x stable lvh has an image for, and bpf-next (reported, not
  gating). Each job loads and attaches with `kptr_restrict=1` and exactly the probe's capabilities, prints the hooks
  it selected, then runs a server in a 300m cgroup under load with the probe and requires every completed request
  counted (up to hook gaps) and the throttle hooks to have fired (`test/kernels/vm-inner.sh`, `check.py`). Planned:
  a GCC-built 7.x job as distros build it; 6.1, 6.12, 6.18 and the newest 7.x on arm64 (both `task_group::cfs_rq`
  layouts); Ubuntu 22.04 and 24.04, Amazon Linux 2023 and RHEL 9 (SELinux enforcing) kernels; Bottlerocket and COS
  on real EKS and GKE nodes in a separate, non-blocking job.
- **Overhead**: wrk against nginx at fixed rates, with and without the probe, on one x86-64 and one arm64 node; probe
  RSS; `cpu.stat` sampling cost for 10, 50 and 200 tracked cgroups.

## Review log
**Round 1** (own paranoia passes, gatekeeper design rules) → v2: causal claim from overlap; waiting time used as CPU
demand; load-confounded trial; least privilege; trial lock; data-channel limits; release order; commands folded.

**Round 2** (paranoia questions agent, 31 questions; 21 new) → v3: exposure over throttled runs; atomic state; fexit;
kTLS/sendfile; no payload reads; real-quota and admission preflight; kubelet skew; RBAC; arm64 and distro kernels;
validation against the real p99 difference; roadmap; fail-safe trial decision.

**Round 3** (fresh blocker review, 12 blockers; super-review design pass with the owner's rules) → v4: adopted
connections; health-check exclusion by peer; fallback precision; count clamping; zero-exposure wording; ground-truth
parameters; cluster bootstrap; `--tool-namespace`; enforced raise-only; `--keep`; share→p99 mapping; kernel facts;
admission policy; Jobs with TTL; trial plan and prompt; `patch --write`.

**Round 4** (fresh super-review pass, 7 blockers) → v5: fallback ring buffer; per-run parallelism; Lease reads;
A/A within raise-only; calibrated A/A; controls vs preflight; admission policy covers updates and ephemeral
containers; `tg_*` hooks; difference-in-differences; renewed Lease; many smaller fixes.

**Round 5** (fresh super-review pass, 8 blockers, checked against kernel source) → v6:
- a one-word run state could not close runs safely (counts and last unthrottle outside the word) → one record per
  container under `bpf_spin_lock`, lazy close by every hook and reader;
- drain-rate parallelism was not a lower bound (5 ms runtime slices) → most CPUs throttled at once;
- TFO data never reaches `tcp_rcv_state_process` → fentry `tcp_fastopen_add_skb`, pending start by cookie;
- a Job dry-run runs no pod admission → dry-run of the probe Pod, `create pods` in the observe role, FailedCreate
  events shown;
- the Job deadline deleted the logs the session rebuild needs, and could cut a trial short → the probe ends itself
  after its window; deadline as backstop; trial window = baseline + resize wait + alignment + `--for`;
- `trial` and `patch` couldn't name a container → `--container` on both;
- the observe role could not delete stale Leases → `trial` and `cleanup` delete them; `observe` lists them;
- A/A calibration on 4 pods had 3 distinct splits → 200 independent windows of an 8-pod deployment, 2–9% band;
- also: CPU taken from `rq->cpu`; the kernel's `throttle_count` read instead of mirrored; 6.18 detected by BTF;
  fallback mode removed (no matrix kernel needs it; such nodes are not covered); self-check marks the node; client-go
  Lease expiry, abort on renew failure; replica changes make a trial inconclusive; dedicated tool namespace; digest
  ConfigMap write access named; pod-level fields pinned in the policy; `spc_t` always; Bottlerocket and COS on real
  nodes; NDJSON encoding and splitting; byte-exact patching; suggestion only for `suspect`; 3-run truth; Lease label
  holds a hash; odd pod split; bucket scheme; AL2 wording; arm64 6.18 job.

**Round 6** (fresh super-review pass, 5 blockers, checked against bpf-next 7.4-rc4 and this machine's 7.3.9 BTF) → v7:
- `tg->cfs_rq[cpu]` is wrong where `task_group::cfs_rq` became one per-CPU pointer (7.x) → access chosen by the
  field's BTF type; 7.x in the matrix; self-check catches a zero count after a throttle;
- a runqueue also throttles when its task blocks, so throttled CPUs overstated parallelism → only CPUs with queued
  work count; cross-check reworded (hook time ≥ `throttled_usec`);
- a TFO response can be sent before `ESTABLISHED` → the early hooks create the tracked entry;
- probes attaching at different times could still cut a trial → one absolute end time for all probes; baseline starts
  after the last probe is up;
- 2 days are not 200 fifteen-minute windows → 50 hours;
- also: Lease expiry needs a 60 s watch in `trial`/`cleanup`; self-check includes the pod's `nr_throttled`; loopback
  exclusion limited to 127.0.0.1/::1 (not Istio's 127.0.0.6); two-level bootstrap; map memory and memcg peak; dry-run
  Pod vs Job-created pod; `runAsUser: 0` pinned; parameters as env values; 20 ms usage windows; final summary parts
  and 8 KiB lines; spin-lock and EPERM wording; support-floor reasons; `parameterNotFoundAction: Deny`; `patch` role.

**Round 7** (fresh super-review pass, 3 blockers, checked against this machine's 7.3.9 BTF and kallsyms) → v8:
- `bpf_per_cpu_ptr()` fails on GCC-built kernels (no per-CPU tag in BTF) → per-CPU offset from `rq − &runqueues`,
  layout by pointer depth, reads before the spin lock, a GCC-built 7.x kernel in the matrix;
- end time from the laptop's clock could trip the deadline and lose the session → API-server time from the dry-run's
  `creationTimestamp`, skew printed, refused above 30 s;
- trial refused on probe data before any probe ran → probe-side refusals checked after headers arrive, before the
  baseline, with nothing resized;
- also: parallelism counted from all throttled CPUs at unthrottle; limbo list ORed over child cgroups; e2e checks
  for inlined early-data hooks; every snapshot kept for trial blocks; late probe marks the node; cross-check defined
  as a per-CPU sum; observe role's visibility stated; n/(n−1) variance inflation; exact binomial band 4–16 of 200;
  one bootstrap name; `cleanup --session` in the table; Lease label for listing; install namespace parameter.

**Round 8** (fresh super-review pass, 3 blockers, checked on this machine's 7.3.9 BTF, kallsyms and sysctls) → v9:
- a typeless `runqueues` ksym needs readable kallsyms, which the probe's capabilities don't give → typed per-CPU
  ksym resolved from BTF; CI runs with `kptr_restrict=1` and the exact capabilities;
- the trial end time was anchored before the user's prompt → anchored to the Lease's creation (dry-run for observe);
- dedup by (key, sequence) dropped split parts → dedup by (key, sequence, part), missing part merges blocks;
- also: trial blocks placed by node-local `cpu.max` change marks, so skew is only a warning; Jobs deleted with
  background propagation; parallelism counted once per period at the first walk entry; open-run term clamped at 0;
  header carries quota and exclusive-CPU fields; arms drawn in step 2; `Infeasible` aborts at once; Lease polled with
  `get`; separate "no CPU limit" and "no quota" messages; binomial band named as a test's acceptance region; three
  hook programs listed; GCC-built 7.x kernel.

**Round 9** (fresh super-review pass, 1 blocker, checked on this machine's 7.3.9 BTF, kallsyms and sysctls) → v10:
- the suggestion's per-run data (`W`, `D`, `P_run`) was neither collected nor sent → the probe copies records with
  `BPF_F_LOCK` every 10 ms, a last-closed-run slot and event count catch short runs, the probe computes per-run values
  and sends ΣD, ΣD′(L′), run and missed-run counts in its lines;
- also: node clocks place blocks (time in every line); half-period sampling limit for the parallelism read; "normally
  out of line" (LTO); observe exits early when no target has a quota; shared pool = the probe's own cpuset; common
  histogram start for all nodes; open windows finished at exit; 40 s alignment budget and the real trial length
  printed; byte arithmetic for the per-CPU cfs_rq; one anchor for the header deadline; `sinceTime` from stream
  timestamps; Job get/watch; `envFrom` denied.

**Round 10** (fresh super-review pass, 1 blocker, checked on this machine's 7.3.9 BTF and kallsyms) → v11:
- a run whose only task blocked gave `P_run` ≈ 0 and an unbounded `D'`, breaking the suggestion for every ordinary
  service → `W/D` as a third lower bound and `D' = min(D, W / min(L', P_run))`;
- also: measured sample timestamps; one suggestion per container (largest per-port `L'`); `cfs_rq` offset 0 checked;
  header deadline by node attach time; only windows starting after the counting start; `sinceTime` truncated;
  "usually" survives rotation; `valueFrom` denied; ΣD′ grid once per container, capped at 64 steps; baseline starts at
  anchor + 2 min; alignment budget covers the CLI's lag; unit cases for run reconstruction and blocked runs.

**Round 11** (fresh super-review pass, 2 blockers, checked on this machine's 7.3.9 kallsyms and BTF) → v12:
- the ΣD′ grid was relative to each pod's limit, so pods with different limits were added at different `L'` → one
  absolute grid in millicores passed by the CLI; the suggestion is the smallest grid value above the largest limit;
- usage-based bounds could overshoot by a tick per running CPU (accounting is not forced on read), so they were not
  lower bounds → divided by (span + one tick) from `CONFIG_HZ`; `W` for `D'` kept as the larger outer delta;
- also: header deadline judged with skew and stream lag; windows assigned to the block of their start, late ones
  counted apart; all counters start at the counting start; share of ΣD from runs with no waiting CPU reported;
  pod-level-only limits get no suggestion; `--container` optional when unambiguous; anchor wording; trial command
  for "can't tell"; volume mount pinned.

**Round 12** (fresh super-review pass, 2 blockers, both from round 11's changes) → v13:
- the "late" rule dropped requests by when the next request arrived (keep-alive pollers lost most samples) → windows
  recorded at their first send and moved within their start block on later sends; only sends after the block closed
  count as late; three block slots so user space reads final blocks;
- the pod-level limit text was wrong (pod-level resources set `cpu.max` without container limits) and contradicted the
  trial refusal → corrected; any pod-level CPU limit means exposure only, no suggestion, no trial, `patch` refuses;
- also: tick measured in the probe (jiffies vs ktime), `nohz_full` reported; grid carried forward above a node's CPU
  count; runs open at the counting start cut; trial command only when step 1 would accept; header carries attach
  time and tick source; `--container` shown optional; unit cases added.

**Round 13** (fresh super-review pass, 1 blocker, from round 12's block scheme) → v14:
- with three slots a window's block closed after 10–20 s, so `--max-request` (30 s) could never remove a stream → K
  slots so a block stays open until `--max-request` has passed, `--max-request` capped at 120 s, "late sends" folded
  into "too long";
- also: slots tagged with their block, a slow reader counted instead of mixing blocks; `cpu.max` marks name the block
  of the read; the CLI resizes on server time, and the probe window covers the extra line lag; `nohz_full` CPUs use
  only the queued-CPU bound; tick from `clock_getres(CLOCK_MONOTONIC_COARSE)`; grid always ends at the node's CPU
  count; reason for the probe's missing CPU limit.

**Round 14** (fresh super-review pass, 2 blockers, from round 13's block scheme) → v15:
- a stream whose send gap straddled the block's close was finalized below `--max-request` and stayed in the p99 →
  signed corrections for any change to an already-read block (moves and removals), drained every 10 s; back to three
  slots;
- the 32 s histogram could not hold the allowed 120 s `--max-request` → 864 buckets to 2^27 µs;
- also: `nohz_full` handling only where the kernel lacks `cfs_task_bw_constrained` (before 6.6), low confidence there;
  baseline ends a block before the first resize mark, resize 5 s after a block boundary and after step 5; `--baseline`
  ≥ 1 min; delta lines with checkpoints instead of cumulative lines; grid summing with a node's next-lower entry, no
  grid when the limit ≥ node CPUs, grid starts above the current limit; `trial` takes `--port` and `--max-request`;
  a block with lost data is left out of the bootstrap.

**Round 15** (fresh super-review pass, 3 blockers) → v16:
- the kernel could not know when a slot had been read, so changes between the copy and the zeroing were lost or
  misplaced → writability decided by the block clock (start block ≥ current − 1), slots read only after a 100 ms grace,
  tags only detect a slow reader;
- the trial bootstrap still described cumulative snapshots and merged blocks → delta line plus corrections per block,
  gaps instead of merges, equal-length blocks;
- runs with no waiting CPU had two contradictory rules (`D' = 0` vs `D' = D`) → one rule: such runs keep `D' = D`;
- also: corrections map keyed by (key, block, bucket), exposure-only changes included; nodes without a grid add ΣD;
  grid lines split; `--baseline` rounded to blocks; summed latency from bucket midpoints; stale wording removed;
  `trial --max-request` cap shown.

**Round 16** (fresh super-review pass, 1 blocker, checked against this machine's kernel config) → v17:
- tracing programs are preemptible (`PREEMPT_RCU`), and a throttled target can stay preempted inside its own send hook
  past the 100 ms grace, so a write could land in a re-used slot or a drained correction → post-write clock recheck
  counts late writes and drops the affected blocks; corrections are cumulative and only deleted once their block can
  have no live window;
- also: a first send after the block closed is a correction; baseline requests running into the resize stated as a
  conservative error; corrections map sizing; grace explained; grid summing defined once; share clamped; "first
  mark − 2" wording.

**Round 17** (fresh super-review pass, 1 blocker) → v18:
- correction entries were deleted while a stream could still remove its window (a heartbeat crossing `--max-request`
  long after its block), and a preallocated hash reuses deleted elements → corrections are events in a BPF ring buffer
  (5.8+, preemption-safe reserve/submit), nothing is deleted, a failed reserve is counted per block;
- also: exact late-write condition (`current ≥ start + 2`) and flagged blocks; correctness rests on the grace, not on
  barrier semantics; one monotonic clock on both sides; "too long" counted when a window ends, nothing scans sockets;
  exit behaviour stated in Aggregation; `cpu.max` marks moved to Cgroups; three samples for a 20 ms span; stale
  "drain" wording removed.

**Round 18** (fresh super-review pass): **no blockers.** Its questions and nits were applied anyway in v19: per-block
counters in a never-deleted array map; exit order (detach, RCU-tasks grace, empty ring buffer, read slots); retag
ordering for a slow reader; the third `P_run` bound taken only inside the run; window starts stop at end −
`--max-request`; negative buckets clamped and counted; "every flagged block"; start block, not current block;
correction events stay on the node; the impossible "ends past it" clause removed.

## Implementation notes (v1 code against this design)

Where the code knowingly differs from the text above, and why:

- **`--allow-restart` is not offered.** A container whose CPU `resizePolicy` is `RestartContainer` restarts into a
  new cgroup that the probe does not follow, so the trial could never see its own resize; `trial` refuses such
  containers.
- **Parallelism bound.** A CPU counts toward "throttled at once with queued work" when it is throttled and its
  cfs_rq had queued tasks at the moment of the throttle (read in fexit `tg_throttle_down`), until its unthrottle. A
  throttled cfs_rq can't run, so those tasks wait together. This replaces the per-half-period sampling at
  `tg_unthrottle_up`, needs no remote reads, and drops one BPF program.
- **Deleting a session's Jobs** lists and deletes them one by one, so the shipped roles need no `deletecollection`.
- **`cleanup`** deletes only finished Jobs past their TTL unless `--session` is given, so it never removes logs an
  `observe --session` rebuild still needs.
- **Probe exit order** waits 200 ms after detaching instead of an RCU-tasks grace period, which user space cannot
  request. A hook delayed beyond that writes after the probe has read its slots or closed its ring buffer, and
  that write is lost without a trace; 200 ms is far more than a hook runs even when preempted on a busy CPU.
- **Skipped hook runs.** The kernel skips a fentry, fexit or `tp_btf` program while another run of the same program
  is in progress on that CPU: preempted (tracing programs disable migration, not preemption) or interrupted by a
  softirq that hits the same hook (`tp_btf` runs with preemption off, so only the softirq case applies to it). It
  counts the skip in the program's `recursion_misses` (5.12+). On crowded CPUs
  this happens: the end-to-end suite saw about 1 in 700 receive or send hook runs skipped with 18 cases sharing 12
  CPUs. A skipped receive or send hook would merge two requests into one window, losing one request and inflating
  the tail, so the socket state keeps the highest `end_seq` a hook saw and `write_seq` after the last send a hook
  saw. When TCP's own counters moved past them, a boundary went by unseen, and the affected window is left out and
  counted as a **hook gap** instead of being merged:
  - new data while a window waits for its response, with `write_seq` past the last seen send: the response went out
    unseen, so the window is left out;
  - a new request, or the connection's close, while the previous response's last send went unseen: the recorded
    window ends too early, so it is taken out again;
  - in-order data the kernel took (`rcv_nxt` past `rcv_seen`) before the segment that starts a window: the window's
    first bytes went by unseen, so its start is unknown and it is left out;
  - a send with `rcv_nxt` past `rcv_seen` after a response (or, while a window waits, together with an unseen
    send): a request arrived unseen and this is its response. A segment without data (an ACK, a FIN) does not move
    `rcv_seen` past data that went by unseen before it, so it can't hide that request;
  - a TFO SYN whose data no early-data hook saw (`bytes_received` already above 0 at `ESTABLISHED`): that request is
    counted as a gap.

  A send can process received segments before its fexit (the backlog is flushed every few skbs), with `write_seq`
  already moved by its own data. An fentry on `tcp_sendmsg` (and `tcp_sendpage` where it exists), the callers that
  take the socket lock, records in task storage the socket, `write_seq` at the start of the send and its size; a
  receive hook that runs in that task with the socket lock owned, while the send still has bytes to copy
  (`write_seq` − start < size), compares with that, so pipelined requests that arrive during a large response are
  not taken for unseen sends. Task storage follows the task when it moves to another CPU mid-send. A skipped fexit
  leaves a record that no later receive matches once its send copied everything; a partial send's record is
  cleared by an fentry on `tcp_recvmsg` and `tcp_close`, and by the task's next send. Segments processed in softirq
  while the send waits for send buffer (lock released), and kTLS sends (which call `tcp_sendmsg_locked` directly),
  still compare with `write_seq`, and such a request is left out as a gap. The kernel allows 38 fentry and fexit
  programs on one function together (`BPF_MAX_TRAMP_LINKS`), which is why the record is taken in the callers: each
  probe puts one program on each function, so a node runs at most 38 sessions at once, fewer when other tools
  attach to the same functions; a probe that can't attach says so and its node is not covered.

  The FIN the app sends on close or shutdown adds one to `write_seq` and is accounted for at the `FIN_WAIT1` and
  `LAST_ACK` transitions, so a request the server closes without answering still counts as "without a response".
  Two requests lost back to back on one connection count as one gap. Every checkpoint carries each program's skipped
  runs since the counting start, and the report warns per node; it is approximate only when windows were left out
  or a throttle hook was skipped. With gaps, each port also gets `p99UpperNs`, the p99 if twice the gaps' count of
  requests had been left out and all of them had been the slowest. Skips come with busy CPUs and so lean toward slow requests, so `trial` is inconclusive when
  more than 1% of an arm's requests were left out, and lists both arms' counts otherwise. The end-to-end suite checks
  that the requests the tool left out are between the hook gaps and twice that (counted + gaps = the client's count
  when no two losses were back to back), with gaps never more than the skipped socket hook runs.
- **TFO hook.** Passive TCP Fast Open is seen at fexit `tcp_try_fastopen`, which returns the child it created with
  the SYN's data queued. The fentry on `tcp_fastopen_add_skb` stays as an optional second hook: on 7.3 GCC splits
  that function (`tcp_fastopen_add_skb.part.0`) and the TFO path calls the split-off part, so the fentry never fires
  there; the end-to-end TFO case found this.
- **Log streams across kubelet restarts.** A restarting kubelet answers log requests with 404 before it has resynced
  its containers; the CLI then checks the pod itself and gives a node up only when its probe pod is really gone,
  and retries transient API errors instead of failing the node.
- **Adopted connections** that have received nothing yet (`bytes_received` is 0) start their first window at their
  first data, since it can only be the start of a request; only connections already used before the probe attached
  wait for their first send. This also covers a connection whose open the tracepoint missed. A connection restored
  mid-request (CRIU, `TCP_REPAIR`) would count its first window short.
- **Admission policy** also denies lifecycle hooks, liveness, readiness and startup probes (an `httpGet` with any
  `host` makes the kubelet send requests from the node), `runtimeClassName` (another runtime handler can add host
  devices and mounts; sandboxed runtimes have no host kernel for the probe) and resource claims. It also denies a
  system priority (`spec.priority` ≥ 1000000000, which the admission plugin fills in from `priorityClassName`): with
  `nodeName` set the kubelet evicts other pods to admit a system-critical pod. Resources may be at most the probe's
  own (20m CPU and 64Mi requested, a 128Mi memory limit), with no extended resources and no pod-level `spec.resources`; a CPU limit a LimitRange adds
  is accepted.
- **`observe --session`** waits for probe pods that are still running, up to their Jobs' deadline plus 30 s; Pending
  or Unknown pods are reported as not covered without waiting. It takes the workload, the pod-level-limit flag, the
  `--max-share` and the counting start from the probe config in the pod spec, so the rebuilt report gives the same
  verdicts, suggestion rules and late-attach rule as the live one; a `--max-share` given with `--session` overrides
  the session's. A node whose log lost parts (a rotation) is not covered, and the others are still reported. It
  prints the report and exits non-zero when no node was covered.
- **Trial Lease** is renewed until the CLI has reverted the pods, so `cleanup` never sees a trial that is still
  reverting as expired. A resized pod whose `cpu.max` change no probe saw makes the trial inconclusive, since its
  trial window might start before its resize. The trial also notes when the control arm's share of both arms' requests (per counted pod-block, so gap blocks and
  a change in the total load cancel) moved by more than 10% after the resize: nothing changed on those pods, so a load balancer favouring faster pods moved traffic between
  the arms, which changes both arms' latency and pulls the measured effect toward 0. The 1% hook-gap rule compares a container's gaps with its requests
  over the whole session, every port, as the gaps are counted.

Not yet done, and so not claimed: the ground-truth, A/A calibration and A/B coverage runs (Verification); the arm64,
distro and GCC-built 7.x kernel jobs; the early-data cases on the matrix kernels; the arm64 probe image; a first run of the release workflow (the first release, which
also gives the Krew index its `plugins/throttle.yaml`).
