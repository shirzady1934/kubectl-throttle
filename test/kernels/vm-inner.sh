#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Runs inside the VM that test/kernels/vm.sh boots, as root.
set -euo pipefail

readonly DIR="$1"
readonly CG=/sys/fs/cgroup
uname -r

if [[ ! -f "${CG}/cgroup.controllers" ]]; then
  mount -t cgroup2 none "${CG}"
fi
echo "+cpu" > "${CG}/cgroup.subtree_control"
mkdir -p "${CG}/kt"
echo "30000 100000" > "${CG}/kt/cpu.max"

# The attach check, with exactly the probe's capabilities.
setpriv --bounding-set=-all,+bpf,+perfmon --inh-caps=-all,+bpf,+perfmon \
  --ambient-caps=-all,+bpf,+perfmon -- "${DIR}/loadcheck"

# The server, inside the limited cgroup.
bash -c "echo \$\$ > ${CG}/kt/cgroup.procs; exec ${DIR}/ktwl serve -ports 8080 -cpu 5ms" 2> "${DIR}/server.log" &
server=$!
"${DIR}/ktwl" load -target 127.0.0.1:8080 -rate 50 -conns 8 2> "${DIR}/load.log" &
load=$!
sleep 1

setpriv --bounding-set=-all,+bpf,+perfmon --inh-caps=-all,+bpf,+perfmon \
  --ambient-caps=-all,+bpf,+perfmon -- \
  "${DIR}/probecheck" -root "${CG}" -report "${CG}/kt" 8080 90 > "${DIR}/report.json" 2> "${DIR}/probe.log" &
probe=$!
for _ in $(seq 1 120); do
  if grep -q attached "${DIR}/probe.log"; then
    break
  fi
  sleep 0.5
done
if ! grep -q attached "${DIR}/probe.log"; then
  echo "FAIL: the probe did not attach" >&2
  cat "${DIR}/probe.log" >&2
  exit 1
fi
sleep 3 # past the counting start (2 s after the probe started)
now="$(date +%s%3N)"
"${DIR}/ktwl" ctl run "$((now + 1000))" "$((now + 30000))" > /dev/null
"${DIR}/ktwl" ctl report > "${DIR}/client.json"
probe_rc=0
wait "${probe}" || probe_rc=$?
kill "${server}" "${load}"
if (( probe_rc != 0 )); then
  echo "FAIL: probecheck exited ${probe_rc}" >&2
  cat "${DIR}/probe.log" >&2
  exit 1
fi

# The assertions need python3; the CI image may not have it, so CI runs
# check.py on the runner instead (KT_CHECK=0).
if [[ "${KT_CHECK:-1}" == 1 ]]; then
  python3 -I "${DIR}/check.py" "${DIR}/report.json" "${DIR}/client.json"
fi
