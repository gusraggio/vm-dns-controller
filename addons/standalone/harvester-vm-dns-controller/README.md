# harvester-vm-dns-controller

The harvester-vm-dns-controller add-on publishes an A record (and an AAAA record when Kube-OVN gives the VM an IPv6 address) named `<vm-name>.<namespace>.<zone>` for each opted-in virtual machine, through an [ExternalDNS](https://github.com/kubernetes-sigs/external-dns) `DNSEndpoint`.

It needs a DNS zone (`zone` value) and an ExternalDNS instance that the user installs and configures. See the [project README](https://github.com/gusraggio/vm-dns-controller#readme).

Set the zone in `spec.valuesContent` before enabling the add-on. Without it, the install fails with "zone is required".

```yaml
spec:
  enabled: true
  valuesContent: |
    zone: vms.dc1.example.com
```

## Limits

- The address of a NIC that no source knows is not published: a VLAN with external DHCP or an address set inside the guest, and no guest agent. Use the guest agent, Managed DHCP (the vm-dhcp add-on) or the static-ip source (`sources.staticIP`).
- A VM with only the pod network (management network, masquerade) gets no record.
- When the VMI (guest agent) is the only source, a restarting VM loses its record until the agent reports again, and the name returns NXDOMAIN if an ExternalDNS sync runs during the boot. A running VM can also lose it, for at least 10 s, when the guest drops its address while the agent reconnects (for example during an OS update) and a KubeVirt poll sees no address.
- Kube-OVN addresses need `spec.components.enableKeepVMIP: true` in the kubeovn-operator `Configuration` (`kube-system/kubeovn`), which is the default.

See the [project README](https://github.com/gusraggio/vm-dns-controller#limits) for all the limits.

## Required ExternalDNS configuration

The controller does not check the ExternalDNS configuration. Run an instance dedicated to the VM zone with:

- `--source=crd` and `--label-filter=dns.harvesterhci.io/managed-by=vm-dns-controller`
- `--policy=sync`, so that the records of deleted VMs are removed
- `--domain-filter=<zone>` and a `--txt-owner-id` that no other instance or cluster uses

See the [project README](https://github.com/gusraggio/vm-dns-controller#externaldns-configuration) for the full list.
