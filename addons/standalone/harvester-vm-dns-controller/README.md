# harvester-vm-dns-controller

The harvester-vm-dns-controller add-on publishes an A record (and an AAAA record when Kube-OVN gives the VM an IPv6 address) named `<vm-name>.<namespace>.<zone>` for each opted-in virtual machine, through an [ExternalDNS](https://github.com/kubernetes-sigs/external-dns) `DNSEndpoint`.

It needs a DNS zone (`zone` value) and ExternalDNS. The add-on can install a dedicated ExternalDNS instance (`externalDNS.enabled: true`), or you bring your own (the default). See the [project README](https://github.com/gusraggio/vm-dns-controller#readme).

If the CRD `dnsendpoints.externaldns.k8s.io` already exists, see [The DNSEndpoint CRD](https://github.com/gusraggio/vm-dns-controller#the-dnsendpoint-crd) first. Create the credentials Secret of your DNS provider in `harvester-system`, then set the values in `spec.valuesContent` when you enable the add-on. For BIND with a TSIG key:

```
kubectl -n harvester-system create secret generic harvester-vm-dns-controller-credentials \
  --from-literal=EXTERNAL_DNS_RFC2136_TSIG_SECRET='<the secret of the TSIG key>'
```

```yaml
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

With your own ExternalDNS, `valuesContent` is only `zone: vms.dc1.example.com`.

The Harvester UI shows only enable and disable for this add-on. Set the values with **Edit YAML** or `kubectl patch`.

A missing value fails the install, for example with "zone is required", and the add-on ends in `OperationFailed`. Values saved after that are ignored: disable the add-on, wait until its status is `AddonDisabled`, fix the values and enable it again. See [When the add-on shows OperationFailed](https://github.com/gusraggio/vm-dns-controller#when-the-add-on-shows-operationfailed).

## DNS provider

The chart configures `rfc2136` (BIND with TSIG, Active Directory with GSS-TSIG, or unsigned updates), `pdns`, `aws`, `cloudflare`, `azure` and `google`. rfc2136 with TSIG (BIND) was tested on Harvester v1.10.0, and PowerDNS on k3s. Active Directory, unsigned updates and the cloud providers are untested. The credentials go in the Secret, never in `valuesContent`. If the Secret is missing, the ExternalDNS pod stays in `ContainerCreating` with `FailedMount` events while the add-on reports success.

`externalDNS.txtOwnerId` is required. Use one per cluster and keep it: ExternalDNS deletes the records of its owner that no `DNSEndpoint` asks for, and skips the records of other owners.

See the [project README](https://github.com/gusraggio/vm-dns-controller#externaldns-configuration) for each provider, parent zones and moving from your own ExternalDNS.

## Bring your own ExternalDNS

The controller does not check the ExternalDNS configuration. Run an instance dedicated to the VM zone with:

- `--source=crd` and `--label-filter=dns.harvesterhci.io/managed-by=vm-dns-controller`
- `--policy=sync`, so that the records of deleted VMs are removed
- `--domain-filter=<zone>` and a `--txt-owner-id` that no other instance or cluster uses

See the [project README](https://github.com/gusraggio/vm-dns-controller#bring-your-own-externaldns) for the full list.

## Disable

Disabling the add-on removes the controller and the bundled ExternalDNS. The `DNSEndpoint` objects, the CRD and the Secret stay. With the bundled ExternalDNS, the records stay in DNS with nothing updating or deleting them, and enabling the add-on again with the same values resumes where it left off. With your own ExternalDNS, the records keep resolving, and deleting a VM still removes its record. To remove the records, clean up before you disable: see the [project README](https://github.com/gusraggio/vm-dns-controller#disable-uninstall-and-clean-up).

Never delete the `dnsendpoints.externaldns.k8s.io` CRD while an ExternalDNS runs: that deletes every `DNSEndpoint`, and ExternalDNS then deletes all the records.

## Upgrade and air-gap

- From 0.1.x, patch `spec.repo` and `spec.version` of the add-on; do not apply `addon.yaml` again, which would erase `valuesContent`. If `valuesContent` pins `image.tag`, update it in the same patch. Helm does not install the CRD on an upgrade: create it if it is missing. See [Upgrading from 0.1.x](https://github.com/gusraggio/vm-dns-controller#upgrading-from-01x).
- Without internet access, serve the chart from an internal HTTP chart repository set in `spec.repo`, and mirror the two images. See [Air-gapped install](https://github.com/gusraggio/vm-dns-controller#air-gapped-install).

## Limits

- The address of a NIC that no source knows is not published: a VLAN with external DHCP or an address set inside the guest, and no guest agent. Use the guest agent, Managed DHCP (the vm-dhcp add-on) or the static-ip source (`sources.staticIP`).
- A VM with only the pod network (management network, masquerade) gets no record.
- When the VMI (guest agent) is the only source, a restarting VM loses its record until the agent reports again, and the name returns NXDOMAIN if an ExternalDNS sync runs during the boot. A running VM can also lose it, for at least 10 s, when the guest drops its address while the agent reconnects (for example during an OS update) and a KubeVirt poll sees no address.
- Kube-OVN addresses need `spec.components.enableKeepVMIP: true` in the kubeovn-operator `Configuration` (`kube-system/kubeovn`), which is the default.

See the [project README](https://github.com/gusraggio/vm-dns-controller#limits) for all the limits.
