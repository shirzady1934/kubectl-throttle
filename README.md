# kubectl-throttle

Is the CPU limit hurting this workload's p99, what should it be, and does the fix work?

CPU limits on Kubernetes cause CFS-bandwidth throttling, which shows up as tail latency rather than as high
CPU usage. `cpu.stat` tells you how much a container was throttled, not whether the slow requests were the
throttled ones. `kubectl-throttle` ties every request to throttling with eBPF, suggests the smallest limit that
meets a target, tests it with an A/B in-place resize, and writes the change into your manifests. Nothing keeps
running in the cluster: each command starts short-lived probe Jobs that remove themselves.

```
$ kubectl throttle observe deploy/api -n demo --for 5m
CONTAINER  PORT  REQUESTS  P50     P99      THROTTLE SHARE OF P99  VERDICT
app        8080  19427     47.6ms  413.7ms  100.0%                 suspect

app:8080 is suspect: 100% of its p99 tail overlaps throttled runs.
  Suggested limit (estimate): …
Next: kubectl throttle trial deploy/api -n demo --container app --limit … --port 8080

$ kubectl throttle trial deploy/api -n demo --container app --limit 1 --for 10m
  p99 change from the resize (difference-in-differences): -826.6ms, 95% interval [-1005.3ms, -288.0ms]
  throttle share of p99 during the trial: resized 0.0%, control 99.9%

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

`hack/probecheck` runs the probe against any cgroup directory, outside Kubernetes.

## License

GPL-3.0-or-later. The vendored libbpf headers in `bpf/include` are LGPL-2.1 OR BSD-2-Clause.
