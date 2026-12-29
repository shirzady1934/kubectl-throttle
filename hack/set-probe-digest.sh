#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Puts a released probe image digest into the plugin's default and adds it
# to the policy's allowed list, after the release-probe workflow printed it:
#   hack/set-probe-digest.sh sha256:<64 hex>
# Earlier digests stay allowed, so users still on the previous plugin keep
# working (docs/rbac.md); drop one by hand once nobody runs it. Commit the
# result; the plugin release then embeds this digest.
set -euo pipefail

if [[ $# -ne 1 || ! "$1" =~ ^sha256:[0-9a-f]{64}$ ]]; then
  echo "usage: $0 sha256:<64 hex>" >&2
  exit 2
fi
readonly repo="ghcr.io/shirzady1934/kubectl-throttle-probe"
readonly ref="${repo}@$1"
readonly placeholder="${repo}@sha256:0000000000000000000000000000000000000000000000000000000000000000"
cd "$(dirname "$0")/.."

allowed="$(sed -n -E 's/^  allowed: "(.*)"$/\1/p' deploy/install.yaml)"
keep=()
for r in ${allowed}; do
  [[ "${r}" == "${placeholder}" || "${r}" == "${ref}" ]] || keep+=("${r}")
done
keep+=("${ref}")

sed -i -E "s#^var DefaultImage = \".*\"\$#var DefaultImage = \"${ref}\"#" internal/jobspec/jobspec.go
sed -i -E "s#^  allowed: \".*\"\$#  allowed: \"${keep[*]}\"#" deploy/install.yaml

if ! grep -q -x -F "var DefaultImage = \"${ref}\"" internal/jobspec/jobspec.go; then
  echo "internal/jobspec/jobspec.go: DefaultImage was not set" >&2
  exit 1
fi
if ! grep -q -x -F "  allowed: \"${keep[*]}\"" deploy/install.yaml; then
  echo "deploy/install.yaml: the allowed list was not set" >&2
  exit 1
fi
echo "set ${ref}; allowed: ${keep[*]}"
