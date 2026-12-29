#!/bin/bash
# Checks the chart: lint, schema and template rejections, and the RBAC, token, security context, resources and
# ExternalDNS flags of the render.
# Needs helm (3 or 4), yq (mikefarah v4) and jq. It needs no cluster.
set -euo pipefail

cd "$(dirname "$0")/../.."
CHART=chart
ZONE=vms.dc1.example.com
# Every case sets externalDNS.enabled, so that none depends on its default. BYO renders the controller alone;
# EDNS is a valid install with ExternalDNS (rfc2136 with TSIG), the base of the ExternalDNS cases.
BYO=(--set zone="$ZONE" --set externalDNS.enabled=false)
EDNS=(--set zone="$ZONE" --set externalDNS.enabled=true --set externalDNS.provider=rfc2136
  --set externalDNS.txtOwnerId=harvester-test --set externalDNS.rfc2136.host=192.0.2.53
  --set externalDNS.rfc2136.tsigKeyName=externaldns-key)
CONTROLLER=harvester-vm-dns-controller
EXTERNAL_DNS=harvester-vm-dns-controller-external-dns

helm lint "$CHART" "${BYO[@]}" --strict
helm lint "$CHART" "${EDNS[@]}" --strict

# render <helm arguments...>: the render as a JSON array of objects, for the checks below.
RENDER=$(mktemp)
trap 'rm -f "$RENDER"' EXIT
render() {
  helm template "$CONTROLLER" "$CHART" --namespace harvester-system "$@" | yq ea -o json '[.]' > "$RENDER"
}

# expect_fail <description> <expected error, an extended regex> <helm arguments...>: the render must be rejected,
# with that error and not another one.
expect_fail() {
  local what=$1 want=$2 out; shift 2
  if out=$(helm template x "$CHART" "$@" 2>&1); then
    echo "FAIL: accepted $what" >&2
    exit 1
  fi
  grep -qE -- "$want" <<< "$out" || { printf 'FAIL: rejected %s without "%s":\n%s\n' "$what" "$want" "$out" >&2; exit 1; }
  echo "ok: rejected $what"
}
expect_ok() {
  local what=$1; shift
  helm template x "$CHART" "$@" > /dev/null
  echo "ok: accepted $what"
}
# check <description> <jq filter over the render>: the filter must be true. has_all(list) is true when the input
# array has every element of list (jq contains matches substrings).
check() {
  jq -e "def has_all(\$w): (\$w - .) == []; $2" "$RENDER" > /dev/null || { echo "FAIL: $1" >&2; exit 1; }
  echo "ok: $1"
}

expect_fail "a missing zone" "zone is required" --set externalDNS.enabled=false
expect_fail "a zone with an underscore" "at '/zone'" "${BYO[@]}" --set zone=bad_zone.example.com
expect_fail "a zone with an empty label" "at '/zone'" "${BYO[@]}" --set zone=a..example.com
expect_fail "a zone with a label that starts with a hyphen" "at '/zone'" "${BYO[@]}" --set zone=-a.example.com
expect_fail "a zone with a 64-character label" "at '/zone'" "${BYO[@]}" --set zone="$(printf 'a%.0s' $(seq 64)).com"
# 244 leaves room for the shortest record, a.b.<zone>, within 248 characters: the longest name whose
# ExternalDNS TXT registry record ("aaaa-" prefix) still fits in 253.
L63=$(printf 'a%.0s' $(seq 63))
expect_fail "a 245-character zone" "at '/zone'.*maxLength" "${BYO[@]}" --set zone="$L63.$L63.$L63.$(printf 'a%.0s' $(seq 53))"
expect_ok "a 244-character zone" "${BYO[@]}" --set zone="$L63.$L63.$L63.$(printf 'a%.0s' $(seq 52))"
expect_fail "a TTL of 0" "at '/recordTTL'" "${BYO[@]}" --set recordTTL=0
expect_fail "a negative TTL" "at '/recordTTL'" "${BYO[@]}" --set recordTTL=-1
expect_fail "a TTL above 2147483647" "at '/recordTTL'" "${BYO[@]}" --set recordTTL=2147483648
expect_fail "a non-integer TTL" "at '/recordTTL'" "${BYO[@]}" --set recordTTL=1.5
expect_ok "a zone with a trailing dot" "${BYO[@]}" --set zone="$ZONE."
expect_ok "the largest TTL" "${BYO[@]}" --set recordTTL=2147483647

# The schema checks the ExternalDNS values only when it is enabled.
expect_ok "an empty provider and owner with ExternalDNS disabled" "${BYO[@]}"
expect_fail "ExternalDNS without a provider" "at '/externalDNS/provider'.*minLength" "${EDNS[@]}" --set externalDNS.provider=
expect_fail "an unknown provider" "at '/externalDNS/provider'" "${EDNS[@]}" --set externalDNS.provider=route53
expect_fail "the webhook provider, which needs a sidecar" "at '/externalDNS/provider'" "${EDNS[@]}" --set externalDNS.provider=webhook
# Their tutorials use --registry=noop and --registry=aws-sd: with txt, no owner record is written and nothing is updated.
for p in pihole aws-sd; do
  expect_fail "the $p provider, which cannot keep TXT ownership records" "at '/externalDNS/provider'" "${EDNS[@]}" --set externalDNS.provider=$p
done
expect_fail "ExternalDNS without an owner" "at '/externalDNS/txtOwnerId'.*minLength" "${EDNS[@]}" --set externalDNS.txtOwnerId=
expect_fail "an owner with uppercase letters and an underscore" "at '/externalDNS/txtOwnerId'" "${EDNS[@]}" --set externalDNS.txtOwnerId=Harvester_Prod
expect_fail "a 64-character owner" "at '/externalDNS/txtOwnerId'" "${EDNS[@]}" --set externalDNS.txtOwnerId="$(printf 'a%.0s' $(seq 64))"
expect_fail "an interval that is not a duration" "at '/externalDNS/interval'" "${EDNS[@]}" --set externalDNS.interval=1min
expect_fail "a zero interval, a sync every second" "at '/externalDNS/interval'" "${EDNS[@]}" --set externalDNS.interval=0m0s
expect_fail "rfc2136 without a host" "at '/externalDNS/rfc2136/host'" "${EDNS[@]}" --set externalDNS.rfc2136.host=
expect_fail "rfc2136 with port 0" "at '/externalDNS/rfc2136/port'" "${EDNS[@]}" --set externalDNS.rfc2136.port=0
expect_fail "an unknown rfc2136 auth" "at '/externalDNS/rfc2136/auth'" "${EDNS[@]}" --set externalDNS.rfc2136.auth=hmac
expect_fail "TSIG without a key name" "at '/externalDNS/rfc2136/tsigKeyName'" "${EDNS[@]}" --set externalDNS.rfc2136.tsigKeyName=
expect_fail "a TSIG algorithm that ExternalDNS lacks" "at '/externalDNS/rfc2136/tsigSecretAlg'" "${EDNS[@]}" --set externalDNS.rfc2136.tsigSecretAlg=hmac-md5
GSS=("${EDNS[@]}" --set externalDNS.rfc2136.auth=gss-tsig --set externalDNS.rfc2136.host=dc01.corp.example.com)
expect_fail "GSS-TSIG without a realm" "at '/externalDNS/rfc2136/kerberos/realm'" "${GSS[@]}" --set externalDNS.rfc2136.kerberos.username=svc-dns
expect_fail "GSS-TSIG without a username" "at '/externalDNS/rfc2136/kerberos/username'" "${GSS[@]}" --set externalDNS.rfc2136.kerberos.realm=CORP.EXAMPLE.COM
# Active Directory answers in the uppercase realm, and gokrb5 rejects a reply in a realm other than the one requested.
# The realm and the host are also written into krb5.conf.
expect_fail "a lowercase Kerberos realm" "at '/externalDNS/rfc2136/kerberos/realm'" "${GSS[@]}" \
  --set externalDNS.rfc2136.kerberos.realm=corp.example.com --set externalDNS.rfc2136.kerberos.username=svc-dns
expect_fail "a Kerberos realm with a newline" "at '/externalDNS/rfc2136/kerberos/realm'" "${GSS[@]}" \
  --set-json 'externalDNS.rfc2136.kerberos.realm="CORP.EXAMPLE.COM\n[x]"' --set externalDNS.rfc2136.kerberos.username=svc-dns
# With GSS-TSIG the host is the Kerberos SPN of the domain controller.
expect_fail "GSS-TSIG with an IP host" "at '/externalDNS/rfc2136/host'" "${GSS[@]}" --set externalDNS.rfc2136.host=192.0.2.53 \
  --set externalDNS.rfc2136.kerberos.realm=CORP.EXAMPLE.COM --set externalDNS.rfc2136.kerberos.username=svc-dns
expect_fail "pdns without a server" "at '/externalDNS/pdns/server'" "${EDNS[@]}" --set externalDNS.provider=pdns
expect_fail "cloudflare without a zone ID" "at '/externalDNS/cloudflare/zoneID'" "${EDNS[@]}" --set externalDNS.provider=cloudflare
expect_fail "google without a project" "at '/externalDNS/google/project'" "${EDNS[@]}" --set externalDNS.provider=google
expect_fail "an unknown AWS zone type" "at '/externalDNS/aws/zoneType'" "${EDNS[@]}" --set externalDNS.provider=aws --set externalDNS.aws.zoneType=shared
expect_fail "a domain filter that is not a domain" "at '/externalDNS/domainFilter'" "${EDNS[@]}" --set externalDNS.domainFilter='*.example.com'
# The template repeats the required checks, for a render without the schema.
expect_fail "an empty Secret name" "externalDNS.credentials.secretName is required" "${EDNS[@]}" --set externalDNS.credentials.secretName=
expect_fail "no owner without the schema" "externalDNS.txtOwnerId is required" "${EDNS[@]}" --set externalDNS.txtOwnerId= --skip-schema-validation
expect_fail "cloudflare without a zone ID or the schema" "externalDNS.cloudflare.zoneID is required" "${EDNS[@]}" \
  --set externalDNS.provider=cloudflare --skip-schema-validation
expect_fail "an unknown rfc2136 auth without the schema, not unsigned updates" "externalDNS.rfc2136.auth must be tsig, gss-tsig or none" \
  "${EDNS[@]}" --set externalDNS.rfc2136.auth=gss_tsig --skip-schema-validation
expect_fail "an empty TSIG algorithm without the schema" "externalDNS.rfc2136.tsigSecretAlg is required" \
  "${EDNS[@]}" --set externalDNS.rfc2136.tsigSecretAlg= --skip-schema-validation
# ExternalDNS would publish nothing outside the domain filter, without an error.
expect_fail "a domain filter that does not contain zone" "externalDNS.domainFilter example.org must be zone" \
  "${EDNS[@]}" --set externalDNS.domainFilter=example.org
expect_fail "a domain filter below zone" "externalDNS.domainFilter prod.$ZONE must be zone" \
  "${EDNS[@]}" --set externalDNS.domainFilter=prod.$ZONE
expect_ok "a domain filter equal to zone, with another case and a trailing dot" "${EDNS[@]}" --set zone="$ZONE." \
  --set externalDNS.domainFilter=VMS.DC1.Example.com.

# extraArgs cannot repeat a flag that the template sets for the provider (kingpin rejects it at start), nor widen what
# is read or published, move the liveness endpoint or exit after one sync.
for arg in --interval=5m --rfc2136-port=5353 --no-rfc2136-axfr --rfc2136-insecure --policy=upsert-only --source=service \
  --domain-filter=example.com --txt-prefix=x- --events --regex-domain-filter=example --regex-domain-exclusion=x \
  --crd-source-kind=Other --crd-source-apiversion=v1 --metrics-address=:8080 --once; do
  expect_fail "extraArgs $arg" "externalDNS.extraArgs: $arg is set or blocked by the chart" \
    "${EDNS[@]}" --set-json "externalDNS.extraArgs=[\"--log-level=debug\",\"$arg\"]"
done
# kingpin reads the arguments of @file from the file, which would skip the check.
expect_fail "extraArgs @file" "externalDNS.extraArgs: @/etc/external-dns/credentials/args: a file of arguments" \
  "${EDNS[@]}" --set-json 'externalDNS.extraArgs=["@/etc/external-dns/credentials/args"]'
# Only the flags of the selected provider are blocked: aws can pin a hosted zone, cloudflare sets the zone ID itself.
expect_ok "extraArgs --zone-id-filter with aws" "${EDNS[@]}" --set externalDNS.provider=aws \
  --set-json 'externalDNS.extraArgs=["--zone-id-filter=Z0123456789"]'
expect_fail "extraArgs --zone-id-filter with cloudflare" "externalDNS.extraArgs: --zone-id-filter=x is set or blocked" \
  "${EDNS[@]}" --set externalDNS.provider=cloudflare --set externalDNS.cloudflare.zoneID=0123abcd \
  --set-json 'externalDNS.extraArgs=["--zone-id-filter=x"]'
expect_fail "extraArgs --azure-config-file with azure-private-dns" "externalDNS.extraArgs: --azure-config-file=/x is set or blocked" \
  "${EDNS[@]}" --set externalDNS.provider=azure-private-dns --set-json 'externalDNS.extraArgs=["--azure-config-file=/x"]'

# The CRD is installed in both modes from crds/, which is the envtest copy except for the controller-gen annotation.
diff <(grep -v 'controller-gen.kubebuilder.io/version:' "$CHART/crds/dnsendpoints.externaldns.k8s.io.yaml") \
  <(grep -v 'controller-gen.kubebuilder.io/version:' test/envtest/crds/dnsendpoints.externaldns.k8s.io.yaml) \
  || { echo "FAIL: chart/crds and test/envtest/crds differ in the DNSEndpoint CRD" >&2; exit 1; }
echo "ok: the chart DNSEndpoint CRD is the envtest one"
helm show crds "$CHART" | grep '^  name: dnsendpoints.externaldns.k8s.io$' > /dev/null \
  || { echo "FAIL: the chart does not ship the DNSEndpoint CRD" >&2; exit 1; }
echo "ok: the chart ships the DNSEndpoint CRD"

# A values file, as the add-on valuesContent is, parses numbers as float64: a large TTL must not render as 2.147483647e+09.
printf 'zone: %s\nrecordTTL: 2147483647\n' "$ZONE" | helm template x "$CHART" -f - | grep -- '--record-ttl=2147483647$' > /dev/null \
  || { echo "FAIL: recordTTL 2147483647 from a values file does not render as an integer" >&2; exit 1; }
echo "ok: recordTTL from a values file renders as an integer"
printf 'externalDNS:\n  credentials:\n    revision: 20261229\n' | helm template x "$CHART" "${EDNS[@]}" -f - \
  | grep -- 'credentials-revision: "20261229"$' > /dev/null \
  || { echo "FAIL: credentials.revision 20261229 from a values file does not render as an integer" >&2; exit 1; }
echo "ok: credentials.revision from a values file renders as an integer"

# The default is BYO: nothing of ExternalDNS is rendered.
render --set zone="$ZONE"
check "no ExternalDNS object by default" "[.[] | select(.metadata.name | startswith(\"$EXTERNAL_DNS\"))] | length == 0"

render "${EDNS[@]}"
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

for name in "$CONTROLLER" "$EXTERNAL_DNS"; do
  POD=".[] | select(.kind == \"Deployment\" and .metadata.name == \"$name\") | .spec.template.spec"
  # Only this pod gets the API token, not every pod that uses the ServiceAccount.
  check "$name: the ServiceAccount does not auto-mount its token" \
    ".[] | select(.kind == \"ServiceAccount\" and .metadata.name == \"$name\") | .automountServiceAccountToken == false"
  check "$name: the pod mounts the API token" "$POD | .automountServiceAccountToken == true"
  check "$name: a read-only root filesystem" "$POD | .containers[0].securityContext.readOnlyRootFilesystem == true"
  # A CPU limit would throttle bulk writes, which use 0.1 to 0.25 CPU at the client rate limit.
  check "$name: a memory limit and no CPU limit" "$POD | .containers[0].resources.limits | .memory != null and .cpu == null"
done

POD=".[] | select(.kind == \"Deployment\" and .metadata.name == \"$EXTERNAL_DNS\") | .spec.template.spec"
ARGS="$POD | .containers[0].args"
check "the controller Service does not select the ExternalDNS pod" \
  "(.[] | select(.kind == \"Service\") | .spec.selector) as \$s
    | .[] | select(.kind == \"Deployment\" and .metadata.name == \"$EXTERNAL_DNS\") | .spec.template.metadata.labels
    | . as \$l | [\$s | to_entries[] | \$l[.key] == .value] | all | not"
check "ExternalDNS: one replica, recreated rather than rolled" \
  ".[] | select(.kind == \"Deployment\" and .metadata.name == \"$EXTERNAL_DNS\") | .spec.replicas == 1 and .spec.strategy.type == \"Recreate\""
check "ExternalDNS: the fixed flags, the owner and a domain filter equal to zone" \
  "$ARGS | has_all([\"--source=crd\", \"--label-filter=dns.harvesterhci.io/managed-by=vm-dns-controller\",
    \"--policy=sync\", \"--registry=txt\", \"--txt-owner-id=harvester-test\", \"--domain-filter=$ZONE\",
    \"--provider=rfc2136\", \"--interval=1m\"])"
check "ExternalDNS: each fixed flag once" "$ARGS | map(sub(\"=.*\"; \"\")) | length == (unique | length)"
check "ExternalDNS: no TXT prefix or suffix, no --events, no migration" \
  "[${ARGS}[] | select(test(\"^--(txt-prefix|txt-suffix|events|migrate-from-txt-owner)\"))] | length == 0"
check "ExternalDNS rfc2136: AXFR, the zone, and TSIG with its algorithm" \
  "$ARGS | has_all([\"--rfc2136-host=192.0.2.53\", \"--rfc2136-port=53\", \"--rfc2136-zone=$ZONE\", \"--rfc2136-axfr\",
    \"--rfc2136-tsig-keyname=externaldns-key\", \"--rfc2136-tsig-secret-alg=hmac-sha256\"])"
check "ExternalDNS: the credentials revision is a pod annotation" \
  ".[] | select(.kind == \"Deployment\" and .metadata.name == \"$EXTERNAL_DNS\")
    | .spec.template.metadata.annotations[\"dns.harvesterhci.io/credentials-revision\"] == \"\""
check "ExternalDNS: the Secret loaded as variables and mounted read-only, together" \
  "$POD | .containers[0].envFrom == [{secretRef: {name: \"harvester-vm-dns-controller-credentials\"}}]
    and .volumes == [{name: \"credentials\", secret: {secretName: \"harvester-vm-dns-controller-credentials\"}}]
    and .containers[0].volumeMounts == [{name: \"credentials\", mountPath: \"/etc/external-dns/credentials\", readOnly: true}]"
check "ExternalDNS: no krb5 ConfigMap with TSIG" '[.[] | select(.kind == "ConfigMap")] | length == 0'
# The upstream chart rules with only the crd source: nothing on Secrets, pods, services or nodes.
check "ExternalDNS: a ClusterRole with only the 2 DNSEndpoint rules" \
  ".[] | select(.kind == \"ClusterRole\" and .metadata.name == \"$EXTERNAL_DNS\") | .rules
    == [{apiGroups: [\"externaldns.k8s.io\"], resources: [\"dnsendpoints\"], verbs: [\"get\", \"list\", \"watch\"]},
        {apiGroups: [\"externaldns.k8s.io\"], resources: [\"dnsendpoints/status\"], verbs: [\"update\"]}]"
check "ExternalDNS: the ClusterRoleBinding to its own ServiceAccount" \
  ".[] | select(.kind == \"ClusterRoleBinding\" and .metadata.name == \"$EXTERNAL_DNS\")
    | .roleRef.name == \"$EXTERNAL_DNS\" and .subjects == [{kind: \"ServiceAccount\", name: \"$EXTERNAL_DNS\", namespace: \"harvester-system\"}]"

render "${EDNS[@]}" --set externalDNS.credentials.revision=42 --set externalDNS.migrateFromTxtOwner=old-owner \
  --set externalDNS.rfc2136.zone=example.com --set-json 'externalDNS.extraArgs=["--rfc2136-min-ttl=60s"]'
check "ExternalDNS: a new credentials revision changes the pod annotation" \
  ".[] | select(.kind == \"Deployment\" and .metadata.name == \"$EXTERNAL_DNS\")
    | .spec.template.metadata.annotations[\"dns.harvesterhci.io/credentials-revision\"] == \"42\""
check "ExternalDNS: migrateFromTxtOwner, a parent rfc2136 zone and extraArgs" \
  "$ARGS | has_all([\"--migrate-from-txt-owner=old-owner\", \"--rfc2136-zone=example.com\", \"--domain-filter=$ZONE\"])
    and .[-1] == \"--rfc2136-min-ttl=60s\""

render "${EDNS[@]}" --set externalDNS.rfc2136.host=dc01.corp.example.com --set externalDNS.rfc2136.auth=gss-tsig \
  --set externalDNS.rfc2136.kerberos.realm=CORP.EXAMPLE.COM --set externalDNS.rfc2136.kerberos.username=svc-dns
check "ExternalDNS GSS-TSIG: the Kerberos flags and no TSIG key" \
  "$ARGS | has_all([\"--rfc2136-gss-tsig\", \"--rfc2136-kerberos-realm=CORP.EXAMPLE.COM\",
    \"--rfc2136-kerberos-username=svc-dns\", \"--rfc2136-axfr\"]) and (map(select(startswith(\"--rfc2136-tsig\"))) | length == 0)"
check "ExternalDNS GSS-TSIG: krb5.conf with the realm and the host as KDC, mounted at /etc/krb5.conf" \
  "(.[] | select(.kind == \"ConfigMap\" and .metadata.name == \"$EXTERNAL_DNS-krb5\") | .data[\"krb5.conf\"]
    | test(\"default_realm = CORP.EXAMPLE.COM\") and test(\"kdc = dc01.corp.example.com\"))
    and ($POD | (.volumes | any(.configMap.name == \"$EXTERNAL_DNS-krb5\"))
      and (.containers[0].volumeMounts | any(.mountPath == \"/etc/krb5.conf\" and .subPath == \"krb5.conf\"))
      and .containers[0].envFrom != null)"

render "${EDNS[@]}" --set externalDNS.rfc2136.auth=none --set externalDNS.rfc2136.tsigKeyName=
check "ExternalDNS rfc2136 without auth: --rfc2136-insecure, and neither the Secret variables nor its volume" \
  "($ARGS | index(\"--rfc2136-insecure\") != null)
    and ($POD | .containers[0].envFrom == null and .volumes == null and .containers[0].volumeMounts == null)"

render "${EDNS[@]}" --set externalDNS.provider=pdns --set externalDNS.pdns.server=https://pdns.example.com:8081 \
  --set externalDNS.domainFilter=example.com
check "ExternalDNS pdns: the server, the server ID and the domainFilter override" \
  "$ARGS | has_all([\"--pdns-server=https://pdns.example.com:8081\", \"--pdns-server-id=localhost\",
    \"--domain-filter=example.com\"]) and (map(select(startswith(\"--rfc2136\"))) | length == 0)"

render "${EDNS[@]}" --set externalDNS.provider=aws
check "ExternalDNS aws: always --aws-zone-match-parent, no zone type, the region" \
  "($ARGS | index(\"--aws-zone-match-parent\") != null and (map(select(startswith(\"--aws-zone-type\"))) | length == 0))
    and ($POD | .containers[0].env == [{name: \"AWS_DEFAULT_REGION\", value: \"us-east-1\"}])"
render "${EDNS[@]}" --set externalDNS.provider=aws --set externalDNS.aws.zoneType=public
check "ExternalDNS aws: the zone type" "$ARGS | index(\"--aws-zone-type=public\") != null"

render "${EDNS[@]}" --set externalDNS.provider=cloudflare --set externalDNS.cloudflare.zoneID=0123abcd \
  --set externalDNS.cloudflare.proxied=true
check "ExternalDNS cloudflare: the zone ID filter and the proxy" \
  "$ARGS | has_all([\"--zone-id-filter=0123abcd\", \"--cloudflare-proxied\"])"

render "${EDNS[@]}" --set externalDNS.provider=azure
check "ExternalDNS azure: the config file from the Secret, and zone as the zone name filter" \
  "$ARGS | has_all([\"--azure-config-file=/etc/external-dns/credentials/azure.json\", \"--zone-name-filter=$ZONE\"])"
render "${EDNS[@]}" --set externalDNS.provider=azure --set externalDNS.azure.zoneName=example.com
check "ExternalDNS azure: a parent zone name" \
  "$ARGS | has_all([\"--zone-name-filter=example.com\", \"--domain-filter=$ZONE\"])"
# azure-dns is another name of azure, and azure-private-dns reads the same config file and zone name filter.
for p in azure-dns azure-private-dns; do
  render "${EDNS[@]}" --set externalDNS.provider=$p
  check "ExternalDNS $p: the azure config file and zone name filter" \
    "$ARGS | has_all([\"--provider=$p\", \"--azure-config-file=/etc/external-dns/credentials/azure.json\",
      \"--zone-name-filter=$ZONE\"])"
done

render "${EDNS[@]}" --set externalDNS.provider=google --set externalDNS.google.project=my-project \
  --set externalDNS.domainFilter=example.com
check "ExternalDNS google: the project, the credentials file and the domainFilter override" \
  "($ARGS | has_all([\"--google-project=my-project\", \"--domain-filter=example.com\"]))
    and ($POD | .containers[0].env == [{name: \"GOOGLE_APPLICATION_CREDENTIALS\", value: \"/etc/external-dns/credentials/credentials.json\"}])"

render "${EDNS[@]}" --set externalDNS.provider=ovh --set-json 'externalDNS.extraArgs=["--ovh-endpoint=ovh-eu"]'
check "ExternalDNS with another in-tree provider: its flags only from extraArgs" \
  "$ARGS | (index(\"--provider=ovh\") != null) and .[-1] == \"--ovh-endpoint=ovh-eu\"
    and (map(select(test(\"^--(rfc2136|pdns|aws|zone-|cloudflare|azure|google)\"))) | length == 0)"

render "${EDNS[@]}" --set-json 'externalDNS.dnsConfig={"options":[{"name":"ndots","value":"1"}]}' \
  --set externalDNS.imagePullSecrets[0].name=mirror --set externalDNS.image.repository=mirror.example.com/external-dns
check "ExternalDNS: dnsConfig, imagePullSecrets and the image repository" \
  "$POD | .dnsConfig.options == [{name: \"ndots\", value: \"1\"}] and .imagePullSecrets == [{name: \"mirror\"}]
    and .containers[0].image == \"mirror.example.com/external-dns:v0.24.0\""
