#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Boots a kernel with virtme-ng and runs the probe there against a server in a
# cgroup limited to 300m, then checks that every request the client completed
# was counted and that the throttle hooks fired.
#
#   test/kernels/vm.sh <kernel: a bzImage, a vmlinuz, or "host">
#
# Needs vng (virtme-ng), qemu and go. Nothing is written outside a temporary
# directory except Go's build cache.
set -euo pipefail

if [[ $# -ne 1 ]]; then
  echo "usage: $0 <kernel image | host>" >&2
  exit 2
fi
for tool in vng go; do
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
cp "${ROOT}/test/kernels/vm-inner.sh" "${ROOT}/test/kernels/check.py" "${WORK}/"

run=()
if [[ "$1" != "host" ]]; then
  run=(--run "$1")
else
  run=(--run)
fi
vng "${run[@]}" --user root --cpus 4 --memory 2G --rwdir "${WORK}" -- bash "${WORK}/vm-inner.sh" "${WORK}"
