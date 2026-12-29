#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Creates the e2e kind cluster and its local registry (localhost:5001), unless
# the cluster already exists. Used by run.sh, the e2e suite's CI job and by hand:
#   CLUSTER=kt test/e2e/cluster.sh
set -euo pipefail

readonly CLUSTER="${CLUSTER:-kt}"
readonly REGISTRY="localhost:5001"
here="$(cd "$(dirname "$0")" && pwd)"
readonly HERE="${here}"

for tool in kind docker; do
  if ! command -v "${tool}" >/dev/null; then
    echo "${tool} not found: install it first (kind: go install sigs.k8s.io/kind@latest)" >&2
    exit 1
  fi
done

if kind get clusters | grep -qx "${CLUSTER}"; then
  exit 0
fi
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
