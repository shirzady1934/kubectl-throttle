#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Runs inside a kernel-matrix VM: loads and attaches the probe as the probe pod
# runs it, as root with only CAP_BPF and CAP_PERFMON in its bounding,
# permitted and effective sets, and prints what it selected.
set -euo pipefail

readonly LOADCHECK=./bin/loadcheck

if ! command -v setpriv >/dev/null; then
  echo "setpriv not found (util-linux)" >&2
  exit 1
fi
uname -r
setpriv --bounding-set=-all,+bpf,+perfmon --inh-caps=-all,+bpf,+perfmon \
  --ambient-caps=-all,+bpf,+perfmon -- "${LOADCHECK}"
