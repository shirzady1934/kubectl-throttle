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

python3 -I - "${DIR}/report.json" "${DIR}/client.json" <<'PY'
import json, sys
rep = json.load(open(sys.argv[1]))
client = json.load(open(sys.argv[2]))
h, r = rep["header"], rep["report"]
print("hooks:", h.get("hooks"))
port = [p for p in r["ports"] if p["port"] == 8080][0]
cov = r["containers"][0]["coverage"]
print(f"tool {port['requests']} requests, client {client['requests']}; share {port['throttleShare']:.3f}; "
      f"throttle events {cov['throttleEvents']}, cpu.stat periods {r['containers'][0]['throttledPeriods']}")
ok = True
if r.get("notCovered"):
    print("FAIL: not covered:", r["notCovered"]); ok = False
if client.get("errors"):
    print(f"FAIL: {client['errors']} client errors"); ok = False
gaps = cov.get("hookGaps", 0)
lost = client["requests"] - port["requests"]
# Two requests lost back to back on one connection count as one gap.
if not gaps <= lost <= 2 * gaps:
    print(f"FAIL: counted {port['requests']} with {gaps} hook gaps, client {client['requests']}"); ok = False
if cov["throttleEvents"] == 0 or r["containers"][0]["throttledPeriods"] == 0:
    print("FAIL: no throttling seen"); ok = False
print("PASS" if ok else "FAIL")
sys.exit(0 if ok else 1)
PY
