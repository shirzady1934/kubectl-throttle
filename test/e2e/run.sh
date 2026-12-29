#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
#
# End-to-end run on a throwaway kind cluster: builds the probe image, pushes it
# to a local registry by digest, installs the policy, deploys a CPU-limited
# demo service under load, runs observe and a trial, and checks the results.
#
# Needs kind, docker, kubectl and go. Environment:
#   CLUSTER  kind cluster name (default kt); created when missing
#   KEEP     0 deletes the cluster at the end (default 1: keep it)
set -euo pipefail

readonly CLUSTER="${CLUSTER:-kt}"
readonly CTX="kind-${CLUSTER}"
readonly REGISTRY="localhost:5001"

for tool in kind docker kubectl go; do
  if ! command -v "${tool}" >/dev/null; then
    echo "${tool} not found: install it first (kind: go install sigs.k8s.io/kind@latest)" >&2
    exit 1
  fi
done

here="$(cd "$(dirname "$0")" && pwd)"
readonly HERE="${here}"
readonly ROOT="${HERE}/../.."
work="$(mktemp -d)"
readonly WORK="${work}"
trap 'rm -rf "${WORK}"' EXIT

if ! kind get clusters | grep -qx "${CLUSTER}"; then
  # The registry may already run from an earlier cluster.
  if ! docker inspect kt-registry >/dev/null 2>&1; then
    docker run -d --restart=no -p "127.0.0.1:5001:5000" --name kt-registry registry:2 >/dev/null
  fi
  kind create cluster --name "${CLUSTER}" --config "${HERE}/kind.yaml"
  docker network connect kind kt-registry 2>/dev/null || echo "kt-registry already on the kind network"
  mapfile -t nodes < <(kind get nodes --name "${CLUSTER}")
  for node in "${nodes[@]}"; do
    docker exec "${node}" mkdir -p "/etc/containerd/certs.d/${REGISTRY}"
    printf '[host."http://kt-registry:5000"]\n' \
      | docker exec -i "${node}" cp /dev/stdin "/etc/containerd/certs.d/${REGISTRY}/hosts.toml"
  done
fi

CGO_ENABLED=0 go build -C "${ROOT}" -trimpath -o "${WORK}/probe" ./cmd/probe
CGO_ENABLED=0 go build -C "${ROOT}" -trimpath -o "${WORK}/kubectl-throttle" ./cmd/kubectl-throttle
printf 'FROM scratch\nCOPY probe /probe\nENTRYPOINT ["/probe"]\n' > "${WORK}/Dockerfile"
docker build -q -t "${REGISTRY}/kt-probe:e2e" "${WORK}" >/dev/null
digest="$(docker push "${REGISTRY}/kt-probe:e2e" | sed -n 's/.*digest: \(sha256:[0-9a-f]*\).*/\1/p')"
if [[ -z "${digest}" ]]; then
  echo "could not read the pushed image digest" >&2
  exit 1
fi
readonly IMAGE="${REGISTRY}/kt-probe@${digest}"

sed "s|ghcr.io/shirzady1934/kubectl-throttle-probe@sha256:0\{64\}|${IMAGE}|" "${ROOT}/deploy/install.yaml" \
  | kubectl --context "${CTX}" apply -f -
kubectl --context "${CTX}" apply -f "${HERE}/demo.yaml"
kubectl --context "${CTX}" -n demo rollout status deploy/api --timeout=300s
sleep 30 # let the load reach a steady state

kt=("${WORK}/kubectl-throttle" --context "${CTX}" --image "${IMAGE}")

"${kt[@]}" -n demo observe deploy/api --for 3m -o json > "${WORK}/observe.json"
python3 - "${WORK}/observe.json" <<'PY'
import json, sys
r = json.load(open(sys.argv[1]))
ports = [p for p in r["ports"] if p["port"] == 8080 and not p.get("tlsFirst")]
assert ports, "no data for port 8080"
p = ports[0]
assert p["requests"] >= 10000, f"only {p['requests']} requests"
assert p["verdict"] == "suspect", f"verdict {p['verdict']} on a saturated 300m limit"
assert not r.get("notCovered"), r.get("notCovered")
print("observe ok:", p["requests"], "requests, share", round(p["throttleShare"], 3))
PY

"${kt[@]}" -n demo trial deploy/api --container app --limit 1 --baseline 2m --for 3m --yes --seed 1 -o json \
  > "${WORK}/trial.json"
python3 - "${WORK}/trial.json" <<'PY'
import json, sys
r = json.load(open(sys.argv[1]))
s = r["stats"]
assert r["resizedThrottleShare"] < r["controlThrottleShare"], r
assert s["highNs"] < 0 or s["inconclusive"], s
print("trial ok: did", round(s["didNs"] / 1e6, 1), "ms", "inconclusive" if s["inconclusive"] else "")
PY
limits="$(kubectl --context "${CTX}" -n demo get pods -l app=api \
  -o jsonpath='{range .items[*]}{.spec.containers[0].resources.limits.cpu}{"\n"}{end}' | sort -u)"
if [[ "${limits}" != "300m" ]]; then
  echo "trial did not revert the limits: ${limits}" >&2
  exit 1
fi
if [[ -n "$(kubectl --context "${CTX}" -n kubectl-throttle get leases -o name)" ]]; then
  echo "trial left its Lease behind" >&2
  exit 1
fi

"${kt[@]}" cleanup --dry-run

if [[ "${KEEP:-1}" == "0" ]]; then
  kind delete cluster --name "${CLUSTER}"
fi
