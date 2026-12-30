# vm-dns-controller

The VM DNS controller publishes a DNS name for each opted-in virtual machine on [Harvester](https://github.com/harvester/harvester). It writes an A record (and an AAAA record when Kube-OVN gives the VM an IPv6 address) as an [ExternalDNS](https://github.com/kubernetes-sigs/external-dns) `DNSEndpoint`. ExternalDNS sends the records to your DNS provider. The add-on can install a dedicated ExternalDNS instance for you, or you can bring your own.

The controller does not run a DNS server and never talks to one. It runs as the `harvester-vm-dns-controller` add-on, packaged as a Helm chart in `chart/`.

<p align="center"><img src="docs/images/overview.svg" alt="Label a VM and its name shows up in your DNS: the record is updated when the IP changes and removed when the VM loses its IP, is deleted or loses the label." width="900"></p>

- [Status](#status)
- [How it works](#how-it-works)
- [IP sources and limits](#ip-sources-and-limits)
- [Install and configure](#install-and-configure)
- [ExternalDNS configuration](#externaldns-configuration)
- [Security and RBAC](#security-and-rbac)
- [Disable, uninstall and clean up](#disable-uninstall-and-clean-up)
- [Support bundle](#support-bundle)
- [Events, metrics and alerts](#events-metrics-and-alerts)
- [Develop](#develop)

## Status

`main` is the development of v0.2.0, whose chart can install a dedicated ExternalDNS. v0.1.x (tags `v0.1.0` and `v0.1.1`, branch `release-0.1`) is the controller alone, and gets only fixes. To move from 0.1.x, see [Upgrading from 0.1.x](#upgrading-from-01x).

The add-on is `experimental` and disabled by default. CI runs unit tests, envtest tests against a real kube-apiserver, and checks of the chart (with Helm 3 and Helm 4) and the alert rules. What is missing is automated testing on a real Harvester cluster: moving to `preview` requires end-to-end tests on a Harvester cluster and a scale test with 1,000 and 10,000 running VMs.

The behavior on a real cluster was checked by hand, once, on a Harvester v1.10.0-rc4 test cluster with an earlier commit. A later smoke test there rechecked only the pod security settings, the memory limit, the Lease rule, the name length limits and the network join (see [docs/design.md](docs/design.md) §12). No automated test runs the controller under the chart RBAC, and CI has no cluster test suite.

The add-on with its bundled ExternalDNS was checked by hand with the rfc2136 provider and TSIG against BIND, and with PowerDNS (`pdns`). On Harvester v1.10.0, with BIND: the install, the records, a failed install, disable and enable, and reusing an owner. On k3s: BIND, PowerDNS (create, update and delete), the CRD with Helm 3 and Helm 4, a missing Secret and deleting the CRD. Untested: Active Directory (GSS-TSIG), rfc2136 without authentication and the cloud providers (`aws`, `cloudflare`, `azure`, `google`).

CI publishes the controller image `ghcr.io/gusraggio/harvester-vm-dns-controller`. From each `v*` tag it also publishes the chart to the Helm repository `https://gusraggio.github.io/vm-dns-controller` (see [Install and configure](#install-and-configure)). No tag has published the chart yet: the first is `v0.2.0`.

With the bundled ExternalDNS the add-on runs two pods from two images: the controller and ExternalDNS (`registry.k8s.io/external-dns/external-dns:v0.24.0`). The ExternalDNS pod requests 10m CPU and 48Mi of memory and is limited to 256Mi. Those are starting values, not measured yet.

The chart requests 64Mi of memory for the controller and limits it to 768Mi, with no CPU limit. The controller caches every VM and VM instance in the cluster, opted in or not, and also the network configs, the Kube-OVN IPs and every `DNSEndpoint`. On the test cluster, peak memory (RSS) with halted VMs was 87 MiB at 1,000 VMs and 266 MiB at 10,000. A running VM adds a VM instance about the size of the VM. That cost is estimated, not measured: about 50 KiB per running VM, or 500 to 600 MiB at 10,000.

The 64Mi request is sized for small clusters. At idle with 5 VMs the container uses about 30 MiB, and after a restart with 1,000 halted VMs its cgroup memory peaked at 49 MiB (RSS is higher because it also counts the binary's file pages). With more than about 1,000 VMs, or with many running VMs, raise `resources.requests.memory`. If the pod uses more than its request and the node runs short of memory, the kubelet can evict it before pods that stay within their requests. The DNS records stay published while the pod is down, but they are not updated.

Load balancers are out of scope. Name a VM-type load balancer with a `Service` and ExternalDNS `--source=service`. A guest cluster names its own load balancers with its own ExternalDNS.

## How it works

1. Label the VM with `dns.harvesterhci.io/register: "true"`. The label goes on the VM itself (`metadata.labels`). In the Harvester UI, use the **Labels** tab of the VM, not **Instance Labels**, which only labels the VM template.
2. The controller names it `<vm-name>.<namespace>.<zone>`. There is one zone per cluster, set at install time, and no per-VM override.
3. It writes a `DNSEndpoint` named `vm-<vm-name>` in the VM's namespace, with an owner reference to the VM and the label `dns.harvesterhci.io/managed-by: vm-dns-controller`:

```yaml
apiVersion: externaldns.k8s.io/v1alpha1
kind: DNSEndpoint
metadata:
  name: vm-web01
  namespace: prod
  labels:
    dns.harvesterhci.io/managed-by: vm-dns-controller
  ownerReferences:
  - apiVersion: kubevirt.io/v1
    kind: VirtualMachine
    name: web01
    controller: true
    uid: <UID of the VM>
spec:
  endpoints:
  - {dnsName: web01.prod.vms.dc1.example.com, recordType: A,    recordTTL: 300, targets: [10.20.0.15, 10.30.0.7]}
  - {dnsName: web01.prod.vms.dc1.example.com, recordType: AAAA, recordTTL: 300, targets: ["fd00:20::15"]}
```

4. ExternalDNS publishes it: the instance that the add-on installs with `externalDNS.enabled`, or your own.

The VM name must be a DNS-1123 label of at most 58 characters and the full name must not exceed 248 characters, because the ExternalDNS TXT registry names the ownership record `<type>-<name>` (`aaaa-` at most), and a record whose TXT name does not fit is never updated or deleted. A name that ExternalDNS would rewrite before comparing it (an `xn--` label that is not valid IDNA, such as `xn--h09b`) is also rejected. Otherwise the controller does not publish the VM and emits a `DNSNameInvalid` warning on it. The controller only writes `DNSEndpoint` objects, Events and its leader-election `Lease`. It never writes to KubeVirt, `VirtualMachineNetworkConfig` or Kube-OVN objects, and it adds no finalizers.

### Record lifecycle

A VM has a record while it has an IP from some source.

| VM state | Source with an IP | Record |
|---|---|---|
| Not opted in, or opted out | Any | None. It is deleted if the controller wrote it |
| Opted in, running | Managed DHCP network config, Kube-OVN IP, VMI IPv4 or static-ip annotation | A (and AAAA from Kube-OVN) with the union of the addresses of its NICs |
| Opted in, stopped | Managed DHCP network config, Kube-OVN IP (with `enableKeepVMIP`) or static-ip annotation | Kept, because the source still has the IP |
| Opted in, stopped | VMI only | None |
| Opted in, restarting, VMI is the only source | None until the guest agent reports | Deleted and recreated. With ExternalDNS `--policy=sync` the name returns NXDOMAIN if an ExternalDNS sync runs during the boot. This is a known gap |
| Opted in, running, VMI is the only source, the guest drops its address for a moment (for example an OS update restarts the guest network service and the agent together) | None until the next guest agent poll | Deleted and recreated at least 10 s later. With `--policy=sync` the name returns NXDOMAIN if an ExternalDNS sync falls in that window |
| Being deleted | Any | Deleted at once, except with `--cascade=orphan` (see [Orphaned records](#orphaned-records)) |
| Deleted | None | The Kubernetes garbage collector deletes it through the owner reference |

## IP sources and limits

The controller reads addresses per NIC. Only NICs attached to a VM network (Multus) count. A VM that has only the pod network (management network, masquerade) is not registered. It stays in state `no_ip_source` with the warning "no interface on a VM network".

For each NIC, the first source in this list that gives at least one valid address wins, and lower sources are ignored for that NIC:

| # | Source | Notes |
|---|---|---|
| 1 | Managed DHCP: `VirtualMachineNetworkConfig` from the vm-dhcp add-on, state `Allocated`, entry of the NIC's network and MAC | IPv4 only. Available before boot and kept while the VM is stopped. A network config with a MAC address that is not lowercase with `:` separators (uppercase, hyphens or dots) is ignored. An entry of another network than the NIC's Multus network (for example after the NIC moves to another network) is ignored |
| 2 | Kube-OVN: `ips.kubeovn.io` | IPv4 and IPv6. Requires `spec.components.enableKeepVMIP: true` in the kubeovn-operator `Configuration` (`kube-system/kubeovn`), which is the default. Kept while the VM is stopped |
| 3 | VMI `status.interfaces` | IPv4 only. Only while the VMI is running. The guest agent reports the address of a VLAN NIC. For a Kube-OVN NIC, KubeVirt also reports the address from the Multus network status, without an agent |
| 4 | Annotation `static-ip.harvesterhci.io/<nic>` | One IPv4 address. Off by default, enable with `sources.staticIP`. The controller takes the declared address as is |

Only global unicast addresses are published. Loopback, link-local, multicast and unspecified addresses are dropped. Private (RFC 1918) and ULA addresses are kept.

### Limits

- **A NIC with no source.** A NIC on a VLAN with external DHCP or a static IP set inside the guest, and no guest agent, has no source that knows its address. The controller cannot resolve it, only report it. If no NIC has an address and the VMI never saw a guest agent, the controller emits a `NoIPSource` warning on the VM after a 5-minute grace period and publishes no record. This is the main limit of the add-on. The ways to get a name for such a VM are outside the controller: install the guest agent, use Managed DHCP, use a corporate DHCP server with dynamic DNS updates, let an AD-joined guest register itself, or use the static-ip source. The static-ip source helps only if something sets the `static-ip.harvesterhci.io/<nic>` annotation on the VM; check that your VMs carry it before you enable `sources.staticIP`.
- **Several NICs.** The record carries the union of the addresses of all eligible NICs in a single record set.
- **The VMI source is IPv4 only.** The guest agent also reports SLAAC temporary addresses, which rotate.
- **Gaps with the VMI as the only source.** The record is absent while the VMI reports no IPv4 address for the NIC. That happens during a restart, until the guest agent reports again. It also happens on a running VM when the guest drops its address while the guest agent reconnects, for example when an OS update restarts the guest network service and the agent together. KubeVirt reads guest addresses only when it polls the agent: right after the agent connects, then after 10, 20, 40 and 80 s, then every 120 s. Once a poll sees no address, the record stays absent until the next poll, at least 10 s later. With `--policy=sync` the name returns NXDOMAIN if an ExternalDNS sync runs in that window. On the test cluster, a restart left the name unresolved for about 31 s, and a stop and start for about 92 s.
- **Kube-OVN needs enableKeepVMIP.** With `enableKeepVMIP: false`, Kube-OVN names the IP after the virt-launcher pod, so it never matches the VM. Those NICs get only the IPv4 address from the VMI, and only while the VM runs, even though `vmdns_source_enabled{source="kubeovn"}` reads 1.
- **Managed DHCP and the MAC format.** vm-dhcp allocates an IP for a MAC written in uppercase, with hyphens or with dots, but its server never answers that guest. The controller ignores such a network config and publishes what the guest agent reports, if any. Write MAC addresses in lowercase with `:`, or leave them empty.
- **Overlapping VPC addresses.** Kube-OVN addresses in custom VPCs are published as they are. With overlapping CIDRs they only make sense inside their VPC.
- **PTR records with overlapping VPC IPs.** The controller writes no PTR records, and the bundled ExternalDNS publishes none, because its domain filter is the zone. If your own ExternalDNS derives them (for example with `--create-ptr`), two VMs in different VPCs with the same IP create conflicting PTR records in the same reverse zone. Do not include the reverse zones of VPC CIDRs in that ExternalDNS instance, or do not use `--create-ptr` when VPCs have overlapping CIDRs.
- **Name conflicts.** If another `DNSEndpoint` that carries the managed-by label already publishes the name, the controller neither takes it over nor releases a name it already holds. It emits `DNSNameConflict` and checks again after 5 minutes. If `vm-<name>` exists and the controller does not own it (created by hand, label removed, or orphaned), the controller does not touch it and emits `DNSEndpointNotOwned`.
- **Not supported:** per-VM names or TTLs, wildcards, per-namespace zones, manual records, CNAME, TXT and SRV records, and several active replicas.

## Install and configure

`addons/standalone/harvester-vm-dns-controller/addon.yaml` defines the add-on in the format of the Harvester standalone add-ons. At a release tag it points at the chart of that release in `https://gusraggio.github.io/vm-dns-controller`. Create the add-on from the tag of the release you want, disabled and without values:

```
kubectl apply -f https://raw.githubusercontent.com/gusraggio/vm-dns-controller/v0.2.0/addons/standalone/harvester-vm-dns-controller/addon.yaml
```

Then:

1. If the CRD `dnsendpoints.externaldns.k8s.io` already exists (`kubectl get crd dnsendpoints.externaldns.k8s.io`), see [The DNSEndpoint CRD](#the-dnsendpoint-crd) first.
2. Create the credentials Secret of your DNS provider in `harvester-system`, if it needs one (see [ExternalDNS configuration](#externaldns-configuration)).
3. Enable the add-on with its values in `spec.valuesContent`. The zone is required and has no default. With the bundled ExternalDNS, `externalDNS.enabled`, `externalDNS.provider`, `externalDNS.txtOwnerId` and the settings of the provider are required too.

For BIND with a TSIG key, write the change to a file:

```yaml
# addon-patch.yaml
spec:
  enabled: true
  valuesContent: |
    zone: vms.dc1.example.com
    externalDNS:
      enabled: true
      provider: rfc2136
      txtOwnerId: harvester-dc1
      rfc2136:
        host: 192.0.2.53
        tsigKeyName: externaldns-key
```

```
kubectl -n harvester-system create secret generic harvester-vm-dns-controller-credentials \
  --from-literal=EXTERNAL_DNS_RFC2136_TSIG_SECRET='<the secret of the TSIG key>'
kubectl -n harvester-system patch addon harvester-vm-dns-controller --type merge --patch-file addon-patch.yaml
```

With your own ExternalDNS, the values are only `zone: vms.dc1.example.com` (`externalDNS.enabled` is `false` by default).

The Harvester UI has no page for this add-on yet: it shows only enable and disable. Set the values with **Edit YAML** in the add-on's menu, or with `kubectl` as above. A UI is planned in [harvester-ui-extension](https://github.com/harvester/harvester-ui-extension).

A missing or invalid value fails the install, and the add-on ends in `OperationFailed`. Saving fixed values then does nothing: see [When the add-on shows OperationFailed](#when-the-add-on-shows-operationfailed).

To install the chart with Helm instead, with the same values in a file:

```
helm repo add vm-dns-controller https://gusraggio.github.io/vm-dns-controller
helm upgrade --install harvester-vm-dns-controller vm-dns-controller/harvester-vm-dns-controller \
  --version 0.2.0 --namespace harvester-system --create-namespace -f values.yaml
```

To install it from a checkout, use `./chart` instead of `vm-dns-controller/harvester-vm-dns-controller --version 0.2.0`.

The controller image is `ghcr.io/gusraggio/harvester-vm-dns-controller`, for amd64 and arm64. CI publishes it after every job passes: `main-head` from the latest push to `main` (a newer push cancels the older run), and a tag of the same name from each `v*` git tag. Pull requests and forks never publish. The chart of a release deploys the image of its tag; on `main` the default is `main-head`. Set `image.tag` to a git tag to pin a release.

To run your own build, `make package` builds the image for the host architecture and prints the tag to push: `<branch>-head`, with any `/` in the branch name replaced by `-`, or the git tag on a clean tagged commit. Push it and point the chart at it:

```
REPO=registry.example.com/me make package
docker push registry.example.com/me/harvester-vm-dns-controller:<branch>-head
helm upgrade --install harvester-vm-dns-controller ./chart \
  --namespace harvester-system --create-namespace \
  --set zone=vms.dc1.example.com \
  --set image.repository=registry.example.com/me/harvester-vm-dns-controller \
  --set image.tag=<branch>-head
```

The chart ships the ExternalDNS `DNSEndpoint` CRD in `crds/` and installs it in both modes, so a new install is ready at once. Helm installs `crds/` only on install, never on upgrade, and what it does with a CRD that already exists depends on its version (see [The DNSEndpoint CRD](#the-dnsendpoint-crd)). The controller starts without the CRD but reports not ready (`/readyz` returns 503) until it exists. The chart ships no `ServiceMonitor`.

Controller values:

| Chart value | Flag or environment variable | Default | Effect |
|---|---|---|---|
| `zone` | `--zone` or `VMDNS_ZONE` | None, required | Zone of every name. ASCII labels that are DNS-1123 labels once lowercased, with an optional trailing dot, at most 244 characters (the chart counts the dot). An `xn--` label must be valid IDNA |
| `recordTTL` | `--record-ttl` | `300` | `recordTTL` in seconds of every endpoint, 1 to 2147483647 |
| `sources.staticIP` | `--static-ip-source` | `false` | Also read the `static-ip.harvesterhci.io/<nic>` annotations |
| `debug` | `--debug` | `false` | Debug log level |
| `image.repository`, `image.tag` | | `ghcr.io/gusraggio/harvester-vm-dns-controller`, `main-head` | Controller image (see above). The tag defaults to the chart `appVersion` when empty |
| `resources`, `nodeSelector`, `tolerations`, `affinity` | | requests `10m` CPU and `64Mi` memory, a `768Mi` memory limit and no CPU limit | Standard pod settings, for the controller pod only |
| `service.metricsPort` | `--http-address` | `8080` | Port of `/healthz`, `/readyz` and `/metrics` |

The chart sets the flags above. Two flags have no chart value: `--no-leader-election` (development only) and `--kubeconfig` (default: `$KUBECONFIG` or `~/.kube/config`, falling back to the in-cluster configuration).

The pod runs as user 65532 with no privilege escalation, all capabilities dropped, a read-only root filesystem and the `RuntimeDefault` seccomp profile. The image also runs as user 65532 when nothing sets one. The ServiceAccount does not auto-mount its token, and only the controller pod mounts it. The pod has one replica and uses leader election through a `Lease` named `vm-dns-controller` in `kube-system`. The liveness probe is `/healthz`. The readiness probe is `/readyz`, which only checks that the `DNSEndpoint` API is served and never depends on the lease.

The ExternalDNS pod has the same pod and container security settings. It has one replica and the `Recreate` strategy, because ExternalDNS has no leader election and two pods must never run at once. Its liveness probe is `/healthz` on port 7979.

### Upgrading from 0.1.x

0.1.x values hold only the controller values (`zone`, and maybe `recordTTL`, `sources` or `debug`). With them, 0.2.0 keeps working as before, with your own ExternalDNS, because `externalDNS.enabled` defaults to `false`.

1. Point the add-on at the new chart. Patch it; do not apply `addon.yaml` again, because its empty `valuesContent` would erase your zone:

   ```
   kubectl -n harvester-system patch addon harvester-vm-dns-controller --type merge \
     -p '{"spec":{"repo":"https://gusraggio.github.io/vm-dns-controller","version":"0.2.0"}}'
   ```

   If your values pin `image.tag`, add `valuesContent` to the same patch: your whole values, with `image.tag` set to `v0.2.0` or removed. Otherwise the 0.1.x controller keeps running.

   With Helm, run `helm upgrade` with version 0.2.0 and your values. Pass them again rather than `--reuse-values`, which leaves out the defaults of the new chart.
2. Create the CRD if it is missing. Helm never installs `crds/` on an upgrade. If 0.1.x ran without the CRD, or it was deleted, the controller stays not ready and the bundled ExternalDNS cannot start:

   ```
   kubectl get crd dnsendpoints.externaldns.k8s.io || helm show crds harvester-vm-dns-controller \
     --repo https://gusraggio.github.io/vm-dns-controller --version 0.2.0 | kubectl apply -f -
   ```

   It works before or after step 1: the controller turns ready when the CRD appears.
3. To move to the bundled ExternalDNS, follow [Moving from your own ExternalDNS](#moving-from-your-own-externaldns).

### When the add-on shows OperationFailed

A schema error, a missing required value, a conflict on the CRD (see [The DNSEndpoint CRD](#the-dnsendpoint-crd)) or a chart version that the repository does not have fails the Helm job that installs the add-on. The job error says why, for example "zone is required: set it to the DNS zone of the VM records, for example vms.dc1.example.com":

```
kubectl -n harvester-system logs job/helm-install-harvester-vm-dns-controller
```

While the job retries, for about three minutes, the add-on has the condition `InProgress` and Harvester rejects any edit of it ("an existing operation is in progress"). Then it has the condition `OperationFailed`, and its status stays `AddonEnabling`. To see both:

```
kubectl -n harvester-system get addon harvester-vm-dns-controller \
  -o jsonpath='{.status.status}{"\n"}{range .status.conditions[*]}{.type}={.status}{"\n"}{end}'
```

From there, new values saved while the add-on is enabled are accepted and ignored. The only way out is to disable the add-on, wait until its status is `AddonDisabled`, fix the values and enable it again:

```
kubectl -n harvester-system patch addon harvester-vm-dns-controller --type merge -p '{"spec":{"enabled":false}}'
kubectl -n harvester-system wait addon/harvester-vm-dns-controller --for=jsonpath='{.status.status}'=AddonDisabled --timeout=2m
kubectl -n harvester-system patch addon harvester-vm-dns-controller --type merge --patch-file addon-patch.yaml
```

where `addon-patch.yaml` has `enabled: true` and the fixed `valuesContent`. If the failure came from an upgrade, disabling removes the running add-on until you enable it again (see [Disable, uninstall and clean up](#disable-uninstall-and-clean-up)).

### Air-gapped install

The add-on needs `addon.yaml`, the chart and two images. Neither GitHub, the chart repository nor the registries are reachable without internet access.

1. Download the chart, `helm pull harvester-vm-dns-controller --repo https://gusraggio.github.io/vm-dns-controller --version 0.2.0`, and copy `addon.yaml` from the `v0.2.0` tag.
2. Serve the chart from an internal HTTP chart repository: any web server that serves the `.tgz` and the `index.yaml` that `helm repo index` writes next to it. It can run inside the cluster.
3. Set that URL in `spec.repo` of `addon.yaml` before you apply it, or patch it on an existing add-on.
4. Mirror `ghcr.io/gusraggio/harvester-vm-dns-controller:v0.2.0` and `registry.k8s.io/external-dns/external-dns:v0.24.0`, and set `image.repository` and `externalDNS.image.repository` (and `imagePullSecrets` and `externalDNS.imagePullSecrets` if the mirror needs them).

The `helm show crds` commands in this README then take `--repo <your mirror>`.

## ExternalDNS configuration

With `externalDNS.enabled: true`, the chart runs an ExternalDNS instance dedicated to the controller, in the release namespace. The chart fixes the flags that keep it to the controller's records:

- `--source=crd` and `--label-filter=dns.harvesterhci.io/managed-by=vm-dns-controller`
- `--policy=sync` and `--registry=txt`, with no TXT prefix or suffix
- `--domain-filter`: the zone, or `externalDNS.domainFilter`
- `--kube-api-qps=20` and `--kube-api-burst=40`, and no `--events`

You choose the provider, its server and credentials, and the owner ID. Your other ExternalDNS instances must exclude the VM zone (`--exclude-domains=<zone>`) and use another `--txt-owner-id`.

| Chart value | Default | Effect |
|---|---|---|
| `externalDNS.enabled` | `false` | Install the dedicated ExternalDNS. With `false` you bring your own, and the chart installs only the controller and the CRD |
| `externalDNS.provider` | None, required when enabled | `--provider`: `rfc2136`, `pdns`, `aws`, `cloudflare`, `azure` (also `azure-dns` and `azure-private-dns`) or `google`. Another in-tree provider of ExternalDNS v0.24.0 takes its flags from `extraArgs` and its keys from the Secret. `webhook`, `inmemory`, `aws-sd` and `pihole` are rejected |
| `externalDNS.txtOwnerId` | None, required when enabled | `--txt-owner-id`. Lowercase letters, digits and hyphens, at most 63 characters |
| `externalDNS.migrateFromTxtOwner` | Empty | `--migrate-from-txt-owner`: an old owner whose records are adopted |
| `externalDNS.domainFilter` | Empty, which means `zone` | `--domain-filter`. Only `zone` or a parent of it (see [Parent zones](#parent-zones)) |
| `externalDNS.interval` | `1m` | `--interval`, the time between two syncs. Not zero. The records of deleted VMs go away at the next sync |
| `externalDNS.credentials.secretName` | `harvester-vm-dns-controller-credentials` | The [credentials Secret](#credentials-secret) |
| `externalDNS.credentials.revision` | Empty | A pod annotation. Change it after you replace the Secret, to restart ExternalDNS |
| `externalDNS.rfc2136.*` | `port: 53`, `auth: tsig`, `tsigSecretAlg: hmac-sha256` | `host` (required), `port`, `zone` (empty means `zone`), `auth` (`tsig`, `gss-tsig` or `none`), `tsigKeyName`, `tsigSecretAlg` (`hmac-sha1`, `hmac-sha224`, `hmac-sha256`, `hmac-sha384` or `hmac-sha512`), `kerberos.realm`, `kerberos.username` |
| `externalDNS.pdns.*` | `serverID: localhost` | `server` (required), `serverID` |
| `externalDNS.aws.*` | `region: us-east-1` | `region` (`AWS_DEFAULT_REGION`), `zoneType` (empty, `public` or `private`) |
| `externalDNS.azure.zoneName` | Empty, which means `zone` | The Azure DNS zone (`--zone-name-filter`) |
| `externalDNS.cloudflare.*` | `proxied: false` | `zoneID` (required, `--zone-id-filter`), `proxied` (`--cloudflare-proxied`) |
| `externalDNS.google.project` | Empty, required with `google` | `--google-project` |
| `externalDNS.extraArgs` | `[]` | [More flags](#more-flags) |
| `externalDNS.image.repository`, `externalDNS.image.tag` | `registry.k8s.io/external-dns/external-dns`, `v0.24.0` | ExternalDNS image |
| `externalDNS.imagePullSecrets`, `externalDNS.dnsConfig`, `externalDNS.resources` | `[]`, `{}`, requests `10m` CPU and `48Mi` memory and a `256Mi` memory limit | Pod settings of ExternalDNS |

### Owner ID

ExternalDNS writes a TXT ownership record next to each record, with `externalDNS.txtOwnerId` in it. It updates and deletes only the records of its own owner, and skips the others without an error. Use one owner per ExternalDNS instance and per cluster, for example `harvester-dc1`, and keep it. A new owner leaves the old records in place, and they block their names. To take over the records of an old owner (a rebuilt cluster, a renamed owner), reuse it or set `externalDNS.migrateFromTxtOwner` to it.

At its first sync, ExternalDNS deletes every record of its owner that no `DNSEndpoint` asks for. Reusing an owner adopts its records in place only when the `DNSEndpoint` objects for those names already exist, as when you move from your own ExternalDNS that served this controller. If the records came from something else, ExternalDNS deletes them first, and they come back when the controller writes the `DNSEndpoint` objects: expect about one interval of NXDOMAIN. Records of names that no VM asks for are gone for good. The same is expected with `migrateFromTxtOwner`.

### Credentials Secret

ExternalDNS takes its credentials from an existing Secret in the release namespace (`harvester-system` for the add-on), named by `externalDNS.credentials.secretName`. The chart never creates it. That keeps the credentials out of `valuesContent`, which the add-on, the HelmChart and the Helm release keep in clear text.

Each key of the Secret is one of these:

- An environment variable, loaded with `envFrom`: an ExternalDNS flag (`EXTERNAL_DNS_<FLAG>`) or a provider variable such as `CF_API_TOKEN`.
- A file (`azure.json`, `credentials.json`), read from the same Secret mounted at `/etc/external-dns/credentials`.

The chart does not filter the keys, so any other key is passed as well.

- **A missing Secret** leaves the ExternalDNS pod in `ContainerCreating` with `FailedMount` events, while the add-on reports success. Check the pod: `kubectl -n harvester-system describe pod -l app.kubernetes.io/name=harvester-vm-dns-controller-external-dns`.
- **A missing or wrong key** lets ExternalDNS start and fail to authenticate. The error is in its log: `kubectl -n harvester-system logs deploy/harvester-vm-dns-controller-external-dns`.
- **After you replace the Secret**, restart ExternalDNS, which reads it only when it starts: change `externalDNS.credentials.revision`, or run `kubectl -n harvester-system rollout restart deploy/harvester-vm-dns-controller-external-dns`.
- rfc2136 with `auth: none` uses no Secret.

### BIND (rfc2136 with TSIG)

```
kubectl -n harvester-system create secret generic harvester-vm-dns-controller-credentials \
  --from-literal=EXTERNAL_DNS_RFC2136_TSIG_SECRET='<the secret of the TSIG key, base64 as in the BIND key file>'
```

```yaml
zone: vms.dc1.example.com
externalDNS:
  enabled: true
  provider: rfc2136
  txtOwnerId: harvester-dc1
  rfc2136:
    host: 192.0.2.53
    zone: example.com          # optional: the zone on the server, when it is a parent of zone
    tsigKeyName: externaldns-key
    tsigSecretAlg: hmac-sha256
```

The chart passes `--rfc2136-host`, `--rfc2136-port`, `--rfc2136-zone`, `--rfc2136-tsig-keyname`, `--rfc2136-tsig-secret-alg` and always `--rfc2136-axfr`: without zone transfers ExternalDNS cannot read the zone, and never updates or deletes a record. On BIND, the zone needs `update-policy { grant externaldns-key zonesub ANY; };` and `allow-transfer { key externaldns-key; };`. When the zone on the server is a parent of `zone`, limit the key to the VM zone instead: `grant externaldns-key subdomain vms.dc1.example.com. ANY;`. The nodes need TCP and UDP 53 to the server, because zone transfers use TCP.

### Active Directory (rfc2136 with GSS-TSIG)

Untested: no Active Directory was available.

```
kubectl -n harvester-system create secret generic harvester-vm-dns-controller-credentials \
  --from-literal=EXTERNAL_DNS_RFC2136_KERBEROS_PASSWORD='<the password of the account>'
```

```yaml
zone: vms.dc1.corp.example.com
externalDNS:
  enabled: true
  provider: rfc2136
  txtOwnerId: harvester-dc1
  rfc2136:
    host: dc01.corp.example.com  # the FQDN of a domain controller, not an IP
    zone: corp.example.com       # the AD-integrated zone, a parent of zone
    auth: gss-tsig
    kerberos:
      realm: CORP.EXAMPLE.COM    # uppercase
      username: svc-harvester-dns
```

The chart writes `/etc/krb5.conf` with that realm and the host as its KDC (every domain controller is one), and passes `--rfc2136-gss-tsig` with the realm and the user. ExternalDNS takes only a user and a password, not a keytab. Active Directory with a shared TSIG key is not offered.

| Requirement | Why |
|---|---|
| TCP and UDP 88 from the nodes to the domain controller, besides 53 | Kerberos |
| Node clocks in sync with the domain | Kerberos rejects tickets with clock skew |
| Zone transfers allowed to the node addresses | The zone transfer is not signed with GSS-TSIG, and pod traffic leaves with the node address |
| The pod resolves the FQDN of the domain controller | It is the Kerberos service name. If the cluster DNS cannot resolve it, set `externalDNS.dnsConfig` |
| Secure dynamic updates on the zone allowed for the account | ExternalDNS updates the zone as that account |
| A plan for the password of the account | When it changes, replace the Secret and restart ExternalDNS |
| A look at aging and scavenging on the zone | They may delete records that ExternalDNS never refreshes. ExternalDNS writes them again at the next sync, after a gap |

For example, to add a DNS server of the domain:

```yaml
externalDNS:
  dnsConfig:
    nameservers: [10.0.0.10]
    searches: [corp.example.com]
```

The chart keeps the default `dnsPolicy` (`ClusterFirst`), so these entries are added to the cluster DNS, not put in its place. The pod asks the added server only when the cluster DNS gives no answer, not when it answers that the name does not exist. If the cluster DNS forwards to servers that do not know the domain, make them, or the cluster DNS, forward it to the domain controllers.

### rfc2136 without authentication

Untested.

`auth: none` sends unsigned updates (`--rfc2136-insecure`) and uses no Secret. Use it only with a server that accepts updates by address.

### PowerDNS

Tested on k3s against PowerDNS Authoritative 5.0 with the HTTP API, not on Harvester.

```
kubectl -n harvester-system create secret generic harvester-vm-dns-controller-credentials \
  --from-literal=EXTERNAL_DNS_PDNS_API_KEY='<API key>'
```

```yaml
zone: vms.example.com
externalDNS:
  enabled: true
  provider: pdns
  txtOwnerId: harvester-prod
  pdns:
    server: https://pdns.example.com:8081
```

`pdns.serverID` defaults to `localhost`. The server needs a zone named exactly `zone` (see [Parent zones](#parent-zones)).

### Cloud providers

Untested. Harvester has no workload identity, so each provider takes static credentials from the Secret.

| Provider | Required values | Secret keys | Notes |
|---|---|---|---|
| `aws` (Route 53) | None. `aws.region` and `aws.zoneType` are optional | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | The chart always passes `--aws-zone-match-parent`, so a hosted zone that is a parent of `zone` works. To pin a hosted zone, add `--zone-id-filter=<ID>` to `extraArgs` |
| `cloudflare` | `cloudflare.zoneID` | `CF_API_TOKEN` | The token needs Zone:Read and DNS:Edit on that zone |
| `azure`, `azure-dns`, `azure-private-dns` | None. `azure.zoneName` is the Azure DNS zone, `zone` when empty | File `azure.json`, with `tenantId`, `subscriptionId`, `resourceGroup`, `aadClientId` and `aadClientSecret` | Set `azure.zoneName` when the Azure zone is a parent of `zone` |
| `google` | `google.project` | File `credentials.json`, a service account key | Needs a managed zone named exactly `zone` (see [Parent zones](#parent-zones)) |

```
# aws
kubectl -n harvester-system create secret generic harvester-vm-dns-controller-credentials \
  --from-literal=AWS_ACCESS_KEY_ID='<key ID>' --from-literal=AWS_SECRET_ACCESS_KEY='<secret key>'
# cloudflare
kubectl -n harvester-system create secret generic harvester-vm-dns-controller-credentials \
  --from-literal=CF_API_TOKEN='<token>'
# azure
kubectl -n harvester-system create secret generic harvester-vm-dns-controller-credentials \
  --from-file=azure.json=./azure.json
# google
kubectl -n harvester-system create secret generic harvester-vm-dns-controller-credentials \
  --from-file=credentials.json=./service-account-key.json
```

```yaml
zone: vms.example.com
externalDNS:
  enabled: true
  provider: cloudflare
  txtOwnerId: harvester-prod
  cloudflare:
    zoneID: <ID of the example.com zone>
  # aws:
  #   zoneType: public
  # azure:
  #   zoneName: example.com
  # google:
  #   project: my-project
```

Another in-tree provider (for example `ovh`, `linode` or `ns1`) works with `provider: <name>`, its keys in the Secret and its flags in `extraArgs`. It is not tested, and the chart sets no flag for it.

### Parent zones

The VM zone (`vms.example.com`) often lives inside a zone of the provider (`example.com`). Without a setting for it, most providers publish nothing:

| Provider | With a parent zone |
|---|---|
| rfc2136 | Set `rfc2136.zone` to the parent |
| aws | Works: the chart passes `--aws-zone-match-parent` |
| azure | Set `azure.zoneName` to the parent |
| cloudflare | Works: `cloudflare.zoneID` selects the zone |
| google, pdns | Delegate a zone named exactly `zone`, or set `externalDNS.domainFilter` to the parent |

`externalDNS.domainFilter` must be `zone` or a parent of it, or the render fails with "externalDNS.domainFilter ... must be zone ... or a parent of it". With the parent, ExternalDNS can publish anywhere in it, so whoever can create a labeled `DNSEndpoint` can publish any name of the parent zone with your credentials. Prefer a delegated zone.

### More flags

`externalDNS.extraArgs` adds ExternalDNS flags, for example `--rfc2136-min-ttl=60s`. The render fails with "externalDNS.extraArgs: ... is set or blocked by the chart" on:

- A flag that the chart sets for the selected provider.
- A flag that would widen what ExternalDNS reads or publishes, such as `--source`, `--label-filter`, `--policy`, `--domain-filter`, `--regex-domain-filter`, `--txt-prefix` or `--crd-source-*`.
- `--events`, a flag that moves the metrics endpoint, and `--once`, which exits after one sync.
- A file of arguments (`@file`).

### The DNSEndpoint CRD

The chart installs the CRD from `crds/` in both modes. Helm applies `crds/` only on install, and disabling and enabling the add-on is a new install.

- **Helm 3** skips a CRD that already exists.
- **Helm 4** applies it server-side even when it exists. Harvester v1.10.0 installs add-ons with Helm 4 (v4.3.3). If another tool applied a different version of the CRD, the install fails with a server-side apply conflict and the add-on ends in `OperationFailed`. Before you enable the add-on, apply the chart's CRD over it as the `helm` field manager (this step was not tested):

  ```
  helm show crds harvester-vm-dns-controller --repo https://gusraggio.github.io/vm-dns-controller --version 0.2.0 \
    | kubectl apply --server-side --force-conflicts --field-manager=helm -f -
  ```

- **An upgrade** never applies `crds/`, with Helm 3 or 4. A missing CRD must be created by hand (see [Upgrading from 0.1.x](#upgrading-from-01x)).
- **Never delete the CRD while an ExternalDNS runs.** Deleting it deletes every `DNSEndpoint`, and ExternalDNS, with `--policy=sync`, then deletes all the records. For the same reason, do not uninstall a Helm release that ships the CRD as a template: scale its ExternalDNS to 0 instead.

### Moving from your own ExternalDNS

1. Note the `--txt-owner-id` of your ExternalDNS.
2. Take it off the VM zone first, so that two instances never write the same records:
   - If it serves nothing else, scale it to 0 replicas.
   - If it serves other sources, add `--exclude-domains=<zone>`. ExternalDNS ignores the records outside its domain filter; it does not delete them. If those other sources also published names in the VM zone, their records stay frozen.
   - Never change only its `--label-filter`. With the same owner, `--policy=sync` and a domain filter that covers the zone, its next sync deletes every VM record.
   - If its Helm release ships the CRD as a template, do not uninstall it (see [The DNSEndpoint CRD](#the-dnsendpoint-crd)).
3. Create the credentials Secret. Then, in one change of the add-on, set `externalDNS.enabled: true`, the provider and its settings, and the owner:
   - If your instance is at 0 replicas, set `txtOwnerId` to its owner. The bundled ExternalDNS adopts the records in place, because the `DNSEndpoint` objects already exist.
   - If it still runs with `--exclude-domains`, or its owner is not lowercase letters, digits and hyphens, set a new owner and `migrateFromTxtOwner` to the old one.

   A new owner without `migrateFromTxtOwner` cannot update or delete the existing records: ExternalDNS skips the records of another owner without an error. Only new names get published.
4. Between steps 2 and 3 no change is published, and the records keep resolving.

### Bring your own ExternalDNS

With `externalDNS.enabled: false`, the default, the chart installs only the controller and the CRD. The controller does not check your ExternalDNS configuration. A wrong one can publish the wrong records or leave old ones, so check each item:

- Use `--source=crd` and `--label-filter=dns.harvesterhci.io/managed-by=vm-dns-controller`. Without the filter, any `DNSEndpoint` with the same name, type and TTL is silently merged with ours.
- Run an instance dedicated to the VM zone. `--label-filter` is one flag per instance and applies to all its sources, `Service` included. One instance with `--source=service` would stop publishing the Services that do not carry our label.
- Set `--domain-filter=<zone>` and a `--txt-owner-id` specific to this instance. Use a different owner ID per instance and per cluster, and one zone per cluster, so that two clusters do not overwrite each other.
- Leave `--txt-prefix` and `--txt-suffix` unset. The limits of 58 characters for the VM name and 248 for the name leave room only for the default TXT record name `<type>-<name>`. ExternalDNS writes the affix around the first label, so with one the TXT name of the longest names is too long, and ExternalDNS never updates or deletes those records.
- Set `--policy=sync`, so that records of deleted VMs are removed. `--policy` has no default, and with `upsert-only` old records remain.
- With the rfc2136 provider (BIND, Active Directory), set `--rfc2136-axfr`. Without it ExternalDNS cannot list the zone, so it never updates or deletes records, whatever the policy.
- For PTR records, set `--create-ptr`, add `PTR` to `--managed-record-types` next to `A` and `AAAA`, and add the reverse zone to `--domain-filter` and, for rfc2136, as another `--rfc2136-zone`.
- Use ExternalDNS v0.24.0 or later, whose CRD validation the controller output is tested against. The chart installs the v0.24.0 CRD; see [The DNSEndpoint CRD](#the-dnsendpoint-crd) when one already exists. When you upgrade ExternalDNS, reapply the CRD by hand, because Helm does not upgrade CRDs.
- Make your other instances (for example the one for load balancer Services) exclude the VM zone with `--exclude-domains=<zone>` and use another `--txt-owner-id`.
- Set `--kube-api-qps` and `--kube-api-burst` for the number of VMs. With the client-go defaults (5 QPS, burst 10), 1,000 writes take about 200 seconds.

## Security and RBAC

The controller is not a security boundary. Whoever can create `DNSEndpoint` objects with the managed-by label publishes whatever names and targets they want. **Do not give tenants write permission (`create`, `update`, `patch`, `delete`) on `dnsendpoints`.** Use Kubernetes RBAC to govern it.

The chart grants the controller:

| Scope | apiGroups | Resources | Verbs |
|---|---|---|---|
| ClusterRole | `kubevirt.io` | `virtualmachines`, `virtualmachineinstances` | `list`, `watch` |
| ClusterRole | `network.harvesterhci.io` | `virtualmachinenetworkconfigs` | `list`, `watch` |
| ClusterRole | `kubeovn.io` | `ips` | `list`, `watch` |
| ClusterRole | `externaldns.k8s.io` | `dnsendpoints` | `list`, `watch`, `create`, `update`, `delete` |
| ClusterRole | core | `events` | `create`, `patch` |
| Role in `kube-system` | `coordination.k8s.io` | `leases` | `create` |
| Role in `kube-system` | `coordination.k8s.io` | `leases` named `vm-dns-controller` | `get`, `update` |

Kubernetes cannot limit `create` to one name, so `create` has its own rule. There is no write verb on `kubevirt.io`, `network.harvesterhci.io` or `kubeovn.io`, and no access to Secrets, CRDs, `dnsendpoints/status` or finalizers. Rules on resources whose CRD is absent do no harm, and they avoid changing the chart when an add-on is enabled later.

With `externalDNS.enabled`, the chart grants the bundled ExternalDNS its own ServiceAccount and ClusterRole, the rules of the upstream ExternalDNS chart for the crd source:

| Scope | apiGroups | Resources | Verbs |
|---|---|---|---|
| ClusterRole | `externaldns.k8s.io` | `dnsendpoints` | `get`, `list`, `watch` |
| ClusterRole | `externaldns.k8s.io` | `dnsendpoints/status` | `update` |

It has nothing on Secrets, pods, services or nodes: the credentials reach the pod through `envFrom` and a volume, which need no RBAC. Its ServiceAccount does not auto-mount its token either; only the ExternalDNS pod mounts it.

- **The credentials Secret.** Whoever can read Secrets in `harvester-system` can read the DNS credentials. A key named `EXTERNAL_DNS_<FLAG>` sets any ExternalDNS flag that the chart does not pass, for example `EXTERNAL_DNS_REGEX_DOMAIN_FILTER`, which overrides the domain filter. That is accepted, because whoever can write that Secret is already an administrator.
- **The domain filter.** With the bundled ExternalDNS, a labeled `DNSEndpoint` can publish only names in the zone, unless `externalDNS.domainFilter` is a parent zone.
- **Least privilege at the provider.** Give the credentials only the zone: on BIND, an `update-policy` for the key limited to the VM zone (see [BIND](#bind-rfc2136-with-tsig)); on Active Directory, an account allowed to update that zone; on Cloudflare, a token with Zone:Read and DNS:Edit on that zone; on Route 53, a policy limited to the hosted zone.

## Disable, uninstall and clean up

Disabling the add-on, or `helm uninstall`, deletes only what Helm installed: the controller and, with `externalDNS.enabled`, the bundled ExternalDNS. The `DNSEndpoint` objects, the CRD, the credentials Secret and the Lease stay. Deleting a VM or a namespace still completes, because the controller adds no finalizers.

**With the bundled ExternalDNS**, the records stay in DNS, frozen: nothing updates or deletes them, also when their VM is deleted. Enabling the add-on again with the same values resumes with no gap: ExternalDNS finds the `DNSEndpoint` objects and its records as it left them, and deletes the records of VMs deleted in between. To remove the records, clean up **before** you disable the add-on:

```
kubectl -n harvester-system scale deploy harvester-vm-dns-controller --replicas=0
kubectl delete dnsendpoints -A -l dns.harvesterhci.io/managed-by=vm-dns-controller
# wait one interval (externalDNS.interval, 1m by default) and check that ExternalDNS deleted the records
kubectl -n harvester-system logs deploy/harvester-vm-dns-controller-external-dns --since=5m | grep -i -E 'delet|remov'
# then disable the add-on
```

**With your own ExternalDNS** there are two exits.

- **Disconnect.** Disable the add-on and leave the objects. The records keep resolving, and nothing applies address changes or new opt-ins any more. Deleting a VM still removes its record (with `--policy=sync`), because the garbage collector deletes its `DNSEndpoint` through the owner reference.
- **Uninstall.** Disable the add-on and wait until its pod is gone. Then delete every managed `DNSEndpoint` and repeat until none is left. With `--policy=sync`, ExternalDNS then deletes the records.

  ```
  while [ "$(kubectl get dnsendpoints -A -l dns.harvesterhci.io/managed-by=vm-dns-controller --no-headers | wc -l)" -gt 0 ]; do
    kubectl delete dnsendpoints -A -l dns.harvesterhci.io/managed-by=vm-dns-controller --wait=false
    sleep 5
  done
  ```

Do not delete the CRD while an ExternalDNS runs (see [The DNSEndpoint CRD](#the-dnsendpoint-crd)). The leader-election Lease `kube-system/vm-dns-controller` is harmless. If you do not reinstall, delete it and the Secret:

```
kubectl -n kube-system delete lease vm-dns-controller
kubectl -n harvester-system delete secret harvester-vm-dns-controller-credentials
```

### Orphaned records

Deleting a VM with `--cascade=orphan` leaves its `DNSEndpoint` behind on purpose. The garbage collector removes the owner reference, and the controller does not touch the object. The orphan stays published by ExternalDNS. It counts as `orphaned` in `vmdns_dnsendpoints` and blocks a new VM with the same name, which gets `DNSEndpointNotOwned`. To find and delete it:

```
kubectl get dnsendpoints -A -l dns.harvesterhci.io/managed-by=vm-dns-controller \
  -o 'custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name,OWNER:.metadata.ownerReferences[0].name'
kubectl delete dnsendpoint -n <namespace> vm-<vm-name>
```

An orphan shows `<none>` in the `OWNER` column. The `VMDNSControllerUnmanagedDNSEndpoints` alert below fires for it.

### Leftovers of other add-ons

What a vm-dhcp disable leaves was observed on a Harvester test cluster. The cleanup commands below were not tested.

- **After you disable vm-dhcp.** Its CRDs stay served, and its `VirtualMachineNetworkConfig` objects stay `Allocated` with nobody maintaining them. They keep winning over the guest agent address. Once vm-dhcp is disabled, delete them: `kubectl delete virtualmachinenetworkconfigs -A --all --wait=false`. They carry a vm-dhcp finalizer that nothing removes any more, so they stay in `Terminating`. That is enough, because the controller ignores a network config that is being deleted. Do not delete the CRD: its deletion waits for those objects. Removing their finalizers by hand is an update, which the vm-dhcp validating webhook left behind (`failurePolicy: Fail`, its Service gone) is expected to reject.
- **After you uninstall Kube-OVN.** `ips.kubeovn.io` stays served after the kubeovn-operator add-on is disabled. If Kube-OVN is gone, the remaining IPs win over the guest agent address. Delete the leftover `ips.kubeovn.io` objects or the CRD.

The controller exits and restarts, which rebuilds its caches, when a source API (`virtualmachinenetworkconfigs`, `ips.kubeovn.io`) appears or disappears.

## Support bundle

The records and the Warning events live in the namespaces of the VMs. Add those namespaces to the Harvester `support-bundle-namespaces` setting (a comma-separated list) so that a support bundle includes them.

## Events, metrics and alerts

### Events

The controller emits Warning events on the VM, only when the VM's state changes. It never emits Normal events.

| Reason | When |
|---|---|
| `DNSNameInvalid` | The VM name is not a DNS label or is longer than 58 characters, the name exceeds 248 characters, or ExternalDNS would rewrite the name (an `xn--` label that is not valid IDNA) |
| `DNSEndpointNotOwned` | `vm-<name>` exists and the controller does not own it |
| `DNSNameConflict` | Another `DNSEndpoint` with the managed-by label publishes the name |
| `NoIPSource` | No NIC on a VM network, or no address source for any NIC |
| `DNSEndpointRejected` | The API server rejected the object (HTTP 422), so the controller output and the installed CRD do not match |

Details about other objects (the namespace, name and UID of the other claimant of a name) go only to the controller log: at info level when the Warning event is emitted, and at debug level (`--debug`) on later passes.

### Metrics

`/metrics` serves its own registry on the metrics port, with Go, process, workqueue and `vmdns_*` series. No metric has per-VM labels. `vmdns_dnsendpoints` exists only in the leader pod, after its caches sync, and `vmdns_source_enabled` appears after API discovery. Because of that, the alerts use `max`.

| Metric | Type | Meaning |
|---|---|---|
| `vmdns_vms{state}` | gauge | Opted-in VMs this process has reconciled, by state: `published`, `waiting`, `no_ip_source`, `invalid_name`, `name_conflict`, `not_owned`, `rejected` |
| `vmdns_dnsendpoints{state}` | gauge | `DNSEndpoint` objects with the managed-by label: `managed`, `stale` (belongs to an earlier VM with the same name), `orphaned` (no owner reference at all) and `foreign` (any other owner) |
| `vmdns_writes_total{verb}` | counter | Successful create, update and delete calls. It stays flat in steady state |
| `vmdns_source_enabled{source}` | gauge | 1 if the `vmnetcfg` or `kubeovn` resource is served, or the `static` source is on |
| `vmdns_reconcile_errors_total` | counter | API errors that need attention: 422, RBAC, 5xx, 429 and timeouts. Stale-cache results (AlreadyExists on Create, 409 or NotFound on Update, 409 on Delete) do not count |
| `vmdns_last_successful_reconcile_timestamp_seconds` | gauge | Time of the last successful reconcile. 0 means never |

For record counts, use the metrics of the ExternalDNS instance dedicated to the VM zone: `external_dns_source_records{record_type}` (values `a` and `aaaa`) counts what the labeled `DNSEndpoint` objects request, and `external_dns_controller_verified_records{record_type}` counts the records also found in the zone. The bundled ExternalDNS serves them at `/metrics` on port 7979 of its pod; the chart creates no Service for it.

The chart ships no `ServiceMonitor`. To scrape the controller with the Prometheus Operator, create one. This example was not tested on a Harvester cluster.

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: harvester-vm-dns-controller
  namespace: harvester-system
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: harvester-vm-dns-controller
  endpoints:
  - port: metrics
```

### Alerts

The rules below are not part of the chart. They assume the scrape job is named `harvester-vm-dns-controller` (the `Service` name) and that kube-state-metrics runs. Adjust the `job` label if you scrape under another name. The restart threshold is an example. The rules cover the controller only. Nothing here alerts on the bundled ExternalDNS pod: check it with the pod events and logs given under [Credentials Secret](#credentials-secret), or add your own rule, for example on `kube_pod_container_status_waiting_reason{container="external-dns"}`. They are tested with `promtool test rules` (see `test/promtool/`).

| Alert | Fires when |
|---|---|
| `VMDNSControllerTargetMissing` | The metrics target is missing or down for 10 minutes |
| `VMDNSControllerRestarting`, `VMDNSControllerOOMKilled` | The container restarted more than twice in an hour, or was OOMKilled |
| `VMDNSControllerVMsNeedAttention` | A VM is in `not_owned`, `name_conflict` or `rejected` |
| `VMDNSControllerUnmanagedDNSEndpoints` | A managed `DNSEndpoint` is `orphaned` or `foreign`. Check for [orphaned records](#orphaned-records) |
| `VMDNSControllerStaleDNSEndpoints` | A `stale` object stays for 15 minutes, so the garbage collector is not progressing |
| `VMDNSControllerReconcileErrors` | `vmdns_reconcile_errors_total` increased in 15 minutes, for example after the RBAC on `dnsendpoints` was removed. An isolated 409 does not fire it |
| `VMDNSControllerWorkerStuck`, `VMDNSControllerNoRecentReconcile` | One reconcile ran for more than 5 minutes, or the last success is older than 15 minutes while the queue has work for 15 minutes. The second one needs pending work, because reconciles only run on events and a quiet cluster can go a long time without one |
| `VMDNSControllerNotStarted` | The `DNSEndpoint` API is served, but no pod has started its controllers for 15 minutes: no pod holds the Lease, or the leader is stuck in its first cache sync, for example after an RBAC change on a watched resource. The two alerts above cannot see this case, because the workqueue series appear only after that sync |

<!-- prometheus-rule:begin -->
```yaml
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: harvester-vm-dns-controller
  namespace: cattle-monitoring-system
spec:
  groups:
  - name: vm-dns-controller
    rules:
    - alert: VMDNSControllerTargetMissing
      expr: absent(up{job="harvester-vm-dns-controller"} == 1)
      for: 10m
      labels:
        severity: critical
      annotations:
        summary: The vm-dns-controller metrics target is down or missing.
    - alert: VMDNSControllerRestarting
      expr: increase(kube_pod_container_status_restarts_total{namespace="harvester-system",container="harvester-vm-dns-controller"}[1h]) > 2
      labels:
        severity: warning
      annotations:
        summary: vm-dns-controller restarted more than twice in the last hour.
    - alert: VMDNSControllerOOMKilled
      expr: |
        kube_pod_container_status_last_terminated_reason{namespace="harvester-system",container="harvester-vm-dns-controller",reason="OOMKilled"} == 1
          and on (namespace, pod, container)
        increase(kube_pod_container_status_restarts_total{namespace="harvester-system",container="harvester-vm-dns-controller"}[10m]) > 0
      labels:
        severity: warning
      annotations:
        summary: vm-dns-controller was OOMKilled. Raise resources.limits.memory.
    - alert: VMDNSControllerVMsNeedAttention
      expr: max(vmdns_vms{state=~"not_owned|name_conflict|rejected"}) > 0
      labels:
        severity: warning
      annotations:
        summary: Some VMs are not published (not_owned, name_conflict or rejected). Check the Warning events on the VMs.
    - alert: VMDNSControllerUnmanagedDNSEndpoints
      expr: max(vmdns_dnsendpoints{state=~"orphaned|foreign"}) > 0
      labels:
        severity: warning
      annotations:
        summary: DNSEndpoints with the vm-dns-controller label that no VM owns are still published.
    - alert: VMDNSControllerStaleDNSEndpoints
      expr: max(vmdns_dnsendpoints{state="stale"}) > 0
      for: 15m
      labels:
        severity: warning
      annotations:
        summary: DNSEndpoints of a recreated VM were not garbage collected for 15 minutes.
    - alert: VMDNSControllerReconcileErrors
      expr: sum(increase(vmdns_reconcile_errors_total[15m])) > 0
      labels:
        severity: warning
      annotations:
        summary: API calls of vm-dns-controller fail (422, RBAC, 5xx, 429 or timeouts).
    - alert: VMDNSControllerWorkerStuck
      expr: max(workqueue_longest_running_processor_seconds{job="harvester-vm-dns-controller"}) > 300
      labels:
        severity: warning
      annotations:
        summary: A vm-dns-controller worker has run one reconcile for more than 5 minutes.
    - alert: VMDNSControllerNoRecentReconcile
      expr: |
        time() - max(vmdns_last_successful_reconcile_timestamp_seconds) > 900
          and on ()
        max(workqueue_depth{job="harvester-vm-dns-controller"}) > 0
      for: 15m
      labels:
        severity: warning
      annotations:
        summary: vm-dns-controller has pending work and no successful reconcile for 15 minutes.
    - alert: VMDNSControllerNotStarted
      expr: |
        count(vmdns_source_enabled{job="harvester-vm-dns-controller"})
          unless on ()
        count(vmdns_dnsendpoints{job="harvester-vm-dns-controller"})
      for: 15m
      labels:
        severity: warning
      annotations:
        summary: The DNSEndpoint API is served, but no vm-dns-controller pod has started its controllers for 15 minutes. Check the Lease vm-dns-controller in kube-system and the RBAC on the watched resources.
```
<!-- prometheus-rule:end -->

## Develop

The Makefile runs the build, lint and tests in containers, as in vm-dhcp-controller. You need Docker with BuildKit.

```
make validate      # golangci-lint, including the depguard rule that keeps pkg/dns pure
make validate-ci   # go generate and go mod tidy must leave the tracked files unchanged
make test          # go test ./...
make test-envtest  # tests against a real kube-apiserver
make build         # binaries for amd64 and arm64 into bin/
make package       # image ghcr.io/gusraggio/harvester-vm-dns-controller:<branch>-head (or the git tag) for the host architecture; REPO sets the registry and namespace (default ghcr.io/gusraggio)
make ci            # validate, validate-ci, build and test
```

The image, `package/Dockerfile`, copies the static binary from `bin/` onto `registry.suse.com/bci/bci-busybox:16.1` and runs it as user 65532. It has no `RUN` step, so a buildx build for both platforms needs no emulation.

Regenerate the code with Go 1.26, for example `GOTOOLCHAIN=go1.26.4 go generate`, then run `go mod tidy`. A newer Go deletes most of the generated code without an error. `make validate-ci` runs both in the builder image and fails if they change a tracked file.

To run the controller from your host against the cluster in your kubeconfig:

```
make run-controller ARGS="--zone=vms.dc1.example.com --no-leader-election"
```

Check the chart and the alert rules:

```
helm template chart --namespace harvester-system --set zone=vms.dc1.example.com
test/chart/check.sh   # helm lint, schema rejections and checks of the render; needs helm, yq and jq, no cluster
test/promtool/run.sh  # the README rule block must equal test/promtool/rules.yaml; runs promtool test rules
```

The Helm chart in `chart/` is the development copy. The Go module path is `github.com/gusraggio/vm-dns-controller`.

The design, with its reasoning and open questions, is in [docs/design.md](docs/design.md).

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
