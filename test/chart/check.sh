#!/bin/bash
# Checks the chart: lint, schema rejections, and the RBAC, token, security context and resources of the render.
# Needs helm, yq (mikefarah v4) and jq. It needs no cluster.
set -euo pipefail

cd "$(dirname "$0")/../.."
CHART=chart
ZONE=vms.dc1.example.com

helm lint "$CHART" --set zone="$ZONE" --strict
# The render as a JSON array of objects, for the checks below.
RENDER=$(mktemp)
trap 'rm -f "$RENDER"' EXIT
helm template harvester-vm-dns-controller "$CHART" --namespace harvester-system --set zone="$ZONE" \
  | yq ea -o json '[.]' > "$RENDER"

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
# check <description> <jq filter over the render>: the filter must be true.
check() {
  jq -e "$2" "$RENDER" > /dev/null || { echo "FAIL: $1" >&2; exit 1; }
  echo "ok: $1"
}

expect_fail "a missing zone"
expect_fail "a zone with an underscore" --set zone=bad_zone.example.com
expect_fail "a zone with an empty label" --set zone=a..example.com
expect_fail "a zone with a label that starts with a hyphen" --set zone=-a.example.com
expect_fail "a zone with a 64-character label" --set zone="$(printf 'a%.0s' $(seq 64)).com"
# 244 leaves room for the shortest record, a.b.<zone>, within 248 characters: the longest name whose
# ExternalDNS TXT registry record ("aaaa-" prefix) still fits in 253.
L63=$(printf 'a%.0s' $(seq 63))
expect_fail "a 245-character zone" --set zone="$L63.$L63.$L63.$(printf 'a%.0s' $(seq 53))"
expect_ok "a 244-character zone" --set zone="$L63.$L63.$L63.$(printf 'a%.0s' $(seq 52))"
expect_fail "a TTL of 0" --set zone="$ZONE" --set recordTTL=0
expect_fail "a negative TTL" --set zone="$ZONE" --set recordTTL=-1
expect_fail "a TTL above 2147483647" --set zone="$ZONE" --set recordTTL=2147483648
expect_fail "a non-integer TTL" --set zone="$ZONE" --set recordTTL=1.5
expect_ok "a zone with a trailing dot" --set zone="$ZONE."
expect_ok "the largest TTL" --set zone="$ZONE" --set recordTTL=2147483647

# CI grep of the design (section 12): the chart grants no write verb on the source APIs.
# A wildcard API group counts, because it includes them.
check "no write verbs on kubevirt.io, network.harvesterhci.io or kubeovn.io" \
  '[.[] | select(.kind == "ClusterRole" or .kind == "Role") | .rules[]
    | select(any(.apiGroups[]; . == "*" or . == "kubevirt.io" or . == "network.harvesterhci.io" or . == "kubeovn.io"))
    | select(any(.verbs[]; IN("create", "update", "patch", "delete", "deletecollection", "*")))] | length == 0'

# Leader election only reads and renews the Lease vm-dns-controller; the other Leases in kube-system
# belong to kube-scheduler, kube-controller-manager and others. A create request carries no name, so
# create needs a rule without resourceNames.
check "create on Leases, and get and update only on the vm-dns-controller Lease" \
  '[.[] | select(.kind == "ClusterRole" or .kind == "Role") | .rules[]
    | select(any(.resources[]; . == "leases" or . == "*")) | {resources, resourceNames, verbs: (.verbs | sort)}] | sort
    == [{resources: ["leases"], resourceNames: null, verbs: ["create"]},
        {resources: ["leases"], resourceNames: ["vm-dns-controller"], verbs: ["get", "update"]}]'

# A values file, as the add-on valuesContent is, parses numbers as float64: a large TTL must not render as 2.147483647e+09.
printf 'zone: %s\nrecordTTL: 2147483647\n' "$ZONE" | helm template x "$CHART" -f - | grep -- '--record-ttl=2147483647$' > /dev/null \
  || { echo "FAIL: recordTTL 2147483647 from a values file does not render as an integer" >&2; exit 1; }
echo "ok: recordTTL from a values file renders as an integer"

POD='.[] | select(.kind == "Deployment") | .spec.template.spec'
# Only this pod gets the API token, not every pod that uses the ServiceAccount.
check "the ServiceAccount does not auto-mount its token" \
  '.[] | select(.kind == "ServiceAccount") | .automountServiceAccountToken == false'
check "the pod mounts the API token" "$POD | .automountServiceAccountToken == true"
check "a read-only root filesystem" "$POD | .containers[0].securityContext.readOnlyRootFilesystem == true"
# A CPU limit would throttle bulk writes, which use 0.1 to 0.25 CPU at the client rate limit.
check "a memory limit and no CPU limit" "$POD | .containers[0].resources.limits | .memory != null and .cpu == null"
