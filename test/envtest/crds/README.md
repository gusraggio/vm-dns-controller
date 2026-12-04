# CRDs for the envtest suite

- `dnsendpoints.externaldns.k8s.io.yaml`: copied unchanged from external-dns v0.24.0, `config/crd/standard/`.
- `virtualmachines.kubevirt.io.yaml`, `virtualmachineinstances.kubevirt.io.yaml`, `virtualmachinenetworkconfigs.network.harvesterhci.io.yaml`, `ips.kubeovn.io.yaml`, `configurations.kubeovn.io.yaml`: exported read-only from a Harvester v1.10.0-rc4 cluster (RKE2 v1.36.6), with `status` and the cluster-specific metadata removed.
