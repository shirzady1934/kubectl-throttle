#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Boots a kernel with virtme-ng and runs the probe there against a server in a
# cgroup limited to 300m, then checks that every request the client completed
# was counted and that the throttle hooks fired.
#
#   test/kernels/vm.sh <kernel: a bzImage, a vmlinuz, or "host">
#
# Needs vng (virtme-ng) with busybox (for its initramfs), qemu, python3 and
# go. Nothing is written outside a temporary directory except Go's build cache.
set -euo pipefail

if [[ $# -ne 1 ]]; then
  echo "usage: $0 <kernel image | host>" >&2
  exit 2
fi
for tool in vng go python3; do
  if ! command -v "${tool}" >/dev/null; then
    echo "${tool} not found" >&2
    exit 1
  fi
done

root="$(cd "$(dirname "$0")/../.." && pwd)"
readonly ROOT="${root}"
work="$(mktemp -d)"
readonly WORK="${work}"
trap 'rm -rf "${WORK}"' EXIT

for cmd in hack/loadcheck hack/probecheck test/e2e/ktwl; do
  CGO_ENABLED=0 go build -C "${ROOT}" -trimpath -o "${WORK}/$(basename "${cmd}")" "./${cmd}"
done
cp "${ROOT}/test/kernels/vm-inner.sh" "${WORK}/"

run=()
if [[ "$1" != "host" ]]; then
  run=(--run "$1")
else
  run=(--run)
fi
# 9p, not virtiofs: kernels before about 6.x cannot mount the virtiofs root.
# Without virtio-serial (5.15) vng falls back to the console: the guest's
# output shows only with -v, and vng's exit status is 255 either way. So the
# guest writes its own status into WORK, and the host judges the results.
# A guest that hangs is killed after 10 minutes and leaves no status.
timeout 600 vng -v --force-9p "${run[@]}" --user root --cpus 4 --memory 2G --rwdir "${WORK}" -- \
  bash -c "sysctl -qw kernel.kptr_restrict=1 && bash '${WORK}/vm-inner.sh' '${WORK}'; echo \$? > '${WORK}/status'" \
  > "${WORK}/console.log" 2>&1 || true
grep -vE '^\[ *[0-9]+\.[0-9]+\]' "${WORK}/console.log" || true # the guest's output, without kernel messages
status="$(cat "${WORK}/status" 2>/dev/null || true)"
status="${status:-none: the VM did not finish}"
if [[ "${status}" != "0" ]]; then
  echo "FAIL: vm-inner.sh status ${status}" >&2
  tail -40 "${WORK}/console.log" >&2
  exit 1
fi
python3 -I "${ROOT}/test/kernels/check.py" "${WORK}/report.json" "${WORK}/client.json"
