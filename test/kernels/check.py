#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Checks what test/kernels/vm-inner.sh measured: every request the client
# completed was counted (up to hook gaps), and the throttle hooks fired.
#   check.py <report.json> <client.json>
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
