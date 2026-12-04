# harvester-vm-dns-controller

The harvester-vm-dns-controller add-on publishes an A and AAAA record for each opted-in virtual machine as an [ExternalDNS](https://github.com/kubernetes-sigs/external-dns) `DNSEndpoint`, named `<vm-name>.<namespace>.<zone>`.

It needs a DNS zone (`zone` value) and an ExternalDNS instance that the user installs and configures. See the [project README](https://github.com/gusraggio/vm-dns-controller#readme).

Set the zone in `spec.valuesContent` before enabling the add-on. Without it, the install fails with "zone is required".

```yaml
spec:
  enabled: true
  valuesContent: |
    zone: vms.dc1.example.com
```
