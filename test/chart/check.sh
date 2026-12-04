#!/bin/bash
# Checks the chart: lint, render, schema rejections, and no write verbs on the source APIs.
# Needs helm, kubectl and jq.
set -euo pipefail

cd "$(dirname "$0")/../.."
CHART=chart
ZONE=vms.dc1.example.com

helm lint "$CHART" --set zone="$ZONE" --strict
RENDER=$(mktemp)
trap 'rm -f "$RENDER"' EXIT
helm template harvester-vm-dns-controller "$CHART" --namespace harvester-system --set zone="$ZONE" > "$RENDER"
kubectl apply --dry-run=client -f "$RENDER"

# expect_fail <description> <helm --set arguments...>: the render must be rejected.
expect_fail() {
  local what=$1; shift
  if helm template x "$CHART" "$@" > /dev/null 2>&1; then
    echo "FAIL: accepted $what" >&2
    exit 1
  fi
  echo "ok: rejected $what"
}
expect_ok() {
  local what=$1; shift
  helm template x "$CHART" "$@" > /dev/null
  echo "ok: accepted $what"
}

expect_fail "a missing zone" 
expect_fail "a zone with an underscore" --set zone=bad_zone.example.com
expect_fail "a zone with an empty label" --set zone=a..example.com
expect_fail "a zone with a label that starts with a hyphen" --set zone=-a.example.com
expect_fail "a zone with a 64-character label" --set zone="$(printf 'a%.0s' $(seq 64)).com"
expect_fail "a TTL of 0" --set zone="$ZONE" --set recordTTL=0
expect_fail "a negative TTL" --set zone="$ZONE" --set recordTTL=-1
expect_fail "a TTL above 2147483647" --set zone="$ZONE" --set recordTTL=2147483648
expect_fail "a non-integer TTL" --set zone="$ZONE" --set recordTTL=1.5
expect_ok "a zone with a trailing dot" --set zone="$ZONE."
expect_ok "the largest TTL" --set zone="$ZONE" --set recordTTL=2147483647

# CI grep of the design (section 12): the chart grants no write verb on the source APIs.
# A wildcard API group counts, because it includes them.
helm template x "$CHART" --namespace harvester-system --set zone="$ZONE" \
  | kubectl apply --dry-run=client -o json -f - \
  | jq -e '[.items[] | select(.kind == "ClusterRole" or .kind == "Role") | .rules[]
      | select(any(.apiGroups[]; . == "*" or . == "kubevirt.io" or . == "network.harvesterhci.io" or . == "kubeovn.io"))
      | select(any(.verbs[]; IN("create", "update", "patch", "delete", "deletecollection", "*")))] | length == 0' > /dev/null \
  || { echo "FAIL: the chart grants a write verb on kubevirt.io, network.harvesterhci.io or kubeovn.io" >&2; exit 1; }
echo "ok: no write verbs on kubevirt.io, network.harvesterhci.io or kubeovn.io"
