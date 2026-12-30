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
| `install [--bind-group g]… [--bind-user u]… [--print]` | the cluster side, as cluster-admin (Install below) |
| `uninstall [--dry-run]` | deletes what `install` made, with any running probe |
| `version` | nothing: prints the plugin version and the probe image it runs |

Verdicts: `not enough data` (under 10,000 requests), `suspect` (at or above `--max-share`, default 10% of the p99
tail in throttled runs), `minor` (≥ 1%), `clear`. A suspect verdict is a bound, not proof: `trial` measures.

## Install

You need Kubernetes 1.30 or later (1.35 for `trial`), and cluster-admin once, to install the namespace and its
admission policy. After that, running sessions needs only the roles in `rbac.yaml`. Check the requirements below
first.

**1. The plugin**, on each machine that runs sessions. With [Krew](https://krew.sigs.k8s.io/):

```sh
kubectl krew install throttle
kubectl throttle version
```

The plugin is submitted to the central krew-index and under review; until it is merged, install it from this
repository's own index instead:

```sh
kubectl krew index add throttle https://github.com/shirzady1934/kubectl-throttle.git
kubectl krew install throttle/throttle
```

`kubectl krew upgrade throttle` gets later releases; a cluster-admin then runs the new release's
`kubectl throttle install` (step 2): until then the new plugin's probes are refused.

Without Krew, pick a version from the [releases](https://github.com/shirzady1934/kubectl-throttle/releases) and your
platform (`linux` or `darwin`, with `amd64` or `arm64`). On Linux and macOS:

```sh
VERSION=v0.1.0 PLATFORM=linux_amd64
BASE=https://github.com/shirzady1934/kubectl-throttle/releases/download/$VERSION
NAME=kubectl-throttle_${VERSION}_${PLATFORM}
curl -fsSLO "$BASE/$NAME.tar.gz" &&
  curl -fsSL "$BASE/SHA256SUMS" | grep " $NAME.tar.gz\$" | sha256sum -c - &&
  tar -xzf "$NAME.tar.gz" &&
  sudo install "$NAME/kubectl-throttle" /usr/local/bin/ &&
  kubectl throttle version
```

Each step runs only if the one before it worked, so a failed download or checksum stops before `sudo`. The last
command prints the version and the probe image the plugin runs. On macOS, use `shasum -a 256 -c -` for
`sha256sum -c -`; an archive downloaded with a browser instead of `curl` is quarantined: run
`xattr -d com.apple.quarantine kubectl-throttle` once. On Windows, download
`kubectl-throttle_<version>_windows_amd64.tar.gz` and `SHA256SUMS`, compare `certutil -hashfile <archive> SHA256` with
its line, unpack it with `tar -xzf <archive>`, and put `kubectl-throttle.exe` on your `PATH`.

**2. The cluster side**, once per cluster, by a cluster-admin with the plugin. It applies the `kubectl-throttle`
namespace, the admission policy that admits only this release's probe image there, and the roles, and binds the
observe roles to the group (or `--bind-user`) that will run sessions. Grant them only to people you would trust with
node root ([docs/rbac.md](docs/rbac.md) says why); the trial role is bound per target namespace, by hand:

```sh
kubectl throttle install --bind-group your-group
# only for trial: in each namespace it may resize, and the trial lock
kubectl create rolebinding kubectl-throttle-trial-your-group -n your-app-namespace \
  --clusterrole kubectl-throttle-trial --group your-group
kubectl create rolebinding kubectl-throttle-trial-your-group -n kubectl-throttle \
  --role kubectl-throttle-trial --group your-group
```

Running `install` again with another `--bind-group` adds that group; nobody loses access. After a plugin upgrade, run
it again: the new release's image is allowed next to the earlier ones, so plugins not yet upgraded keep working.
`--dry-run` sends the manifests to the API server as a dry run. For GitOps, `--print` writes them, and each release
attaches the same `install.yaml` and `rbac.yaml`; use either `install` or GitOps, not both. Those files allow only
their release's image and bind only the subjects given: when upgrading with GitOps, keep the earlier images in
`probe-images.allowed` until every plugin is upgraded.

**3. A first session:**

```sh
kubectl throttle observe deploy/api -n your-app-namespace --for 5m
```

The probe image is pulled from ghcr.io by the digest `kubectl throttle version` prints. If your nodes pull from a
mirror, copy the image with a tool that keeps its digest (`crane copy`, `skopeo copy --preserve-digests`), run
`kubectl throttle install --image <mirror>/kubectl-throttle-probe@sha256:<that digest>` to allow it, and pass the same
`--image` to every command.

**Uninstall**, by a cluster-admin: `cleanup` reverts any trial whose CLI died and removes finished Jobs; `uninstall`
then deletes the observe bindings, the namespace (with any running probe and the trial lock binding), the policy and
the roles, in that order, so the namespace is never left without its policy. It asks first, and refuses while a trial
Lease exists.

```sh
kubectl throttle cleanup
kubectl throttle uninstall
```

## Requirements

- Kubernetes ≥ 1.30; `trial` needs ≥ 1.35 (in-place pod resize).
- Linux nodes with cgroup v2 and BTF, x86-64 kernels ≥ 5.15. CI loads the probe and measures a throttled server on
  5.15, 6.1, 6.6, 6.12, 6.18, 7.2 and bpf-next (little-vm-helper's kernels); the e2e suite runs on 7.3. arm64 nodes
  are not covered yet: the probe image is amd64-only until arm64 kernels are tested, and such nodes are reported as
  not covered.
- The probe needs only `CAP_BPF` and `CAP_PERFMON`; the policy admits nothing else in its namespace.

## How it works

See [docs/design.md](docs/design.md). In short: fexit hooks on `tg_throttle_down`/`tg_unthrottle_up` keep, per
container, the time spent inside throttled runs; socket hooks time each server-side request from its first byte
to its last write; each request's exposure is the throttled time inside its window, aggregated in the kernel into
log-linear histograms. Only aggregates leave the node.

## Build

```sh
make generate                 # rebuild the eBPF object (clang)
make vet test build
make loadcheck                # load and attach on this machine's kernel (root)
test/kernels/vm.sh <vmlinuz>  # the CI kernel check on any kernel, with virtme-ng
make dist VERSION=v1.2.3 PROBE_IMAGE=<ref@sha256:…>
```

`hack/probecheck` runs the probe against any cgroup directory, outside Kubernetes. The end-to-end suite runs on a
kind cluster (phases A–D; CI runs A on every push, B and C weekly):

```sh
test/e2e/cluster.sh
KT_CONTEXT=kind-kt go test -tags e2e ./test/e2e/suite -run '^TestA' -v -timeout 2h -parallel 4
```

`make dist` writes the release files, as the release workflow does: the archives (built with `PROBE_IMAGE` as their
default), `install.yaml` allowing it, `rbac.yaml`, `SHA256SUMS` and the Krew manifest `throttle.yaml`. Pushing a
`v*` tag runs the whole CI on it and then `.github/workflows/release.yaml`: the signed probe image on ghcr.io, then
the GitHub release, and then krew-release-bot, which opens the version bump PR in the central
[krew-index](https://github.com/kubernetes-sigs/krew-index). A tag with a `-` (`v1.2.3-rc.1`) is released as a
pre-release and does not go to Krew. The Krew manifest's text is in `.krew.yaml`, the bot's template, written by
`go run ./hack/krewmanifest -template`; a test renders it the way the bot does and checks that it equals the
release's `throttle.yaml`. A release reaches Krew users once the bot's pull request is merged. `plugins/throttle.yaml`
here, updated from the release's `throttle.yaml`, serves only those who added this repository as a Krew index before
the plugin was in krew-index; they move with `kubectl krew uninstall throttle`, `kubectl krew install throttle` and
`kubectl krew index remove throttle`.

## License

GPL-3.0-or-later. The vendored libbpf headers in `bpf/include` are LGPL-2.1 OR BSD-2-Clause.
