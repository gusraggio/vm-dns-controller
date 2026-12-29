{{/*
Expand the name of the chart.
*/}}
{{- define "harvester-vm-dns-controller.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "harvester-vm-dns-controller.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "harvester-vm-dns-controller.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "harvester-vm-dns-controller.labels" -}}
helm.sh/chart: {{ include "harvester-vm-dns-controller.chart" . }}
{{ include "harvester-vm-dns-controller.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/component: controller
{{- end }}

{{/*
Selector labels
*/}}
{{- define "harvester-vm-dns-controller.selectorLabels" -}}
app.kubernetes.io/name: {{ include "harvester-vm-dns-controller.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "harvester-vm-dns-controller.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "harvester-vm-dns-controller.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Name of the ExternalDNS objects. It is also the app.kubernetes.io/name of its pod, so that the controller Service,
which selects the controller selectorLabels, does not select it.
*/}}
{{- define "harvester-vm-dns-controller.externalDNS.fullname" -}}
{{- printf "%s-external-dns" (include "harvester-vm-dns-controller.fullname" . | trunc 50 | trimSuffix "-") }}
{{- end }}

{{- define "harvester-vm-dns-controller.externalDNS.selectorLabels" -}}
app.kubernetes.io/name: {{ include "harvester-vm-dns-controller.externalDNS.fullname" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "harvester-vm-dns-controller.externalDNS.labels" -}}
helm.sh/chart: {{ include "harvester-vm-dns-controller.chart" . }}
{{ include "harvester-vm-dns-controller.externalDNS.selectorLabels" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/component: external-dns
{{- end }}

{{/*
ExternalDNS args, as a YAML list. extraArgs cannot carry a flag that the chart sets, or may set for the selected
provider: kingpin rejects a repeated flag ("cannot be repeated"), which would leave ExternalDNS crash looping while the
add-on reports Deployed. Nor can it widen what is read or published (--regex-domain-* override --domain-filter,
--crd-source-* change the objects read), add --events, left out so that a sync does not publish at once the short
address gap of a restarting VM, move the endpoint of the liveness probe (--metrics-address), exit after one sync
(--once), or load arguments from a file (@file), which would skip this check. --no-<flag> is the negation of a boolean
flag.
*/}}
{{- define "harvester-vm-dns-controller.externalDNS.args" -}}
{{- $e := .Values.externalDNS }}
{{- /* azure-dns is another name of azure, and azure-private-dns reads the same config file and zone name filter. */}}
{{- $family := ternary "azure" $e.provider (has $e.provider (list "azure-dns" "azure-private-dns")) }}
{{- $blocked := list "--source" "--label-filter" "--policy" "--registry" "--txt-owner-id" "--txt-prefix" "--txt-suffix"
  "--migrate-from-txt-owner" "--domain-filter" "--regex-domain-filter" "--regex-domain-exclusion" "--provider"
  "--interval" "--events" "--once" "--metrics-address" "--kube-api-qps" "--kube-api-burst" }}
{{- $byProvider := dict
  "rfc2136" (list "--rfc2136-host" "--rfc2136-port" "--rfc2136-zone" "--rfc2136-axfr" "--rfc2136-tsig-axfr"
    "--rfc2136-tsig-keyname" "--rfc2136-tsig-secret-alg" "--rfc2136-gss-tsig" "--rfc2136-kerberos-realm"
    "--rfc2136-kerberos-username" "--rfc2136-insecure")
  "pdns" (list "--pdns-server" "--pdns-server-id")
  "aws" (list "--aws-zone-type" "--aws-zone-match-parent")
  "cloudflare" (list "--zone-id-filter" "--cloudflare-proxied")
  "azure" (list "--azure-config-file" "--zone-name-filter")
  "google" (list "--google-project") }}
{{- $blocked = concat $blocked (get $byProvider $family | default list) }}
{{- range $e.extraArgs }}
{{- if hasPrefix "@" . }}
{{- fail (printf "externalDNS.extraArgs: %s: a file of arguments is not accepted" .) }}
{{- end }}
{{- $flag := regexReplaceAll "^--no-" (regexReplaceAll "(?s)=.*" . "") "--" }}
{{- if or (has $flag $blocked) (hasPrefix "--crd-source-" $flag) }}
{{- fail (printf "externalDNS.extraArgs: %s is set or blocked by the chart" .) }}
{{- end }}
{{- end }}
{{- /* A domain filter that does not contain zone would publish none of the records, without an error. */}}
{{- $zone := lower (trimSuffix "." (required "zone is required: set it to the DNS zone of the VM records, for example vms.dc1.example.com" .Values.zone)) }}
{{- $filter := lower (trimSuffix "." ($e.domainFilter | default $zone)) }}
{{- if not (or (eq $zone $filter) (hasSuffix (printf ".%s" $filter) $zone)) }}
{{- fail (printf "externalDNS.domainFilter %s must be zone %s or a parent of it" $e.domainFilter .Values.zone) }}
{{- end }}
{{- $args := list "--source=crd" "--label-filter=dns.harvesterhci.io/managed-by=vm-dns-controller" "--policy=sync"
  "--registry=txt"
  (printf "--txt-owner-id=%s" (required "externalDNS.txtOwnerId is required: a name unique to this ExternalDNS instance, for example harvester-dc1" $e.txtOwnerId))
  (printf "--domain-filter=%s" ($e.domainFilter | default .Values.zone))
  (printf "--provider=%s" (required "externalDNS.provider is required: rfc2136, pdns, aws, cloudflare, azure or google" $e.provider))
  (printf "--interval=%s" $e.interval) "--kube-api-qps=20" "--kube-api-burst=40" }}
{{- with $e.migrateFromTxtOwner }}
{{- $args = append $args (printf "--migrate-from-txt-owner=%s" .) }}
{{- end }}
{{- if eq $family "rfc2136" }}
{{- with $e.rfc2136 }}
{{- /* Without AXFR ExternalDNS cannot read the zone, and never updates or deletes a record. */}}
{{- $args = concat $args (list
  (printf "--rfc2136-host=%s" (required "externalDNS.rfc2136.host is required" .host))
  (printf "--rfc2136-port=%d" (int .port))
  (printf "--rfc2136-zone=%s" (.zone | default $.Values.zone))
  "--rfc2136-axfr") }}
{{- if eq .auth "tsig" }}
{{- $args = concat $args (list
  (printf "--rfc2136-tsig-keyname=%s" (required "externalDNS.rfc2136.tsigKeyName is required with auth tsig" .tsigKeyName))
  (printf "--rfc2136-tsig-secret-alg=%s" (required "externalDNS.rfc2136.tsigSecretAlg is required with auth tsig" .tsigSecretAlg))) }}
{{- else if eq .auth "gss-tsig" }}
{{- $args = concat $args (list "--rfc2136-gss-tsig"
  (printf "--rfc2136-kerberos-realm=%s" (required "externalDNS.rfc2136.kerberos.realm is required with auth gss-tsig" .kerberos.realm))
  (printf "--rfc2136-kerberos-username=%s" (required "externalDNS.rfc2136.kerberos.username is required with auth gss-tsig" .kerberos.username))) }}
{{- else if eq .auth "none" }}
{{- $args = append $args "--rfc2136-insecure" }}
{{- else }}
{{- fail (printf "externalDNS.rfc2136.auth must be tsig, gss-tsig or none, not %q" .auth) }}
{{- end }}
{{- end }}
{{- else if eq $family "pdns" }}
{{- $args = concat $args (list
  (printf "--pdns-server=%s" (required "externalDNS.pdns.server is required" $e.pdns.server))
  (printf "--pdns-server-id=%s" $e.pdns.serverID)) }}
{{- else if eq $family "aws" }}
{{- /* aws matches the domain filter against the hosted zone name: this lets a parent hosted zone match. */}}
{{- $args = append $args "--aws-zone-match-parent" }}
{{- with $e.aws.zoneType }}
{{- $args = append $args (printf "--aws-zone-type=%s" .) }}
{{- end }}
{{- else if eq $family "cloudflare" }}
{{- $args = append $args (printf "--zone-id-filter=%s" (required "externalDNS.cloudflare.zoneID is required" $e.cloudflare.zoneID)) }}
{{- if $e.cloudflare.proxied }}
{{- $args = append $args "--cloudflare-proxied" }}
{{- end }}
{{- else if eq $family "azure" }}
{{- $args = concat $args (list "--azure-config-file=/etc/external-dns/credentials/azure.json"
  (printf "--zone-name-filter=%s" ($e.azure.zoneName | default .Values.zone))) }}
{{- else if eq $family "google" }}
{{- $args = append $args (printf "--google-project=%s" (required "externalDNS.google.project is required" $e.google.project)) }}
{{- end }}
{{- toYaml (concat $args ($e.extraArgs | default list)) }}
{{- end }}
