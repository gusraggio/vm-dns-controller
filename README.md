# vm-dns-controller

The VM DNS controller publishes a DNS name for each opted-in virtual machine on [Harvester](https://github.com/harvester/harvester). It writes an A record (and an AAAA record when Kube-OVN gives the VM an IPv6 address) as an [ExternalDNS](https://github.com/kubernetes-sigs/external-dns) `DNSEndpoint`. ExternalDNS, which you install and configure yourself, sends the records to your DNS provider.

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

The add-on is `experimental` and disabled by default. CI runs unit tests, envtest tests against a real kube-apiserver, and checks of the chart and the alert rules. What is missing is automated testing on a real Harvester cluster: moving to `preview` requires end-to-end tests on a Harvester cluster and a scale test with 1,000 and 10,000 running VMs.

The behavior on a real cluster was checked by hand, once, on a Harvester v1.10.0-rc4 test cluster with an earlier commit. A later smoke test there rechecked only the pod security settings, the memory limit, the Lease rule, the name length limits and the network join (see [docs/design.md](docs/design.md) §12). No automated test runs the controller under the chart RBAC, and CI has no cluster test suite.

CI publishes the controller image `ghcr.io/gusraggio/harvester-vm-dns-controller` (see [Install and configure](#install-and-configure)). The add-on and the chart are not published in any chart repository.

The chart requests 64Mi of memory and limits it to 768Mi, with no CPU limit. The controller caches every VM and VM instance in the cluster, opted in or not, and also the network configs, the Kube-OVN IPs and every `DNSEndpoint`. On the test cluster, peak memory (RSS) with halted VMs was 87 MiB at 1,000 VMs and 266 MiB at 10,000. A running VM adds a VM instance about the size of the VM. That cost is estimated, not measured: about 50 KiB per running VM, or 500 to 600 MiB at 10,000.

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

4. ExternalDNS publishes it.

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
- **PTR records with overlapping VPC IPs.** The controller writes no PTR records. If your ExternalDNS derives them (for example with `--create-ptr`), two VMs in different VPCs with the same IP create conflicting PTR records in the same reverse zone. Do not include the reverse zones of VPC CIDRs in that ExternalDNS instance, or do not use `--create-ptr` when VPCs have overlapping CIDRs.
- **Name conflicts.** If another `DNSEndpoint` that carries the managed-by label already publishes the name, the controller neither takes it over nor releases a name it already holds. It emits `DNSNameConflict` and checks again after 5 minutes. If `vm-<name>` exists and the controller does not own it (created by hand, label removed, or orphaned), the controller does not touch it and emits `DNSEndpointNotOwned`.
- **Not supported:** per-VM names or TTLs, wildcards, per-namespace zones, manual records, CNAME, TXT and SRV records, and several active replicas.

## Install and configure

The chart is not published in any chart repository, so install it directly (below). `addons/standalone/harvester-vm-dns-controller/` holds an add-on definition in the format of the Harvester standalone add-ons; it works only where its chart repository serves the chart.

With the add-on, set the zone in `valuesContent` when you enable it. The zone is required and has no default, so the install fails with "zone is required" without one.

```
kubectl -n harvester-system patch addon harvester-vm-dns-controller --type merge \
  -p '{"spec":{"enabled":true,"valuesContent":"zone: vms.dc1.example.com"}}'
```

To install the chart directly:

```
helm upgrade --install harvester-vm-dns-controller ./chart \
  --namespace harvester-system --create-namespace \
  --set zone=vms.dc1.example.com
```

The default image is `ghcr.io/gusraggio/harvester-vm-dns-controller:main-head`, for amd64 and arm64. CI publishes it after every job passes: `main-head` from the latest push to `main` (a newer push cancels the older run), and a tag of the same name from each `v*` git tag. Pull requests and forks never publish. Set `image.tag` to a git tag to pin a release.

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

The controller starts without the ExternalDNS `DNSEndpoint` CRD but reports not ready (`/readyz` returns 503) until the CRD exists. It does not install ExternalDNS or the CRD. The chart ships no CRDs and no `ServiceMonitor`.

| Chart value | Flag or environment variable | Default | Effect |
|---|---|---|---|
| `zone` | `--zone` or `VMDNS_ZONE` | None, required | Zone of every name. ASCII labels that are DNS-1123 labels once lowercased, with an optional trailing dot, at most 244 characters (the chart counts the dot). An `xn--` label must be valid IDNA |
| `recordTTL` | `--record-ttl` | `300` | `recordTTL` in seconds of every endpoint, 1 to 2147483647 |
| `sources.staticIP` | `--static-ip-source` | `false` | Also read the `static-ip.harvesterhci.io/<nic>` annotations |
| `debug` | `--debug` | `false` | Debug log level |
| `image.repository`, `image.tag` | | `ghcr.io/gusraggio/harvester-vm-dns-controller`, `main-head` | Controller image (see above). The tag defaults to the chart `appVersion` when empty |
| `resources`, `nodeSelector`, `tolerations`, `affinity` | | requests `10m` CPU and `64Mi` memory, a `768Mi` memory limit and no CPU limit | Standard pod settings |
| `service.metricsPort` | `--http-address` | `8080` | Port of `/healthz`, `/readyz` and `/metrics` |

The chart sets the flags above. Two flags have no chart value: `--no-leader-election` (development only) and `--kubeconfig` (default: `$KUBECONFIG` or `~/.kube/config`, falling back to the in-cluster configuration).

The pod runs as user 65532 with no privilege escalation, all capabilities dropped, a read-only root filesystem and the `RuntimeDefault` seccomp profile. The image also runs as user 65532 when nothing sets one. The ServiceAccount does not auto-mount its token, and only the controller pod mounts it. The pod has one replica and uses leader election through a `Lease` named `vm-dns-controller` in `kube-system`. The liveness probe is `/healthz`. The readiness probe is `/readyz`, which only checks that the `DNSEndpoint` API is served and never depends on the lease.

## ExternalDNS configuration

The controller does not check your ExternalDNS configuration. A wrong one can publish the wrong records or leave old ones, so check each item:

- Use `--source=crd` and `--label-filter=dns.harvesterhci.io/managed-by=vm-dns-controller`. Without the filter, any `DNSEndpoint` with the same name, type and TTL is silently merged with ours.
- Run an instance dedicated to the VM zone. `--label-filter` is one flag per instance and applies to all its sources, `Service` included. One instance with `--source=service` would stop publishing the Services that do not carry our label.
- Set `--domain-filter=<zone>` and a `--txt-owner-id` specific to this instance. Use a different owner ID per instance and per cluster, and one zone per cluster, so that two clusters do not overwrite each other.
- Leave `--txt-prefix` and `--txt-suffix` unset. The limits of 58 characters for the VM name and 248 for the name leave room only for the default TXT record name `<type>-<name>`. ExternalDNS writes the affix around the first label, so with one the TXT name of the longest names is too long, and ExternalDNS never updates or deletes those records.
- Set `--policy=sync`, so that records of deleted VMs are removed. `--policy` has no default, and with `upsert-only` old records remain.
- With the rfc2136 provider (BIND, Active Directory), set `--rfc2136-axfr`. Without it ExternalDNS cannot list the zone, so it never updates or deletes records, whatever the policy.
- For PTR records, set `--create-ptr`, add `PTR` to `--managed-record-types` next to `A` and `AAAA`, and add the reverse zone to `--domain-filter` and, for rfc2136, as another `--rfc2136-zone`.
- Use ExternalDNS v0.24.0 or later, whose CRD validation the controller output is tested against. When you upgrade ExternalDNS, reapply the CRD by hand, because Helm does not upgrade CRDs.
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

## Disable, uninstall and clean up

Helm deletes only what it installed. The `DNSEndpoint` objects stay after you disable the add-on, and ExternalDNS keeps publishing them. There are two exits.

**Disconnect.** Disable the add-on and leave the objects. The records keep resolving, and nothing applies address changes or new opt-ins any more. Deleting a VM still removes its record (with `--policy=sync`), because the garbage collector deletes its `DNSEndpoint` through the owner reference. Deleting a VM or a namespace still completes, because the controller adds no finalizers.

**Uninstall.** Disable the add-on and wait until its pod is gone. Then delete every managed `DNSEndpoint` and repeat until none is left. With ExternalDNS `--policy=sync`, ExternalDNS then deletes the records.

```
while [ "$(kubectl get dnsendpoints -A -l dns.harvesterhci.io/managed-by=vm-dns-controller --no-headers | wc -l)" -gt 0 ]; do
  kubectl delete dnsendpoints -A -l dns.harvesterhci.io/managed-by=vm-dns-controller --wait=false
  sleep 5
done
```

The leader-election Lease `kube-system/vm-dns-controller` also stays. It is harmless; delete it with `kubectl -n kube-system delete lease vm-dns-controller` if you do not reinstall.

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

For record counts, use the metrics of the ExternalDNS instance dedicated to the VM zone: `external_dns_source_records{record_type}` (values `a` and `aaaa`) counts what the labeled `DNSEndpoint` objects request, and `external_dns_controller_verified_records{record_type}` counts the records also found in the zone.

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

The rules below are not part of the chart. They assume the scrape job is named `harvester-vm-dns-controller` (the `Service` name) and that kube-state-metrics runs. Adjust the `job` label if you scrape under another name. The restart threshold is an example. They are tested with `promtool test rules` (see `test/promtool/`).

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
