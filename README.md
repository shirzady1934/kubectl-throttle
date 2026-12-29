# kubectl-throttle

Is the CPU limit hurting this workload's p99, what should it be, and does the fix work?

CPU limits on Kubernetes cause CFS-bandwidth throttling, which shows up as tail latency rather than as high
CPU usage. `cpu.stat` tells you how much a container was throttled, not whether the slow requests were the
throttled ones. `kubectl-throttle` ties every request to throttling with eBPF, suggests the smallest limit that
meets a target, tests it with an A/B in-place resize, and writes the change into your manifests. Nothing keeps
running in the cluster: each command starts short-lived probe Jobs that remove themselves.

```
$ kubectl throttle observe deploy/api -n demo --for 5m
╭─ kubectl-throttle observe ─────────────────────────────────────────╮
│ Workload  demo/deployment/api                                      │
│ Session   a19143a9                                                 │
│ Counted   5m0s                                                     │
│ Budget    suspect at 10% or more of the p99 tail in throttled runs │
╰────────────────────────────────────────────────────────────────────╯

╭─ Ports ─────────────────────────────────────────────────────────────────────────╮
│ CONTAINER   PORT   REQUESTS     P50      P99   THROTTLED P99   VERDICT          │
│ ────────────────────────────────────────────────────────────────────────        │
│ app         8080      16011   4.3ms   89.1ms           99.9%   ▲ suspect        │
│                                                                                 │
│ THROTTLED P99: the share of the p99 tail's time that overlapped throttled runs. │
╰─────────────────────────────────────────────────────────────────────────────────╯

╭─ app:8080 is suspect ────────────────────────────────────────╮
│ 99.9% of its p99 tail overlaps throttled runs (budget 10%).  │
│ Suggested limit  2050m (estimate)                            │
│ Predicted        throttled share 9.2%, p99 89.1ms → 8.3ms    │
│ This is a bound, not proof: run trial to measure the effect. │
╰──────────────────────────────────────────────────────────────╯

╭─ Container app ───────────────────────────────────────────────────╮
│ Throttled       945 periods, 2m27.549s in total                │
│ Throttled runs  182 (0 missed)                                    │
│ Connections     672 new, 0 adopted                                │
│ Left out        0 health checks, 0 too long, 0 without a response │
╰───────────────────────────────────────────────────────────────────╯

Next, measure the suggested limit:
  kubectl throttle trial deployment/api -n demo --container app --limit 2050m --port 8080

$ kubectl throttle trial deploy/api -n demo --container app --limit 1 --for 10m --yes
╭─ kubectl-throttle trial b2edb628 ─────────────╮
│ Workload       demo/deployment/api            │
│ Container      app                            │
│ New CPU limit  1                              │
│ Measured       10m0s                          │
│ Seed           1                              │
│ Resized        api-6f9c-2xk4p, api-6f9c-8qz7d │
│ Control        api-6f9c-c5m2t, api-6f9c-wl9hn │
╰───────────────────────────────────────────────╯

╭─ Result ──────────────────────────────────────────────────────────────────────╮
│ Verdict        ▼ the higher limit lowered p99: the limit was hurting the tail │
│ p99 change     -478.0ms (difference-in-differences)                           │
│ 95% interval   [-500.0ms, -29.0ms]                                            │
│ Throttled p99  resized 3.5%, control 99.9% (during the trial)                 │
╰───────────────────────────────────────────────────────────────────────────────╯

$ kubectl throttle patch deploy/api -n demo -f deploy.yaml --limit 1 --write
```

## Commands

| Command | What it changes in the cluster |
|---|---|
| `observe <workload>` | probe Jobs only; prints a verdict per port and, for `suspect`, a suggested limit |
| `observe --session <id>` | nothing: rebuilds a finished session's report from its probe logs |
| `trial <workload> --limit X` | asks first; then one Lease, probe Jobs, and an in-place raise of half the pods, reverted at the end |
| `patch <workload> -f <file> --limit X` | nothing: prints the diff; writes the local file with `--write` |
| `cleanup` | deletes finished probe Jobs past their 1h rebuild window and stale trial Leases; reverts trials whose CLI died |

Verdicts: `not enough data` (under 10,000 requests), `suspect` (at or above `--max-share`, default 10% of the p99
tail in throttled runs), `minor` (≥ 1%), `clear`. A suspect verdict is a bound, not proof: `trial` measures.

## Install

```
kubectl apply -f deploy/install.yaml   # the dedicated namespace and its admission policy
kubectl apply -f deploy/rbac.yaml      # roles; read docs/rbac.md before binding them
go install github.com/shirzady1934/kubectl-throttle/cmd/kubectl-throttle@latest
```

Requirements: Kubernetes ≥ 1.30 (≥ 1.35 for `trial`), cgroup v2 nodes with BTF, x86-64 kernels ≥ 5.15 (arm64
nodes are not covered yet: the probe image is amd64-only until the arm64 kernel jobs run). The probe needs `CAP_BPF` and `CAP_PERFMON`; the policy in `deploy/install.yaml` admits nothing else in its
namespace. See [docs/rbac.md](docs/rbac.md) for who should hold which role.

## How it works

See [docs/design.md](docs/design.md). In short: fexit hooks on `tg_throttle_down`/`tg_unthrottle_up` keep, per
container, the time spent inside throttled runs; socket hooks time each server-side request from its first byte
to its last write; each request's exposure is the throttled time inside its window, aggregated in the kernel into
log-linear histograms. Only aggregates leave the node.

## Development

```
make generate   # rebuild the eBPF object (clang)
make test vet
make loadcheck  # load and attach on this machine's kernel (root)
```

`hack/probecheck` runs the probe against any cgroup directory, outside Kubernetes. The end-to-end suite runs on a
kind cluster (phases A–D; CI runs A on every push, B and C weekly):

```
test/e2e/cluster.sh
KT_CONTEXT=kind-kt go test -tags e2e ./test/e2e/suite -run '^TestA' -v -timeout 2h -parallel 4
```

## License

GPL-3.0-or-later. The vendored libbpf headers in `bpf/include` are LGPL-2.1 OR BSD-2-Clause.
