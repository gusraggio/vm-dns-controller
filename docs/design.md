# VM-DNS controller for Harvester: design

Status: implemented, add-on stage `experimental`. v0.1.x (2026-12-04, branch `release-0.1`) is the controller alone; v0.2.0, in development on `main`, adds to the chart an optional ExternalDNS instance dedicated to the controller. The repo implements this design, and CI runs its unit, envtest, chart and alert-rule tests. Cluster behavior was checked by hand on test clusters ([Lab], §12).

Each departure from a common controller practice carries the marker **Deviation** with its reason (summary in §14.2). Evidence: [Code] repo@commit path:lines, [Doc] URL, [Lab] measured on a single-node, nested Harvester v1.10.0-rc4 test cluster (a 16 vCPU node, 2 vCPU guests) with Managed DHCP and Kube-OVN enabled, or, for the bundled ExternalDNS, on the Harvester v1.10.0 cluster and the k3s runs described in §12, one run unless stated, so every [Lab] timing comes from nested guests, [Inference]. Commits read: harvester/harvester@e8653cce7 (local master, 2026-12-01; vendors wrangler v3.3.5, lasso v0.2.5, kube-ovn v1.14.10 and kubevirt.io/api v1.9.0, go.mod:19,84,100,109,146) and harvester/vm-dhcp-controller@a04e7de. Other citations name their commit inline or in the section where they first appear.

## 0. Fixed decisions

| # | Decision (not reopened) | Where it applies |
|---|---|---|
| F1 | New standalone add-on, with its own repo (`gusraggio/vm-dns-controller`, outside the harvester org), `stage: experimental` and `enabled: false` | §3 |
| F2 | The output is the ExternalDNS `DNSEndpoint` (`externaldns.k8s.io/v1alpha1`) | It is the only type written (§9) |
| F3 | The add-on can install and configure an ExternalDNS instance dedicated to the controller; bringing your own (BYO) stays possible | `externalDNS.enabled`, `false` by default, deploys ExternalDNS with the critical flags fixed by the chart. The chart ships the DNSEndpoint CRD in both modes. With BYO, the README requires a configuration (§11.3) |
| F4 | No DNS server of our own | The controller never talks to a DNS server |
| F5 | A VM's record exists while the VM has an IP from some source | Lifecycle in §6.3 |
| F6 | The controller does not handle LBs, neither in the MVP nor as a stage-2 extension. VM LBs stay with the Service + ExternalDNS (`--source=service`, name of choice with load-balancer-harvester#249); guest cluster LBs stay with the guest's ExternalDNS | §2 |

Two more decisions are also treated as fixed: wrangler v3 + lasso, and the name `<name>.<namespace>.<zone>`.

## 1. Summary

1. One controller with wrangler v3 and lasso, and a single queue keyed by the VirtualMachine `ns/name`. Events from VMI, vmnetcfg, `ips.kubeovn.io` and DNSEndpoint only enqueue VM keys.
2. To opt in, the VM carries the label `dns.harvesterhci.io/register: "true"` in its metadata.
3. Each VM has exactly one name, `<metadata.name>.<namespace>.<zone>`, with one zone per cluster. If the VM name is not a DNS-1123 label of at most 58 characters, it is rejected with a Warning instead of being sanitized. There are no overrides.
4. That mapping is injective: two of our objects never claim the same FQDN. So the design needs no claims index, no total order, no moderate-delay waits and no fan-out. Only conflicts with foreign objects remain, and their rule is "never take, never release". Two scheduled waits remain: `ConflictRecheck` for a foreign claim and `AgentGrace` for N17 (§7.3).
5. The output is a DNSEndpoint `vm-<name>` in the VM's namespace. It carries the label `dns.harvesterhci.io/managed-by=vm-dns-controller` and a controller ownerRef to the VM. It has only A and AAAA records. The controller never writes status.
6. IPs are taken per Multus NIC, with this precedence: vmnetcfg, then `ips.kubeovn.io`, then the VMI (IPv4 only), and last the `static-ip` annotation (off by default).
7. When the VM is deleted, the reconcile deletes the record as soon as it sees the `deletionTimestamp`: KubeVirt and core retain every VM with finalizers, so almost every deletion goes through that state [Code] kubevirt@c3d19093 pkg/virt-controller/watch/vm/vm.go:3259-3277. The GC deletes it through the ownerRef only if the controller is down or the VM disappears earlier. With `--cascade=orphan` nobody deletes it, and it stays orphaned on purpose (§8.2). In every other case (no IP, no opt-in) the reconcile deletes it. There are no finalizers and no `OnRemove`.
8. All decisions live in a pure core, `dns.Decide(Config, Inputs) Result`. The shell reads caches and makes at most one write per pass.
9. LBs are out of scope. VM-type LBs are named with load-balancer-harvester#249 plus `--source=service`, and guest cluster LBs with the guest's own ExternalDNS.
10. Notices are a Warning on the VM when its state changes, and gauges without per-VM labels (also for orphaned DNSEndpoints). N17 is reported after a grace period, and only if the VMI never saw an agent.

## Gap identifiers

The document uses short codes for known gaps and topics.

| Code | Meaning in this document |
|---|---|
| N1 | Address selection: which IP sources apply to a VM NIC, and their fixed precedence (§6.4) |
| N6 | An admission webhook or zone CRD that would check namespace-to-suffix assignments. This design has none (§2.3, §13) |
| N8 | The support bundle should have the VM namespaces added to `support-bundle-namespaces` (§3) |
| N17 | A NIC on a VLAN with external DHCP or a static IP and no guest agent. No source has the address, so it cannot be resolved, only reported (§10.3) |
| N18 | Load balancers of guest clusters. Harvester has no Service for them, and the guest's own ExternalDNS names them (§2.2) |
| N20 | Restoring or cloning a VM (§13) |
| N21 | RBAC on `dnsendpoints`: whoever can create DNSEndpoints with our label publishes what they want (§7.3, §13) |
| N27 | Manual records and the CNAME, TXT and SRV record types (§2.3) |
| N28 | One zone per cluster and a distinct `--txt-owner-id` per ExternalDNS instance (`externalDNS.txtOwnerId`, required with the bundled instance), so that two clusters do not collide silently (§7.2, §11.3, §13) |

## 2. Scope and non-goals

### 2.1 Scope
- A and AAAA records for opted-in VMs, from four IP sources (§6.4).
- Conflicts with foreign objects, cleanup, events, metrics, RBAC, chart, add-on directory and tests.

### 2.2 LoadBalancers are out of scope

| Case | Decision | Reason |
|---|---|---|
| LB `workloadType: vm` | Out. It is named by https://github.com/harvester/load-balancer-harvester/pull/249 (`spec.serviceTemplate`, open) and ExternalDNS with `--source=service` | A second path would give the same LB name two owners. ExternalDNS neither merges different sources nor warns: `multiSource` concatenates and the planner keeps only one of them [Code] kubernetes-sigs/external-dns@c40894ac source/wrappers/multisource.go:38-51, plan/conflict.go:39-56. The maintainer review on that PR chose the Service path: "Let's start from the simplified solution" (https://github.com/harvester/load-balancer-harvester/pull/249#issuecomment-7351857255) |
| Guest cluster LB (N18) | Out | Harvester has no Service for these LBs. The guest cluster owns the Service, the hostname and almost always the zone, and its own ExternalDNS names them (KB https://github.com/harvester/harvesterhci.io/pull/124) |

- **What this saves:** the second controller, the `lb-` prefix, the ranking across kinds (an open decision), the LB cache and RBAC, and the question of VIPs on VLAN (https://github.com/harvester/harvester/issues/9479).
- **Cost:** the two paths do not see each other; an LB hostname inside the VM zone would collide without notice. Configuration prevents it (§11.3). If #249 does not land, LBs stay with the KB (annotations on the Service), also outside this add-on.

### 2.3 MVP non-goals
- LBs (2.2), including N18. Name overrides (annotation or `spec.hostname`), wildcards, per-VM TTL, per-namespace or per-network zones, per-NIC names, NIC selection.
- Manual records, CNAME, TXT and SRV (N27). PTR: ExternalDNS derives them (the global `--create-ptr`), with the limit of overlapping VPC IPs (§6.4).
- AAAA from the guest agent: SLAAC temporary addresses rotate.
- Keeping the last IP while a running VMI reports none: it contradicts F5; it is the first option to revisit if reports arrive (§13). It would not cover a restart, whose VMI goes away.
- Per-namespace opt-in or opt-in by default. Admission webhook or zone CRD (N6): names are confined by construction and there is nothing to admit (§7.1).
- Status, conditions or annotations as an error channel. A UI in this repo: a standalone Harvester cannot load third-party UI plugins, so the add-on page belongs in harvester-ui-extension (§13). A DNS server of our own; talking to DNS.
- With the bundled ExternalDNS: PTR records, several DNS servers, webhook providers (they need a sidecar), a configurable `--policy` and `--events`.
- Learning IPs without an agent. Sharing a zone between clusters; several active replicas.
- Adding at runtime the cache of a CRD that appears later: the process restarts (§5.1).

## 3. Repo and add-on layout

The repo is `github.com/gusraggio/vm-dns-controller`, Apache-2.0. It copies the vm-dhcp-controller layout: `cmd/controller`, `pkg/config` and `pkg/controller/setup.go` with `RegisterFuncList` [Code] harvester/vm-dhcp-controller@a04e7de pkg/controller/setup.go:14-18, cmd/controller/run.go:80.

```
cmd/controller/{main.go,root.go,run.go}    cobra flags, rest.Config, discovery gate, HTTP, leader.RunOrDie
pkg/apis/externaldns.k8s.io/v1alpha1/      FULL COPY: DNSEndpoint, Spec, Status, Endpoint and the types of their fields (Apache-2.0 + NOTICE)
pkg/apis/network.harvesterhci.io/v1alpha1/ READ-ONLY mirror of VirtualMachineNetworkConfig (only the fields that are read)
pkg/apis/kubeovn.io/v1/                    READ-ONLY mirror of IP (cluster-scoped)
pkg/codegen/{main.go,cleanup/}             wrangler controllergen: kubevirt.io/v1 VM and VMI, plus the three groups above
pkg/generated/...                          generated controllers, caches and clients
pkg/config/{context.go,discovery.go}       Management (factories, NewRecorder, Register, Start) and discovery
pkg/controller/setup.go                    RegisterFuncList = {vm.Register}
pkg/controller/vm/{controller.go,resolve.go,*_test.go}  the only controller (I/O shell)
pkg/dns/{types.go,decide.go,name.go,address.go,endpoint.go,ownership.go,*_test.go}  pure core
pkg/metrics/{metrics.go,collector.go}      per-key state, event gate, vmdns_* collectors
pkg/server/http.go                         /healthz, /readyz, /metrics
pkg/util/{fakeclient,fakecontroller}/      test adapters for the generated clients and caches, and a VM controller double
generate.go                                go generate entry point (pkg/codegen)
chart/                                     development copy of the Helm chart
test/envtest/                              envtest suite against a real kube-apiserver
test/chart/check.sh, test/promtool/        chart check and alert rule tests, without a cluster
test/fixtures/v1.10.0-rc4/                 VM, VMI, vmnetcfg and IP objects exported from Harvester
```

- **No Harvester module imports.** Neither `github.com/harvester/harvester` nor `vm-dhcp-controller`: the two keys used are local constants (`harvesterhci.io/mac-address` and the `static-ip.harvesterhci.io` prefix) [Code] harvester@e8653cce7 pkg/util/constants.go:49,281. Importing vm-dhcp pulls the harvester graph, whose `replace` directives do not apply to dependents; importing kube-ovn pulls a large module (core pins v1.14.10, go.mod:84). The mirrors are safe because they are never written: the PUT with a partial type in https://github.com/harvester/harvester/issues/12495 affects only writes.
- **DNSEndpoint types copied, not imported.** Importing external-dns raises client-go to v0.37 through MVS.
- **Harvester master/v1.10 versions:** wrangler v3.3.5, lasso v0.2.5, client-go v0.34.2 and kubevirt.io/api v1.9.0 [Code] harvester@e8653cce7 go.mod:32,100,109,146. Harvester replaces every k8s.io staging module with v0.34.2 (go.mod:27-57). This repo does the same for the staging modules in its graph: api, apiextensions-apiserver, apimachinery, apiserver, client-go, code-generator, component-base, kms and kube-aggregator.
- **Pure core boundary.** golangci-lint carries a `depguard` rule: `pkg/dns` cannot import `k8s.io/client-go`, `github.com/rancher/*` or `github.com/sirupsen/logrus`. So the boundary is checked at build time.

**Add-on directory.** It follows the format of [Code] harvester@e8653cce7 addons/README.md:12-38.
- `addons/standalone/harvester-vm-dns-controller/metadata.yaml`: `name: harvester-vm-dns-controller`, `namespace: harvester-system`, `stage: experimental`.
- `addon.yaml`: `kind: Addon`, `spec.enabled: false`, `repo: https://gusraggio.github.io/vm-dns-controller`, `chart: harvester-vm-dns-controller`, `version: 0.0.0-dev` and `valuesContent: ""`. `0.0.0-dev` matches `chart/Chart.yaml` between releases; on a `v*` tag both carry the tag version without the `v`, and CI checks it. `version` is mandatory: `AddonSpec.Version` has no omitempty [Code] harvester@e8653cce7 pkg/apis/harvesterhci.io/v1beta1/addon.go:48, and every standalone `addon.yaml` has it (for example addons/standalone/harvester-csi-driver-lvm/addon.yaml).
  - The generator derives the `addon.harvesterhci.io/experimental` label from `metadata.yaml`. If it is written by hand with another value, CI fails (README.md:38).
  - Without `zone`, the install fails visibly because the chart uses `required`. A `required` or schema failure fails the Helm job: the Addon shows InProgress while the job retries (`BackOffLimit` 5, about 3 minutes) and the Harvester webhook rejects every edit, then OperationFailed. From there an edit of `valuesContent` is accepted and ignored; only disable, fix and enable recovers [Lab] (§12). Each `required` value of the bundled ExternalDNS is another way into that state, so `externalDNS.credentials.secretName` has a default: a missing Secret shows on the pod instead (see the chart below).
- `README.md`: a BIND example with its Secret, the providers, the required owner ID, the BYO flags (`--source=crd`, `--label-filter`, `--policy=sync`, `--domain-filter` and a dedicated `--txt-owner-id`), what disabling leaves, the upgrade from 0.1.x, the air-gap steps, and the main limits (a NIC that no source knows, N17; a VM with only the pod network; the gaps when the VMI is the only source; Kube-OVN needs `enableKeepVMIP`). It links to the project README for the rest.
- The project `README.md` holds the full list: status and limits per source (N17 first; the Kube-OVN source requires `enableKeepVMIP`; a vmnetcfg with a non-canonical MAC is ignored, §6.4); **a VM that has only the pod network (management, masquerade) is not registered** and stays in `no_ip_source` with "no interface on a VM network" (§10.3); after disabling vm-dhcp or uninstalling Kube-OVN, delete the vmnetcfg or `ips.kubeovn.io` objects that remain (§8.2); union of addresses from several NICs; the VMI source contributes only IPv4; gaps with the VMI as the only source (restarts, and a guest that drops its address); lifecycle table (§6.3); the ExternalDNS configuration (§11.3): values, owner ID, credentials Secret, one example per provider, parent zones, the CRD per Helm version, the move from BYO to the bundled instance and the BYO flags; upgrading from 0.1.x, the OperationFailed exit and the air-gapped install; RBAC advice on `dnsendpoints` (N21) and the ExternalDNS role (§11.1); PTR with overlapping VPC IPs (§6.4); disabling and cleanup in each mode (§8.2); deletion with `--cascade=orphan`: the DNSEndpoint stays orphaned and published, blocks a new VM with that name (C1) and is deleted by hand with the command in §8.2, with the `orphaned` alert (§10.2); support bundle: add the VM namespaces to `support-bundle-namespaces` (N8).

**Chart**, developed in `chart/`.
- Deployment (1 replica, `harvester-system`), ServiceAccount, ClusterRole and Binding, Role and Binding for the Lease in kube-system, metrics Service, and the DNSEndpoint CRD in `crds/` (the v0.24.0 copy, equal to `test/envtest/crds/` except for the controller-gen annotation, which `test/chart/check.sh` checks). No ServiceMonitor. `values.schema.json` validates the zone format and length (at most 244 characters, a trailing dot included) and the TTL range. The template renders `--record-ttl` with `int64`, because a values file, as the add-on `valuesContent` is, parses numbers as float64.
- Restricted pod (runAsNonRoot as user 65532, no privilege escalation, read-only root filesystem, seccomp RuntimeDefault, drop ALL). The ServiceAccount sets `automountServiceAccountToken: false` and the pod sets it to `true`, so only this pod, which has one container, gets the token.
- Probes: liveness `/healthz` (the process is alive); readiness `/readyz` (the DNSEndpoint API is served; it never depends on the Lease).
- Resources: requests `10m` CPU and `64Mi` memory, a `768Mi` memory limit and no CPU limit, from the first scale run (§12). [Lab] The container uses about 30 MiB at idle with 5 VMs, and its cgroup memory peaked at 49 MiB after a restart with 1,000 halted VMs; RSS is higher because it also counts the binary's file-backed pages. So the 64Mi request covers small clusters, and larger ones should raise it. [Lab] Peak RSS with halted VMs was 87 MiB at 1,000 VMs and 266 MiB at 10,000, about 20 KiB per VM over a base of about 65 MiB. Every VM and VMI in the cluster is cached, opted in or not, and on the test cluster a VMI is about the size of its VM (9.6 KB and 9.5 KB). A running VM is therefore estimated at about 50 KiB, and 10,000 running VMs at 500 to 600 MiB [Inference]. 768Mi leaves room above that estimate, and a limit reserves no node memory. No CPU limit: during the bulk loads the controller used about 0.1 CPU (0.25 at peak) at the client rate limit [Lab], and a CPU limit would throttle it. Running VMs and repeated runs are still to be measured (§12).

**ExternalDNS in the chart** (`externalDNS.enabled`, `false` by default). The chart has its own templates for it, not the upstream chart as a subchart (§14.1).
- Deployment `<fullname>-external-dns`, with 1 replica and `strategy: Recreate`, because ExternalDNS has no leader election. Its own ServiceAccount, ClusterRole and Binding (§11.1), and with GSS-TSIG a ConfigMap with `krb5.conf` (the realm, and the host as its KDC) mounted at `/etc/krb5.conf`. The pod reuses the controller's pod and container security settings and its token pattern. Its own `app.kubernetes.io/name` keeps the controller's metrics Service from selecting it; the controller selector does not change, because it is immutable. Liveness `/healthz` on port 7979. Resources: requests `10m` CPU and `48Mi` memory, a `256Mi` memory limit and no CPU limit, starting values that are not measured yet.
- Flags: §11.3. The template writes the fixed flags and no value changes them. `extraArgs` cannot carry a flag that the chart sets for the selected provider: kingpin rejects a repeated flag, and ExternalDNS would crash loop while the Addon reports success. Nor can it widen what is read or published, add `--events`, move the liveness endpoint, exit after one sync or load arguments from a file. The render fails with "externalDNS.extraArgs: ... is set or blocked by the chart".
- Credentials: an existing Secret in the release namespace (`harvester-system`), never created by the chart and never in `valuesContent`: the Addon copies `valuesContent` into the HelmChart, and Helm keeps it in the release Secret [Code] harvester/harvester@3d1b62c10 pkg/controller/master/addon/common.go:63-81. The whole Secret is loaded with `envFrom` and mounted read-only at `/etc/external-dns/credentials`; each key is an ExternalDNS environment variable (`EXTERNAL_DNS_<FLAG>`, `CF_API_TOKEN`, ...) or a file (`azure.json`, `credentials.json`), and the chart maps none. Neither is optional: without the Secret the pod stays in `ContainerCreating` with `FailedMount` events while the Addon reports success, because klipper-helm runs install and upgrade without `--wait` [Lab]. In kingpin a flag on the command line wins over its environment variable, so a key cannot change a fixed flag; it can add one that the chart does not pass (§13). ExternalDNS reads the Secret only at start, so `externalDNS.credentials.revision` is a pod annotation that restarts it.
- Validation: `values.schema.json` checks the ExternalDNS values only when it is enabled: the provider enum (in-tree providers of v0.24.0 without `webhook`, `inmemory`, `aws-sd` and `pihole`), the `txtOwnerId` pattern, the required values of each provider, a GSS-TSIG host that is an FQDN and not an IP, and an uppercase Kerberos realm. The template repeats each `required` with a clear message, for a render without the schema, and fails on a domain filter that is neither `zone` nor a parent of it.
- **CRD.** `crds/` cannot be conditional, so both modes install it. Helm applies `crds/` only on install, and disabling and enabling the Addon is an install. Helm 3 skips a CRD that exists. Helm 4 applies it server-side even when it exists, without forcing conflicts: if another field manager applied different values, the install fails [Lab] (§12). Harvester v1.10.0 runs the add-on job with Helm 4 (klipper-helm v0.14.2, Helm v4.3.3) [Lab]. A failed install still creates the CRD, because Helm applies `crds/` before it renders the templates [Lab]. An upgrade applies `crds/` in neither version, so the README gives the command that creates a missing CRD after an upgrade from 0.1.x.

**Repo.** LICENSE and NOTICE (external-dns v0.24.0 types and CRD); a BuildKit multi-stage `Dockerfile` (builder `registry.suse.com/bci/golang:1.26`, which is not shipped), `scripts/` and a Makefile like vm-dhcp; the runtime image `package/Dockerfile`, which copies the static binary (`CGO_ENABLED=0`) onto `registry.suse.com/bci/bci-busybox:16.1`, the smallest BCI, with OCI labels (source, description, license, and the version from the `VERSION` build argument) and `USER 65532:65532`. It has no `RUN` step, so both architectures build without emulation, and another architecture fails because its binary does not exist. CI (`.github/workflows/ci.yml`) runs golangci-lint (depguard, and gci for the import groups), the grep of §12, `validate-ci` (`go generate` and `go mod tidy` in the builder image must leave the tracked files unchanged), `go test ./...`, envtest, the chart check with Helm 3 (v3.19.5) and Helm 4 (v4.1.4, and v4.3.3, the Helm of Harvester v1.10.0), and the alert rule tests. It also builds the amd64/arm64 image and fails unless the image user is 65532:65532. After all those jobs pass, the `publish` job pushes the amd64/arm64 image `ghcr.io/gusraggio/harvester-vm-dns-controller` with the workflow token: `main-head` from a push to `main`, and the tag name from a `v*` tag. A newer push to the same ref cancels an older run that is still going; re-running an old `main` run by hand can still move `main-head` back. Pull requests and forks never publish, and only that job can write packages. There is no cluster test job (§12). On a `v*` tag, CI first checks that the `version` of `chart/Chart.yaml` and the `spec.version` of `addon.yaml` are the tag without the `v`, and that the chart deploys the image of the tag. After `publish`, the `publish-chart` job packages the chart and merges it into the `index.yaml` of the `gh-pages` branch, which GitHub Pages serves at `https://gusraggio.github.io/vm-dns-controller`; a published version is never replaced. The first tag that publishes the chart is `v0.2.0`. Three choices follow Harvester on purpose: the `Copyright YEAR SUSE, LLC.` boilerplate of the generated files (as in vm-dhcp), the chart `version: 0.0.0-dev` between releases, with `appVersion` the last release (as harvester/charts@14d4d29 charts/harvester-vm-dhcp-controller/Chart.yaml), and the default image tag `main-head` (as `rancher/harvester-vm-dhcp-controller:main-head`).

**Leaving experimental.** It requires end-to-end tests on a Harvester cluster and the scale test (§12). **Deviation:** the common practice puts both under testing and packaging without distinguishing the stage; here they are not requirements of the experimental MVP. Reason: the add-ons HEP defines `experimental` as "roughly implemented end-to-end, without sufficient test-case coverage", and `preview` as "partial test coverage" [Code] harvester@e8653cce7 enhancements/20260818-addon-repository-consolidation.md:121-125. The safety part that the e2e covers (disable, then delete VM and namespace) was run by hand on a test cluster [Lab] (§12), but no automated test covers it yet. Both, with an automated check of that case (#12425), are requirements to move to preview.

## 4. Key types and signatures

```go
// pkg/dns: pure core. No clients, caches, clock, logs or randomness.
package dns

const (
	OptInLabel               = "dns.harvesterhci.io/register"   // "true" on the VirtualMachine
	ManagedLabel             = "dns.harvesterhci.io/managed-by" // on every DNSEndpoint we write
	ManagedValue             = "vm-dns-controller"
	ObjectPrefix             = "vm-"
	MACAnnotation            = "harvesterhci.io/mac-address" // JSON nic->mac, written by core
	StaticIPAnnotationPrefix = "static-ip.harvesterhci.io/"
)

type Config struct {
	Zone            string        // lowercase, no trailing dot; validated with NormalizeZone at startup
	TTL             int64         // seconds; always written
	StaticIPSource  bool          // enables source 4
	AgentGrace      time.Duration // N17: how long AgentConnected may be missing with the VMI in Running
	ConflictRecheck time.Duration // how often to look again at whether a foreign claim blocks or shares the name
}

type Inputs struct {
	VM        *kubevirtv1.VirtualMachine                   // never nil
	VMI       *kubevirtv1.VirtualMachineInstance           // nil if the VM is stopped
	NetCfg    *networkv1alpha1.VirtualMachineNetworkConfig // nil if it does not exist or if the CRD is not served
	OVNIPs    []*kubeovnv1.IP                              // IPs whose spec.namespace/spec.podName is this VM
	Current   *dnsv1alpha1.DNSEndpoint                     // the vm-<name> object in the namespace, whoever owns it
	Claimants []*dnsv1alpha1.DNSEndpoint                   // other DNSEndpoints with ManagedLabel that publish this FQDN
	Now       time.Time
}

type Ownership int

const (
	Absent  Ownership = iota // vm-<name> does not exist
	Ours                     // ManagedLabel + controller ownerRef kubevirt.io/VirtualMachine with this name and the live UID
	Stale                    // same, but the UID is not the live VM's (or the VM does not exist): wait for the GC
	Foreign                  // any other case: not modified and not deleted
)

type Action int

const (
	None   Action = iota
	Create        // label + ownerRef in the same call
	Update        // spec only, on a DeepCopy of Current
	Delete        // with UID and resourceVersion preconditions
)

type State string // feeds vmdns_vms{state}; "" = not counted

const (
	Published    State = "published"
	Waiting      State = "waiting"       // no IP and nothing to warn about (stopped, starting, Stale)
	NoIPSource   State = "no_ip_source"  // N17, or no NIC on a VM network
	InvalidName  State = "invalid_name"
	NameConflict State = "name_conflict" // another DNSEndpoint with our label publishes the FQDN
	NotOwned     State = "not_owned"     // vm-<name> exists and is not ours
	Rejected     State = "rejected"      // the apiserver answered 422; only the shell sets it (§6.5)
)

type Warning struct{ Reason, Message string } // Message never names another namespace or another object

type Result struct {
	Action       Action
	Desired      *dnsv1alpha1.DNSEndpoint // for Create and Update
	State        State
	Warning      *Warning
	Detail       string        // log only; may name other claimants
	RequeueAfter time.Duration // 0 = rely on the watches
}

func Decide(cfg Config, in Inputs) Result // the single decision point
func OptedIn(vm *kubevirtv1.VirtualMachine) bool
// FQDN fails if the name is not a DNS-1123 label or is longer than 58, if the FQDN exceeds 248, or if the planner
// IDNA profile maps the FQDN to another string (an xn-- label that is not valid IDNA), so that every FQDN equals what
// FQDNsOf returns for it. 58 and 248 leave room for the TXT registry prefix "aaaa-" [Code] kubernetes-sigs/external-dns@c40894ac
// registry/mapper/mapper.go:95-117, registry/txt/registry.go:344-366.
func FQDN(cfg Config, vm *kubevirtv1.VirtualMachine) (string, error)
func VMKeyForFQDN(zone, fqdn string) (namespace, name string, ok bool) // inverse of FQDN on FQDNsOf output; no IDNA check
func ObjectName(vmName string) string
func VMNameForObject(objectName string) (vmName string, ok bool)
func Classify(obj *dnsv1alpha1.DNSEndpoint, vmName string, liveUID types.UID) Ownership // liveUID "" = the VM does not exist
func Addresses(cfg Config, in Inputs) (v4, v6 []netip.Addr, unsourced []string)
func Endpoints(fqdn string, ttl int64, v4, v6 []netip.Addr) []*dnsv1alpha1.Endpoint // A then AAAA, sorted targets, explicit TTL; nil without addresses
func FQDNsOf(obj *dnsv1alpha1.DNSEndpoint) []string // canonical dnsNames (TrimSpace, ToASCII with the planner IDNA profile, without one trailing dot), sorted and distinct, if it has ManagedLabel; nil otherwise
func CanonicalMAC(s string) (string, bool)          // net.ParseMAC(s).String(): lowercase with ':'; false if it does not parse
func NormalizeZone(zone string) (string, error)      // lowercase, one trailing dot dropped; ASCII labels, at most 244, IDNA-stable
```

**Why `FQDNsOf` canonicalizes.** The CRD accepts a `dnsName` with a trailing dot (pattern ending in `\.?$`, up to 254 characters with the dot) [Code] kubernetes-sigs/external-dns@c40894ac config/crd/standard/dnsendpoints.externaldns.k8s.io.yaml:51-59. The ExternalDNS planner compares names after `TrimSpace`, `ToASCII` with `MapForLookup` (lowercases) and appending the trailing dot (plan/plan.go:139-141, internal/idna/idna.go:26-45). For ExternalDNS, `web01.prod.zone.` and `web01.prod.zone` are the same name; without canonicalizing, the `byFQDN` index would store them under different keys, `Claimants` would be empty and the planner would pick one without notice (plan/conflict.go:39-56). `FQDNsOf` does the same with the same profile (`golang.org/x/net/idna` `MapForLookup`, `Transitional(true)`, `StrictDomainName(false)`), keeps the mapped name on error as the planner does, and drops the trailing dot instead of adding it. Objects created before v0.23.1 (the first CRD with this validation) never went through the CRD pattern and can hold spaces or non-ASCII names that the planner maps onto ours. `FQDN` rejects any name the profile would rewrite, so our own FQDN is always a fixed point.

Read-only mirrors, with only the fields that are read [Code] vm-dhcp-controller@a04e7de pkg/apis/network.harvesterhci.io/v1alpha1/virtualmachinenetworkconfig.go:10-12,72-85; harvester@e8653cce7 vendor/github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1/ip.go:26-40 (v1.14.10; in v1.17.2 it is ip.go:32-58):

```go
type VirtualMachineNetworkConfig struct {
	metav1.TypeMeta
	metav1.ObjectMeta
	Status VirtualMachineNetworkConfigStatus `json:"status,omitempty"`
}
type VirtualMachineNetworkConfigStatus struct{ NetworkConfigs []NetworkConfigStatus `json:"networkConfigs,omitempty"` }
type NetworkConfigStatus struct {
	AllocatedIPAddress string `json:"allocatedIPAddress,omitempty"`
	MACAddress         string `json:"macAddress,omitempty"`
	NetworkName        string `json:"networkName,omitempty"` // the Multus network of the NIC, copied from the VM spec
	State              string `json:"state,omitempty"`       // "Allocated" | "Pending" | "Stale"
}

// +genclient:nonNamespaced
type IP struct {
	metav1.TypeMeta
	metav1.ObjectMeta
	Spec IPSpec `json:"spec"`
}
type IPSpec struct {
	PodName     string `json:"podName"`
	Namespace   string `json:"namespace"`
	PodType     string `json:"podType"` // "VirtualMachine"
	MacAddress  string `json:"macAddress"`
	V4IPAddress string `json:"v4IpAddress"`
	V6IPAddress string `json:"v6IpAddress"`
}
```

Shell, configuration and metrics:

```go
// pkg/controller/vm
type Handler struct {
	cfg       dns.Config
	vms       ctlkubevirtv1.VirtualMachineController              // only for EnqueueAfter
	vmis      ctlkubevirtv1.VirtualMachineInstanceCache
	netcfgs   ctlnetworkv1alpha1.VirtualMachineNetworkConfigCache // nil if the CRD is not served
	ovnIPs    ctlkubeovnv1.IPCache                                // nil if the CRD is not served
	endpoints ctldnsv1alpha1.DNSEndpointClient
	epCache   ctldnsv1alpha1.DNSEndpointCache
	recorder  record.EventRecorder // NewRecorder("vm-dns-controller", "", ""): empty namespace
	metrics   *metrics.Metrics
	now       func() time.Time
}

func Register(ctx context.Context, m *config.Management) error
func (h *Handler) OnChange(key string, vm *kubevirtv1.VirtualMachine) (*kubevirtv1.VirtualMachine, error)
func (h *Handler) inputs(vm *kubevirtv1.VirtualMachine, fqdn string) (dns.Inputs, error) // caches only; fqdn is "" for an invalid name
// apply executes res.Action. It returns an error only if it is transient; on a terminal one it adjusts State/Warning.
// It calls metrics.Error() only on the §6.5 rows that count; stale-cache results do not count.
func (h *Handler) apply(logger *logrus.Entry, cur *dnsv1alpha1.DNSEndpoint, res dns.Result) (dns.Result, error) // logger carries vm, fqdn and action
// One resolver per related type (§5.4): with obj == nil only namespace and name arrive.
func (h *Handler) resolveByName(namespace, name string, obj runtime.Object) ([]relatedresource.Key, error)   // VMI and vmnetcfg
func (h *Handler) resolveIP(namespace, name string, obj runtime.Object) ([]relatedresource.Key, error)       // ips.kubeovn.io
func (h *Handler) resolveEndpoint(namespace, name string, obj runtime.Object) ([]relatedresource.Key, error) // DNSEndpoint
func ipByVM(ip *kubeovnv1.IP) ([]string, error)                    // "<spec.namespace>/<spec.podName>" if podType == VirtualMachine
func endpointByFQDN(ep *dnsv1alpha1.DNSEndpoint) ([]string, error) // FQDNsOf(ep)

// pkg/config
type Options struct {
	Zone                                     string
	RecordTTL                                int64
	StaticIPSource, NoLeaderElection, Debug  bool
	HTTPAddress, Kubeconfig                  string
}
type APIs struct{ DNSEndpoint, VMNetCfg, KubeOVNIP bool } // one served resource per field, not a group-version; decides which caches exist
type Management struct {
	ControllerFactory controller.SharedControllerFactory
	KubeVirtFactory   *ctlkubevirt.Factory
	DNSFactory        *ctlexternaldns.Factory
	NetworkFactory    *ctlnetwork.Factory // always created; its controllers are touched only if APIs.VMNetCfg
	KubeOVNFactory    *ctlkubeovn.Factory // same, with APIs.KubeOVNIP
	ClientSet         *kubernetes.Clientset
	Metrics           *metrics.Metrics // created in §5.1 step 3, before the gate, and passed to SetupManagement; Management carries it like MetricsAllocator in vm-dhcp, which instead creates it inside SetupManagement (context.go:156)
	APIs              APIs
	Options           Options
}

func RESTConfig(kubeconfig string) (*rest.Config, error) // User-Agent "vm-dns-controller"; explicit QPS, Burst and Timeout
// DiscoverAPIs calls served with dnsendpoints (externaldns.k8s.io/v1alpha1),
// virtualmachinenetworkconfigs (network.harvesterhci.io/v1alpha1) and ips (kubeovn.io/v1). An error is transient.
func DiscoverAPIs(ctx context.Context, dc *discovery.DiscoveryClient) (APIs, error)
// served looks up resource by exact name in the APIResources of GET /apis/<gv>, the request that
// ServerResourcesForGroupVersion sends. It sends it through dc.RESTClient() with ctx, because that call takes no
// context, and it takes the concrete type because a fake DiscoveryInterface has no REST client.
// GV with NotFound: false. GV served without that resource: false. Any other error: transient (§5.1 step 4).
func served(ctx context.Context, dc *discovery.DiscoveryClient, gv, resource string) (bool, error)
// WaitForDNSEndpoint is the gate of §5.1 step 4: it repeats DiscoverAPIs, backing off from minDelay to maxDelay.
func WaitForDNSEndpoint(ctx context.Context, dc *discovery.DiscoveryClient, minDelay, maxDelay time.Duration) (APIs, error)
// WaitForAPIChange repeats DiscoverAPIs every `every` and returns an error when the result differs from initial,
// also when a resource appears in a GV that was already served (ips in kubeovn.io/v1). It returns nil when the
// context ends, also during a poll.
func WaitForAPIChange(ctx context.Context, dc *discovery.DiscoveryClient, initial APIs, every time.Duration) error
func SetupManagement(ctx context.Context, cfg *rest.Config, apis APIs, opts Options, mets *metrics.Metrics) (*Management, error)
func (m *Management) Register(ctx context.Context, funcs []RegisterFunc) error
func (m *Management) Start(threadiness int) error
// NewRecorder creates its broadcaster with record.WithContext(m.ctx), so the broadcaster stops with the Management context.
func (m *Management) NewRecorder(component, namespace, node string) record.EventRecorder // uses config.Scheme
// config.Scheme registers kubevirt.io/v1 (besides the three mirror groups and externaldns), like vm-dhcp
// [Code] vm-dhcp-controller@a04e7de pkg/config/context.go:36-39,136. Without kubevirt.io/v1, the recorder cannot
// build the VM reference and silently drops every Warning; §6.5 ignores recorder errors,
// so a test with a real recorder covers it (§12).

// pkg/metrics: derived state, never authoritative. OnChange is its only writer.
type Metrics struct { /* mu sync.Mutex; last map[string]struct{ State dns.State; Warning dns.Warning }; collectors */ }

func NewRegistry() *prometheus.Registry // own registry with the Go and process collectors, and lasso.MustRegisterWithWorkqueue (§10.2)
// New runs in §5.1 step 3: it exports at 0 vmdns_vms per State, vmdns_writes_total per verb,
// vmdns_reconcile_errors_total and the last-success timestamp. It does not create vmdns_source_enabled.
func New(reg prometheus.Registerer) *Metrics
// SetSourceEnabled runs once, when the §5.1 step 4 gate passes, and creates vmdns_source_enabled{source}.
// It takes a map and not config.APIs: pkg/config imports pkg/metrics (Management.Metrics), and the reverse import would be a cycle.
func (m *Metrics) SetSourceEnabled(enabled map[string]bool)
func (m *Metrics) Report(key string, s dns.State, w *dns.Warning) (emit bool) // stores (State "" deletes the entry); true if w != nil and State or Warning changed
func (m *Metrics) Forget(key string)
func (m *Metrics) Write(a dns.Action)  // vmdns_writes_total{verb}
func Verb(a dns.Action) string         // verb label and log action field; None is "none"
func (m *Metrics) Error()              // vmdns_reconcile_errors_total; only apply calls it (§6.5, Counts column)
func (m *Metrics) Success(t time.Time) // vmdns_last_successful_reconcile_timestamp_seconds
func NewEndpointCollector(eps ctldnsv1alpha1.DNSEndpointCache, vms ctlkubevirtv1.VirtualMachineCache) prometheus.Collector
```

## 5. Registration in wrangler

### 5.1 Startup (`cmd/controller/run.go`)

1. Parse the flags and call `NormalizeZone`. If the zone is missing or invalid, exit with an error; the chart also uses `required`. A `--record-ttl` outside 1 to 2147483647 (the CRD maximum) also exits with an error, before any API call.
2. `RESTConfig`: User-Agent `vm-dns-controller`, because wrangler clients do not set a FieldManager and the apiserver uses the User-Agent; QPS 20 and Burst 40, constants: at 1k to 10k VMs the limit only set how long a bulk load took (writes / 20 s), and a default ExternalDNS (5 QPS) is slower (§11.2); Timeout 60 s, which covers one List page and which lasso applies to each request.
3. `metrics.NewRegistry()` before creating any factory: `workqueue.SetProvider` applies only to queues created afterwards, and only the first call takes effect [Code] harvester@e8653cce7 vendor/k8s.io/client-go/util/workqueue/metrics.go:249-255. In the same step, `mets := metrics.New(reg)`: the `vmdns_*` series are exported at 0 from here on, also while the step 4 gate waits, except `vmdns_source_enabled` and the collector's series (§10.2). `mets` reaches the handlers through `Management.Metrics`, just as vm-dhcp's `MetricsAllocator` travels in `Management` [Code] vm-dhcp-controller@a04e7de pkg/config/context.go:32,107 (vm-dhcp creates it inside `SetupManagement`, context.go:156; here it is created earlier, in this step). Then create the errgroup and launch `server.Run()` in it (`/healthz`, `/readyz`, `/metrics`), outside leader election. This is the only server start: it must answer `/healthz` while the step 4 gate waits, or the liveness probe restarts the pod in a loop.
4. Discovery gate, with the errgroup context: repeat `DiscoverAPIs` with a 1 to 60 s backoff until DNSEndpoint is served. Meanwhile `/readyz` returns 503 and the log says which API it waits for. A discovery error is transient and never ends the process. Once the context has ended the gate never passes, even if discovery succeeded, and it logs no discovery warning. A listen failure in step 3 therefore makes `run()` return that error in both modes, before leader election starts.
   - **Granularity: resources, not group-versions.** `DiscoverAPIs` calls `served` with three pairs: (`externaldns.k8s.io/v1alpha1`, `dnsendpoints`), (`network.harvesterhci.io/v1alpha1`, `virtualmachinenetworkconfigs`) and (`kubeovn.io/v1`, `ips`). `served` sends GET `/apis/<gv>`, the request `ServerResourcesForGroupVersion(gv)` makes for a group other than core `v1` [Code] harvester@e8653cce7 vendor/k8s.io/client-go/discovery/discovery_client.go:390-412, through the discovery REST client with the errgroup context, and looks up the exact name in `APIResources`. A SIGTERM therefore cancels a request to an apiserver that stopped answering instead of waiting the 60 s timeout. NotFound for the GV is "not served", a GV served without that resource is also "not served", and any other error is transient.
   - **Why checking the GV is not enough.** Every Harvester installed with harvester-installer serves `kubeovn.io/v1`, with or without Kube-OVN. The installer always renders the ManagedChart `kubeovn-operator-crd`, unconditionally [Code] harvester/harvester-installer@8b8f0f2 (master, the same head as the v1.9 branch) pkg/config/cos.go:754-771, pkg/config/templates/rancherd-15-kubeovn-operator-crd.yaml:1-16, and that chart ships a single CRD, `configurations.kubeovn.io`, in `kubeovn.io/v1` [Code] harvester/charts@e082426 charts/kubeovn-operator-crd/templates/crd.yaml:7-17,1310. `ips.kubeovn.io` is in no chart of harvester/charts@e082426: it appears when kubeovn-operator deploys Kube-OVN [Lab] (§14.4). With a per-GV check, `KubeOVNIP` would be true without the resource, the IP cache would be requested and `Start` would hang (step 5).
   - When the gate passes: `mets.SetSourceEnabled` with `vmnetcfg` = `APIs.VMNetCfg`, `kubeovn` = `APIs.KubeOVNIP` and `static` = `--static-ip-source`.
5. `SetupManagement(ctx, cfg, apis, opts, mets)`. Controllers of optional CRDs are not touched if their API is not served: in wrangler, a cache for an absent CRD hangs `Start` forever.
6. Two more tasks in the same errgroup from step 3:
   - `WaitForAPIChange(ctx, dc, apis, 60s)`. If the set of served resources changes (vm-dhcp or kubeovn-operator is enabled, or the DNSEndpoint CRD disappears), it logs the change and returns an error. It uses the same granularity as step 4: `ips` appearing in a `kubeovn.io/v1` that was already served is a change. The errgroup cancels the context, the process ends and the kubelet restarts the container (restartPolicy `Always`) with the right caches. With leader election, once `leader.RunOrDie` runs, `run()` never returns: `OnStoppedLeading` runs after the `ReleaseOnCancel` release, sees the cancelled context and calls `os.Exit(0)` [Code] harvester@e8653cce7 vendor/github.com/rancher/wrangler/v3/pkg/leader/leader.go:63-91,128. The exit is therefore always 0, and the error shows only in its own log line. Without leader election `run()` returns the error and the exit is 1. `os.Exit(1)` is not forced before cancelling: it would skip `ReleaseOnCancel` and the new pod would wait for the Lease to expire. A discovery error during the poll is logged and does not count as a change. A poll cut short because the context ended returns nil with no warning;
   - `leader.RunOrDie(ctx, "kube-system", "vm-dns-controller", client, callback)`, or `callback(ctx)` directly with `--no-leader-election`, like vm-dhcp [Code] vm-dhcp-controller@a04e7de cmd/controller/run.go:80. The callback runs `m.Register(ctx, controller.RegisterFuncList)` and `m.Start(2)`, which waits for the requested caches to sync. Then it registers `NewEndpointCollector`. If `m.Start` fails because the context ended (a SIGTERM, or an API change during the first sync), the callback returns instead of logging at fatal level, so the leader still releases the Lease.

### 5.2 Controllers, caches and handlers (`vm.Register`)

| GVK | Cache | Handler | Purpose |
|---|---|---|---|
| kubevirt.io/v1 VirtualMachine | Yes, full | `OnChange(ctx, "vm-dns-controller", h.OnChange)` | Primary |
| kubevirt.io/v1 VirtualMachineInstance | Yes | relatedresource | IPs, phase, AgentConnected |
| network.harvesterhci.io/v1alpha1 VirtualMachineNetworkConfig | Only if `APIs.VMNetCfg` | relatedresource | IPAM IP before boot |
| kubeovn.io/v1 IP | Only if `APIs.KubeOVNIP` | relatedresource | IPAM IP; `ipByVM` index |
| externaldns.k8s.io/v1alpha1 DNSEndpoint | Yes, **without a label filter** | relatedresource | Own output, drift, deletions and foreign claims; `endpointByFQDN` index; collector |

- All caches are requested inside `Register`, before `Start`. The collector reuses two of them (DNSEndpoint, VirtualMachine) after `Start`; lasso returns the existing informer.
- No `OnRemove` and no finalizer (a grep in CI checks it).
- No apply and no GeneratingHandler: explicit Create and Update, with ownerRef.

### 5.3 Indexes

| Cache | Name | Function | Use |
|---|---|---|---|
| IP | `vmdns.kubeovn.ip.byVM` | `spec.podType == "VirtualMachine"` → `spec.namespace/spec.podName`. `metadata.name` is never parsed | `inputs()` |
| DNSEndpoint | `vmdns.dnsendpoint.byFQDN` | Objects with ManagedLabel → `FQDNsOf` | `inputs()` fills `Claimants`, cluster-wide |

**Deviation** from the usual index from claimed FQDN to VMs: it does not exist. `VMKeyForFQDN` computes the only possible claimant of any name.

### 5.4 One related-resource watch per type

A single resolver with a type switch does not work. `relatedresource.Watch` passes the same resolver to every watched controller [Code] harvester@e8653cce7 vendor/github.com/rancher/wrangler/v3/pkg/relatedresource/changeset.go:51-55. When the key is no longer in the cache, lasso calls the generic handler with `obj == nil` (vendor/github.com/rancher/lasso/pkg/controller/controller.go:239-249). In that case the resolver receives only `(namespace, name)` (changeset.go:58-71,92-95) and cannot know which type the key came from. In a type switch, `nil` falls to the default and returns nothing, as in Harvester's own resolvers (pkg/controller/master/upgrade/register.go:37-41, pkg/controller/master/addon/helmchart.go:18-19). So there is one `Watch` per type, each with its own resolver, as Harvester does with one `Watch` per resolver (upgrade/register.go:253, addon/addon.go:61):

```go
relatedresource.Watch(ctx, "vm-dns-from-vmi", h.resolveByName, vms, vmis)
relatedresource.Watch(ctx, "vm-dns-from-vmnetcfg", h.resolveByName, vms, netcfgs)   // only if APIs.VMNetCfg
relatedresource.Watch(ctx, "vm-dns-from-ip", h.resolveIP, vms, ovnIPs)              // only if APIs.KubeOVNIP
relatedresource.Watch(ctx, "vm-dns-from-dnsendpoint", h.resolveEndpoint, vms, dnsEndpoints)
```

How it behaves on a deletion, according to the code:
- The generic handler receives the key with `obj == nil`. Also, a `DeleteFunc` calls the resolver 1 s later with the deleted object, and discards tombstones: `DeletedFinalStateUnknown` is not a `runtime.Object` (changeset.go:74-95).
- lasso does unwrap tombstones and enqueues the key (controller.go:312-326). So the `obj == nil` path runs even if the delete event was lost. Because each resolver knows its type, whatever maps by name (VMI, vmnetcfg, `vm-<name>`) does not depend on the deleted object.

| Resolver | With object | With `obj == nil` |
|---|---|---|
| `resolveByName` (VMI, vmnetcfg) | `namespace/name` | The same. The VMI carries the VM's name. vm-dhcp creates the vmnetcfg with the VM's name and looks it up with `Get(vm.Namespace, vm.Name)` [Code] vm-dhcp-controller@a04e7de pkg/controller/vm/common.go:33, pkg/controller/vm/controller.go:124 |
| `resolveIP` | `spec.namespace/spec.podName` if `podType == "VirtualMachine"` | Nothing: the IP is cluster-scoped (`namespace == ""`) and `metadata.name` is not parsed. With the tombstone lost, the VM finds out on its next VM or VMI event, or on resync. Kube-OVN deletes the IP of a VM with keep-vm-ip when the VM is deleted, and that deletion already enqueues the key through the VM [Inference] |
| `resolveEndpoint` | `namespace/VMNameForObject(name)` if it has the `vm-` prefix. If it has ManagedLabel, also `VMKeyForFQDN(zone, n)` for each `n` in `FQDNsOf(obj)`: a foreign claim that appears or is deleted requeues its victim | Only `namespace/VMNameForObject(name)`. `ConflictRecheck` covers the victim of a foreign claim whose tombstone was lost (§7.3) |

`resolveIP` and `resolveEndpoint` use the two-value `obj.(*T)` form, so `nil` never breaks the assertion, and `resolveByName` ignores `obj`. Each has a table test with an object and with `nil`. An extra key that is not a VM ends in step 0 of §6.1 without writing anything.

## 6. Reconciliation flow

### 6.1 `Handler.OnChange(key, vm)`

0. If `vm == nil`, the VM does not exist: `metrics.Forget(key)` and return nil. The GC deletes `vm-<name>` through the ownerRef (except with `--cascade=orphan`: the GC already removed the ownerRef and the object stays orphaned, §8.2). No other VM can want that FQDN, so there is no fan-out.
1. `fqdn, _ := dns.FQDN(h.cfg, vm)` ("" for an invalid name), then `in, err := h.inputs(vm, fqdn)`, reading caches only:
   - `Current = epCache.Get(ns, "vm-"+name)` (NotFound leaves nil); `VMI = vmis.Get(ns, name)`;
   - `NetCfg = netcfgs.Get(ns, name)` and `OVNIPs = ovnIPs.GetByIndex(byVM, key)`, if those caches exist;
   - `Claimants = epCache.GetByIndex(byFQDN, fqdn)` without `Current`, only if `fqdn != ""`; `Now = h.now()`.

   A cache error other than NotFound is transient and is returned.
2. `res := dns.Decide(h.cfg, in)` (§6.2).
3. `res, err = h.apply(logger, in.Current, res)` (§6.5), where `logger` carries `vm`, `fqdn` and `action`. Create sends label and ownerRef in the same call. Update starts from `Current.DeepCopy()` and changes only `spec`, without touching the cache pointer. Delete carries `Preconditions{UID, ResourceVersion}` from `Current`. Each successful write calls `metrics.Write(res.Action)` and logs "wrote DNSEndpoint" at info level with `state`.
4. If `err != nil` (transient): return the error. `apply` already called `metrics.Error()` if the §6.5 row counts; stale-cache results do not count. No event is emitted and the per-key state is not touched; the `AddRateLimited` retry reports in due time. lasso's default limiter doubles from 5 ms up to 30 s, and waits 2 min from the 31st consecutive failure of a key [Code] github.com/rancher/lasso@v0.2.5 pkg/controller/controller.go:116-118. relatedresource enqueues through lasso's `Enqueue`, which also calls `AddRateLimited` (controller.go:263-274), so related events add to that count until a successful pass calls `Forget`.
5. Report: `if metrics.Report(key, res.State, res.Warning) { recorder.Event(vm, "Warning", reason, message) }`. Log `res.Detail` with the fields `vm`, `fqdn`, `state` and `action`: at info level when `Report` returned emit (the Warning event goes out), otherwise at debug level. A pass with no write and no detail logs "nothing to write" at debug level. Then `metrics.Success(now)`.
6. If `res.RequeueAfter > 0`: `h.vms.EnqueueAfter(ns, name, d)`. It uses `AddAfter`, without the backoff or the error log of returning an error [Code] harvester@e8653cce7 vendor/github.com/rancher/lasso/pkg/controller/controller.go:276-285.
7. Return nil.

In steady state, every pass ends with `Action == None` and no API calls. Each Create or Update causes one or two more no-op passes: one from the event of our own write, then one from the `observedGeneration` status that ExternalDNS writes at its next sync. A Delete causes one, with no status write. The lasso resync (600 min) stays as the last safety net.

### 6.2 `Decide` evaluation order

1. `own := Classify(in.Current, vm.Name, vm.UID)`.
2. If `vm.DeletionTimestamp != nil` or `!OptedIn(vm)`: State `""`, no Warning. End.
   - **Deletion with `--cascade=orphan`:** with `deletionTimestamp` and the `metav1.FinalizerOrphanDependents` (`orphan`) finalizer on the VM, `None`, even if `own == Ours`. The GC first removes the VM's ownerRef from `vm-<name>` and then removes the finalizer [Code] kubernetes/kubernetes@95543ece pkg/controller/garbagecollector/garbagecollector.go:680-695,760-766. KubeVirt does the same with the VMI: with that finalizer it does not stop it and only removes its own finalizer from the VM [Code] kubevirt/kubevirt@c3d19093 pkg/virt-controller/watch/vm/vm.go:3259-3261. The apiserver sets the finalizer and `deletionTimestamp` in the same write [Code] kubernetes/kubernetes@95543ece staging/src/k8s.io/apiserver/pkg/registry/generic/registry/store.go:1214-1229, so the first deletion leaves no window with only one of them. If the VM cache no longer shows the finalizer and the DNSEndpoint cache still shows the ownerRef, the Delete below fails with 409: the GC patch changed the resourceVersion of the precondition. The next pass sees `Foreign` and writes nothing.
   - In any other case the desired state is nothing: `Delete` if `own == Ours`; otherwise `None`. Core puts finalizers on all VMs, so a deleted VM can stay in the cache for a long time.
3. If `FQDN` fails: desired = nothing (Delete if Ours), `InvalidName` and Warning `DNSNameInvalid`. End.
4. Depending on the ownership of `vm-<name>`:
   - `own == Foreign`: `None`, `NotOwned` and Warning `DNSEndpointNotOwned`. End.
   - `own == Stale`: `None`, `Waiting`, no Warning. The deletion done by the GC requeues the VM by name (§5.4). End.
5. `v4, v6, unsourced := Addresses(cfg, in)` (§6.4).
6. No addresses: desired = nothing (Delete if Ours). State, Warning and `RequeueAfter` come from the N17 rule (§10.3). End.
7. If `len(in.Claimants) > 0` (§7.2, case C3):
   - if `own == Ours` and `FQDNsOf(Current)` already contains the FQDN, it is kept. Continue to step 8 with `NameConflict`, Warning `DNSNameConflict` ("…; kept") and `RequeueAfter = ConflictRecheck`;
   - otherwise, desired = nothing (Delete if Ours), `NameConflict`, Warning `DNSNameConflict` ("…; not published") and `RequeueAfter = ConflictRecheck`. End.
8. `Desired` = the §9 object with `Endpoints(fqdn, cfg.TTL, v4, v6)`.
   - `Create` if `own == Absent`.
   - If `own == Ours`: `Update` when `!equality.Semantic.DeepEqual(Desired.Spec, Current.Spec)`, and `None` if they are equal. The label is not checked: `Classify` already requires it for `Ours`.
   - State `Published`, unless step 7 set `NameConflict`.

### 6.3 Record lifecycle (F5)

| VM state | Source with IP | Record |
|---|---|---|
| No opt-in, or opted out | Any | None; deleted if it is ours |
| Opted in, running | vmnetcfg Allocated, Kube-OVN IP, VMI IPv4 or static-ip | A (and AAAA from Kube-OVN) with the union of the addresses of its NICs |
| Opted in, stopped | vmnetcfg, Kube-OVN (keep-vm-ip) or static-ip | Kept: the source still has the IP |
| Opted in, stopped | VMI only | None |
| Opted in, restarting, with the VMI as the only source | None until the agent reports | Deleted and recreated. With `--policy=sync` there is NXDOMAIN if an ExternalDNS sync runs during the boot (known gap) |
| Opted in, running, with the VMI as the only source, the guest drops its address for a moment (for example an OS update restarts the network service and the agent together) | None until the next guest agent poll | Deleted and recreated, at least 10 s later (§13) |
| With deletionTimestamp | Any | Deleted at once, except with the `orphan` finalizer (`--cascade=orphan`): not touched, the GC removes the ownerRef and it stays orphaned and published (§8.2) |
| Deleted | — | The GC deletes it (except with `--cascade=orphan`: the GC already removed the ownerRef and the object stays orphaned, §8.2) |

### 6.4 Address selection (N1)

**Eligible NICs.** They are the entries of `vm.Spec.Template.Spec.Networks` with `Multus != nil`.
- The pod network is excluded: its address is that of the virt-launcher pod. kubesecondarydns does the same.
- The NIC name is the network name, which matches the interface name and the VMI's `status.interfaces[].name`.

**MAC of each NIC.** First `spec.template.spec.domain.devices.interfaces[].macAddress`; if empty, the JSON annotation `harvesterhci.io/mac-address`. These are the same two sources vm-dhcp uses, where the spec also wins [Code] vm-dhcp-controller@a04e7de pkg/controller/vm/controller.go:63-92.

**Join by MAC.** The NIC's MAC goes through `CanonicalMAC` (in the table below, `MAC` is that result); one that does not parse does not join, and the NIC keeps source 3, which joins by name. KubeVirt validates the MAC with `net.ParseMAC`, which accepts uppercase, hyphens and dots [Code] kubevirt/kubevirt@c3d19093 pkg/network/link/mac.go:35-48. The Harvester mutator only generates empty ones [Code] harvester@e8653cce7 pkg/webhook/resources/virtualmachine/mutator.go:708-718, and generates them in lowercase as `net.HardwareAddr` (pkg/util/network/common.go:104). Each source compares the same way as the component that hands the IP to the guest:
- **vmnetcfg: literal comparison**, `status.networkConfigs[].networkName == spec.networks[].multus.networkName` and `macAddress == CanonicalMAC(NIC MAC)`. vm-dhcp copies the network name as-is and keys each allocation by the pair (networkName, MAC) (vm-dhcp-controller@a04e7de pkg/controller/vm/controller.go:94-104, pkg/controller/vmnetcfg/controller.go:172-177,248-266), so an entry of another network is an IP the guest never gets on this NIC. A MAC written in another form does not join. vm-dhcp copies the spec MAC as-is to the vmnetcfg and to the IPPool (vm-dhcp-controller@a04e7de pkg/controller/vm/controller.go:79,90, pkg/controller/vmnetcfg/controller.go:175,204; also controller.go:85-91, vmnetcfg/controller.go:172-176). Its agent stores the lease with that string as the key (pkg/agent/ippool/ippool.go:44, pkg/dhcp/dhcp.go:130; `ParseMAC` at :77 only validates) and looks up each request by `ClientHWAddr.String()`, which is always lowercase with `:` (dhcp.go:206-209, "NO LEASE FOUND" if absent). With `AA-BB-…` in the spec, vm-dhcp allocates the IP (vmnetcfg `Allocated`) but its server never answers that guest. Canonicalizing this side would publish an IP the guest does not receive, and since source 1 wins, it would hide the IP the agent reports. Without a join, the NIC falls to source 3, which shows what the guest really has.
- **Kube-OVN: both ends go through `CanonicalMAC`** (the IP's `spec.macAddress` and the NIC's MAC). OVN compares the hardware address and not the string, so the written form does not change which IP the guest gets [Inference; the Kube-OVN code that writes `spec.macAddress` was not read].

**Per-NIC precedence.** The first source that gives at least one valid address wins. Lower-precedence sources are ignored for that NIC.

| # | Source | Join | Addresses | Notes |
|---|---|---|---|---|
| 1 | vmnetcfg `status.networkConfigs[]` | `networkName` equal to the NIC's Multus `networkName`, `macAddress == MAC` without canonicalizing `macAddress` (literal), and `state == "Allocated"`. The vmnetcfg counts only without deletionTimestamp and with an ownerReference whose UID is the live VM's | `allocatedIPAddress` | Available before boot and survives shutdown. IPv4 only, up to 4 NICs. vm-dhcp sets that ownerRef (vm-dhcp-controller@a04e7de pkg/controller/vm/common.go:35-41) and never updates it on an existing vmnetcfg (pkg/controller/vm/controller.go:124-139). The check discards the vmnetcfg of an earlier VM with the same name and those left stuck after disabling vm-dhcp (§8.2) |
| 2 | `ips.kubeovn.io` (`OVNIPs`) | `CanonicalMAC(spec.macAddress) == MAC`, without deletionTimestamp | `v4IpAddress`, `v6IpAddress` | **Requires keep-vm-ip**: `spec.components.enableKeepVMIP: true` in the kubeovn-operator `Configuration` `kube-system/kubeovn`, the default [Code] harvester/charts@14d4d29 charts/kubeovn-operator/values.yaml:82. With keep-vm-ip, `spec.podName` is the VM name and the IP survives shutdown. Without keep-vm-ip, Kube-OVN sets the virt-launcher pod name [Code] kubeovn/kube-ovn@v1.17.2 pkg/controller/pod.go:3446-3453: the `byVM` index never matches the VM, the source contributes nothing even with the VM running, and the NIC falls to source 3. The resolver enqueues `ns/virt-launcher-…`, a key with no VM that ends in step 0 of §6.1 without writing anything |
| 3 | VMI `status.interfaces[]` | `name == NIC` | The IPv4 addresses in `ipAddresses` | Only with `phase == Running` and without deletionTimestamp. KubeVirt fills `ipAddresses` from the guest agent and, for a Kube-OVN NIC, also from the Multus network status, without an agent [Lab] (fixture `b-kubeovn/vmi.yaml`: `infoSource: domain, multus-status` with an empty `guestOSInfo`) |
| 4 | Annotation `static-ip.harvesterhci.io/<NIC>` | The key suffix `== NIC` | One IPv4 | Only with `StaticIPSource`. It is declared data that nobody applies on VLAN |

**Validity.** `netip.ParseAddr`, then `Unmap()`, and only `IsGlobalUnicast()` addresses are kept. That discards loopback, link-local, multicast and unspecified, and keeps RFC 1918 and ULA. The union is deduplicated, sorted and split into A and AAAA. `unsourced` lists the eligible NICs without any address; only §10.3 uses it.

**Limits stated in the README.**
- A VM with several NICs publishes the union in a single RRset.
- A VM with Managed DHCP and a MAC written in uppercase, with hyphens or with dots gets no IP from vm-dhcp (a vm-dhcp limit, not one of this add-on). The add-on ignores that vmnetcfg and publishes what the agent reports, if there is one. The README advises writing MACs in lowercase with `:` or leaving them empty.
- The Kube-OVN source requires `enableKeepVMIP: true` in the kubeovn-operator `Configuration` (the `keep-vm-ip` flag of the Kube-OVN controller). With false, those NICs only have the VMI IPv4, and only while the VM runs, even though `vmdns_source_enabled{source="kubeovn"}` reads 1.
- Kube-OVN addresses in custom VPCs are published as they are, even though with overlapping CIDRs they only make sense inside their VPC.
- PTR with those overlapping IPs: with `--create-ptr`, two VMs in different VPCs with the same IP generate conflicting PTRs in the same reverse zone [Inference]. The README advises not including the reverse zones of VPC CIDRs in that ExternalDNS instance, or not using `--create-ptr` if there are VPCs with overlapping CIDRs.

### 6.5 Errors: transient or terminal, branch by branch

`apply` is the only place that classifies API errors. It is also the only one that can change `res.State` and `res.Warning`, and only on a terminal result.

| Call | Error | Class | Handling | Counts in `vmdns_reconcile_errors_total` |
|---|---|---|---|---|
| Cache Get or GetByIndex | NotFound | Expected | The field stays nil | No |
| Cache Get or GetByIndex | Other | Transient | Return the error (§6.1 step 1) | No: not an API error |
| Create | AlreadyExists (the cache did not have the object) | Transient (stale cache) | Return the error; the backoff retries when the cache catches up | No: stale cache |
| Create | Forbidden with cause `NamespaceTerminating` | Terminal | Debug log (as client-go's event recorder does for this cause), State `waiting`, no Warning, nil. The VM deletion reaches step 0 or step 2 | No |
| Create or Update | Invalid (422, CRD validation) | Terminal | State `rejected`, Warning `DNSEndpointRejected` with the apiserver message, error log, nil. A 422 means our output and the installed CRD do not match, and retrying does not fix it | Yes |
| Update | Conflict (409) | Transient (stale cache) | Return the error; lasso does not log Conflicts | No: stale cache |
| Update | NotFound | Transient (stale cache) | Return the error | No: stale cache |
| Delete | NotFound | Done | nil | No |
| Delete | Conflict (precondition failed) | Transient (stale cache) | Return the error; the next pass classifies again | No: stale cache |
| Any | Timeout, 5xx, 429, Forbidden by RBAC | Transient | Return the error | Yes. RBAC errors show up as a rising counter |
| Recorder | Any | Ignored | It is asynchronous and best-effort | No |

**Why `NamespaceTerminating` is attempted at all.** The namespace controller can delete a VM's DNSEndpoint before the VM gets its deletionTimestamp, so a VM whose pass runs in between asks for a Create, usually once. [Lab] Deleting a namespace with 10,000 opted-in VMs gave 3,398 rejected Creates from 3,375 of them (23 VMs asked twice), at the 20 QPS bound for about 170 s. Before that, the controller had deleted the DNSEndpoints of 746 others itself. Skipping them needs a namespace cache and `namespaces` list and watch, and the branch would stay anyway for cache lag, so it is not done.

**Why the stale cache does not count.** AlreadyExists on Create, 409 or NotFound on Update, and the precondition 409 on Delete come from reading the cache before the event of a recent write arrives: ours, the GC's (§6.2 step 2), ExternalDNS's on `status`, or a user's. This is optimistic concurrency working, and the retry resolves it. If they counted, a single 409 would fire the README errors alert (`increase(...[15m]) > 0`, §10.2). The other option was a sustained alert, and it is discarded: a threshold that tolerates the 409s that repeat with churn also delays detecting a removed RBAC rule, and the frequency of those 409s with real churn is not measured; the halted-VM scale run saw none (§12). They stay visible anyway: lasso counts every error a handler returns in `lasso_controller_total_handler_execution{has_error="true"}` [Code] harvester@e8653cce7 vendor/github.com/rancher/lasso/pkg/controller/sharedhandler.go:98-106, vendor/github.com/rancher/lasso/pkg/metrics/metrics.go:14-17,42-49,68-78. `workqueue_retries_total` does not work: `AddAfter` increments it on every call (vendor/k8s.io/client-go/util/workqueue/delaying_queue.go:255), also on the `EnqueueAfter` calls of `ConflictRecheck` and `AgentGrace`. So `vmdns_reconcile_errors_total` only rises for something that needs attention: a 422, RBAC, 5xx, 429 or timeouts.

- A transient error never emits an event and never touches the per-key state.
- A terminal error never returns an error, so it does not loop.
- The only triggers of a pass are the watches, the `RequeueAfter` values of §7 and §10.3, the backoff retry after a transient error (§6.1 step 4), and the resync.
- An object rejected with 422 is retried on every pass an event triggers, with no requeue of its own. The gauge shows it.

## 7. Conflicts and transitions

### 7.1 Why our objects cannot collide

`FQDN = name + "." + namespace + "." + zone`. `name` has no dots because it must be a DNS label (§6.2, step 3), and neither does `namespace`, by Kubernetes validation. The two labels left of the zone are exactly `(name, namespace)`, which is unique among VirtualMachines: the VM-to-FQDN mapping is injective and `VMKeyForFQDN` is its inverse. With one zone per cluster, it stays injective across clusters that publish under the same parent zone.

Consequences:
- No total order, no ranking by `creationTimestamp`, no tie-break between VMs and no index of VMs by claimed FQDN are needed.
- There is no fan-out when releasing a name and no `EnqueueAfter` waiting for another VM to release it: nobody else can be waiting for it.
- Two of our objects share an FQDN only if someone edits one by hand; that object's watch requeues its VM, which reverts the edit.

### 7.2 Remaining conflicts and the rule for each

| # | Situation | How it shows | Rule |
|---|---|---|---|
| C1 | `vm-<name>` exists and is not ours: created by hand, with the label removed, or orphaned by `--cascade=orphan` | `Classify` → Foreign | Do not touch it. Warning `DNSEndpointNotOwned` and State `not_owned`. Its deletion requeues the VM through the prefix. If the object has our label, it also counts in `vmdns_dnsendpoints` (§10.2) |
| C2 | `vm-<name>` is ours but points to an old UID (VM recreated before the GC runs) | `Classify` → Stale | Wait for the GC, no Warning. Never rewrite the UID: it would compete with the GC |
| C3 | Another DNSEndpoint with ManagedLabel, in any namespace, publishes this FQDN (a copied manifest, a hand-made record, another tool that reuses the label) | `Claimants` | **Never take, never release** (§7.3) |
| C4 | A DNSEndpoint without our label publishes this FQDN | Ignored | ExternalDNS does not see it: the chart fixes `--label-filter` on the bundled instance, and the README requires it with BYO (§11.3) |
| C5 | A Service (LB through #249 or the KB) publishes the FQDN from another source or instance | Not seen | Prevented by configuration: the VM zone is excluded from the other instances (§11.3) |
| C6 | Another cluster publishes the same FQDN | Not seen | Prevented by configuration: one zone per cluster and a distinct `--txt-owner-id` (N28), a required value with the bundled instance |

### 7.3 C3 rule: never take, never release

- **The rule.** If `vm-<name>` already publishes the FQDN, it keeps it; if it does not publish it, it does not add it. In both cases: Warning `DNSNameConflict`, State `name_conflict` and another look after `ConflictRecheck`.
- **Why not take.** If we take a name that a copy with our label already publishes, ExternalDNS merges the targets (same TTL) or keeps one without notice (different TTL) [Code] kubernetes-sigs/external-dns@c40894ac endpoint/utils.go:157-189, plan/conflict.go:39-56.
- **Why not release.** Releasing a name we already publish because a copy appeared hands the name to the copy.
- **Two leaders.** The holder comes from the cache (`Current`), so the decision is a pure function of the cache state. Two active leaders converge when their caches match.
- **Why `ConflictRecheck` is needed** (5 min). wrangler does not deliver the old object.
  - If the copy removes the name with an Update, the resolver only sees the new object and cannot requeue the victim.
  - If the copy is deleted, the victim is requeued at once, through `FQDNsOf` of the deleted object. If the tombstone was lost, `ConflictRecheck` covers it.
  - It is the only wait before a foreign claim, on the scale of minutes. No wait for another VM to release a name is needed, because nobody else can claim it (§7.1). No wait for the GC is needed either: the deletion of `vm-<name>` reaches `resolveEndpoint` by name even if the tombstone is lost (§5.4). Separately, there is the `AgentGrace` wait (§10.3). In total, two scheduled waits.
- **Residual window, documented.** A labeled copy created at the same instant as our Create stays merged by ExternalDNS until someone deletes it. The Warning and the gauges make it visible.
- **Not a security boundary.** Whoever can create DNSEndpoints with our label publishes what they want. RBAC governs that (N21): the README says not to give tenants write permission on `dnsendpoints`.

### 7.4 Transitions

| Transition | What happens |
|---|---|
| Opt-in or opt-out | Create or Delete in the same pass |
| A NIC's winning source changes (for example, vmnetcfg arrives) | The same pass replaces the addresses with an Update |
| VM recreated with the same name | Stale until the GC deletes the old object. The deletion requeues by name, and the next pass does the Create |
| Manual edit or deletion of our object | The watch requeues the VM; an Update reverts the edit or a Create recreates it |
| A labeled copy appears or disappears | C3. When it is deleted, the resolver enqueues the victim; if the tombstone was lost, `ConflictRecheck` covers it |
| Restart with another `--zone` | Each DNSEndpoint moves to the new FQDN (N Updates). ExternalDNS with `--policy=sync` deletes the old names only if its `--domain-filter` still covers them [Inference]. The bundled instance's filter follows `zone`, so the old names stay unless `externalDNS.domainFilter` is a parent of both zones |
| Two active leaders | Update with resourceVersion: the old writer gets 409 and recomputes |
| Restart or leader change | The per-key map starts empty, the initial list rebuilds it, and each current Warning is emitted once more |

## 8. Deletion and cleanup

### 8.1 Ownership table (`Classify`)

| `vm-<name>` object in the VM's namespace | Ownership | Allowed writes |
|---|---|---|
| Does not exist | Absent | Create |
| `ManagedLabel=vm-dns-controller` and a controller ownerRef with group `kubevirt.io`, kind `VirtualMachine`, `name == vmName` and `uid == liveUID` | Ours | Update, Delete |
| The same, but `uid != liveUID` or `liveUID == ""` | Stale | None |
| Label without a controller ownerRef; controller ownerRef of another kind or with another name; only a non-controller ownerRef; no label | Foreign | None |

`SetControllerReference`, `CreateOrUpdate` and adoption are never used. With a label removed by hand, the object becomes Foreign (Warning `DNSEndpointNotOwned`), and the user puts the label back or deletes the object. The strict rule (label + ownerRef + name) stays, so the controller never adopts.

### 8.2 Who cleans what

| Case | Who | How |
|---|---|---|
| VM deleted | GC | Through the ownerRef, even if the controller is down. The reconcile only calls `Forget` |
| VM with deletionTimestamp (retained by core finalizers) | Reconcile | Immediate Delete with preconditions (§6.2, step 2), except with the `orphan` finalizer (`--cascade=orphan` row) |
| Opt-out, no IP, invalid name, or C3 without holding the name | Reconcile | Delete |
| DNSEndpoint deleted or edited by hand | Reconcile | The watch requeues the VM, and a Create or an Update restores it |
| VM recreated with the same name | GC, then reconcile | Stale until the GC deletion; then Create |
| VM deleted with `--cascade=orphan` | Admin | While the VM has the `orphan` finalizer, the reconcile does not touch `vm-<name>` (§6.2, step 2) and the GC removes the ownerRef, as the deleter asked and as KubeVirt does with the VMI. The orphan stays published by ExternalDNS, counts as `orphaned` in `vmdns_dnsendpoints` and blocks a new VM with that name (C1). The README gives `kubectl get dnsendpoints -A -l dns.harvesterhci.io/managed-by=vm-dns-controller` to delete it by hand |
| vm-dhcp disabled after use | Admin | The vm-dhcp chart ships its CRDs in `crds/` and has no hooks [Code] harvester/charts@14d4d29 charts/harvester-vm-dhcp-controller/crds/, and Helm never deletes those CRDs. The vmnetcfg objects stay served (`APIs.VMNetCfg` and `vmdns_source_enabled{source="vmnetcfg"}` stay true and 1) and stay `Allocated` with nobody maintaining them. They carry vm-dhcp's `OnRemove` finalizer (vm-dhcp-controller@a04e7de pkg/controller/vmnetcfg/controller.go:76,281), so a deletion leaves them in Terminating. §6.4 ignores a vmnetcfg with deletionTimestamp or with another VM's ownerRef. The README asks for `kubectl delete virtualmachinenetworkconfigs -A --all --wait=false`: the objects stay in Terminating because nothing removes the finalizer, and that is enough, because §6.4 ignores them, so source 1 stops hiding the agent's IP after the VLAN moves to external DHCP. Without that step, the frozen IP keeps winning. The README advises against deleting the CRD, whose deletion waits for those objects. [Lab] What the disable leaves is measured (§13); the README cleanup command was not run |
| kubeovn-operator disabled | Admin | The chart leaves the `Configuration` with `helm.sh/resource-policy: keep` [Code] harvester/charts@14d4d29 charts/kubeovn-operator/templates/configuration.yaml:9, and the CRD chart only ships `configurations.kubeovn.io` (charts/kubeovn-operator-crd/templates/crd.yaml). So `ips.kubeovn.io` stays served after the disable. If kube-ovn keeps running, the IPs stay up to date. If it was uninstalled, the remaining IPs win over the VMI, and §6.4 only discards those with deletionTimestamp. The README asks to delete the leftover `ips.kubeovn.io` objects or the CRD [Inference; untested] |
| Add-on disabled, BYO | Admin | Helm deletes only what it installed, so the DNSEndpoints remain and keep resolving, and deleting a VM still deletes its record through the GC and the user's ExternalDNS: this is the "disconnect" exit. To uninstall, the README gives a delete-by-label loop until it reaches 0. With `--policy=sync`, ExternalDNS then deletes the records |
| Add-on disabled, bundled ExternalDNS | Admin | Helm removes the controller and ExternalDNS. The DNSEndpoints, the CRD and the Secret stay, and the records stay frozen in DNS: nothing deletes them, also for VMs deleted afterwards. Enabling again with the same values resumes with no gap [Lab]. To remove the records, the README cleans up before the disable: scale the controller to 0, delete the managed DNSEndpoints, wait one interval for ExternalDNS to delete the records, then disable. The deletes complete because the controller adds no finalizers. A pre-delete hook is not used (§14.1) |
| DNSEndpoint CRD deleted | Nobody should | The apiserver deletes every DNSEndpoint, and a running ExternalDNS with `--policy=sync` then deletes every record. The README warns never to delete the CRD while an ExternalDNS runs, nor to uninstall a release that ships it as a template |
| Startup, shutdown, rollout or leader change | Nobody | There is never a bulk cleanup at startup or at exit |

## 9. What is written

A single object kind, always in the VM's namespace:

```yaml
apiVersion: externaldns.k8s.io/v1alpha1
kind: DNSEndpoint
metadata:
  name: vm-web01                  # ObjectPrefix + VM name (≤ 61 characters, because a published VM name is at most 58)
  namespace: prod                 # the VM's: a cross-namespace ownerRef counts as absent
  labels:
    dns.harvesterhci.io/managed-by: vm-dns-controller   # ExternalDNS --label-filter; cleanup selector
  ownerReferences:
  - apiVersion: kubevirt.io/v1
    kind: VirtualMachine
    name: web01
    uid: <UID of the live VM>
    controller: true              # no blockOwnerDeletion: no RBAC needed on virtualmachines/finalizers
spec:
  endpoints:                      # A first, then AAAA; sorted targets without duplicates; TTL always present
  - {dnsName: web01.prod.vms.dc1.example.com, recordType: A,    recordTTL: 300, targets: [10.20.0.15, 10.30.0.7]}
  - {dnsName: web01.prod.vms.dc1.example.com, recordType: AAAA, recordTTL: 300, targets: ["fd00:20::15"]}
```

- The ownerRef is literal, as in rwxnetwork, plus `controller: true` [Code] harvester/harvester@decdc74e pkg/controller/master/rwxnetwork/sharemanager.go:618-648.
- Canonical spec: same input, same bytes. No annotations, timestamps or counters.
- No `harvesterhci.io/vmName` label: the VM key comes from the object name.
- No PTR endpoints.
- `status` is never written. ExternalDNS writes `observedGeneration` there, and nobody reads it as "published".
- Nothing is written to KubeVirt, vmnetcfg or Kube-OVN objects, and the RBAC grants no write verbs on them (#12495).

## 10. Events, metrics and N17

### 10.1 Events

Warning only, on the VM, with fixed CamelCase reasons and no Normal events. Each Warning is emitted **only when** that VM's (State, Warning) pair **changes**. `Metrics.Report` compares it with the last complete pass and returns `emit`.

| Reason | When | Message (never names another namespace or another object) |
|---|---|---|
| `DNSNameInvalid` | The VM name is not a DNS label or is longer than 58, the FQDN exceeds 248, or the planner IDNA profile would rewrite the FQDN (an `xn--` label that is not valid IDNA) | Which rule failed |
| `DNSEndpointNotOwned` | `vm-<name>` exists and is not ours (C1) | "DNSEndpoint vm-<name> exists and is not managed by vm-dns-controller" |
| `DNSNameConflict` | Another DNSEndpoint with our label publishes the FQDN (C3) | "<fqdn> is also published by another DNSEndpoint; kept" or "…; not published" |
| `NoIPSource` | §10.3 rule | The NICs without a source and which source would provide one |
| `DNSEndpointRejected` | The apiserver rejected our object with 422 (§6.5) | The apiserver message |

- Repeating the notice on every pass cost a PATCH of the event counter each time it went through the correlator. With the gate, a VM with a stable problem generates a single event.
- The "already warned" memory is the same per-key map that feeds `vmdns_vms`. It is derived state: its only writer is `OnChange`, and the initial list rebuilds it. It adds no new state owner.
- Cost: after a restart or a leader change, each current notice is emitted once more. The client-go correlator bounds it: a burst of 25 and then 1 every 300 s per object [Code] kubernetes/kubernetes@95543ece staging/src/k8s.io/client-go/tools/record/events_cache.go:47-48,70-82.
- **Deviation** from emitting the Warning on every reconcile, a practice accepted because, without a status of one's own, there is nowhere to record that a notice was already sent. The in-memory map solves that without writing status. It also meets "Emit events only when state of the system changes" [Code] kubernetes/community@ca9c16c3 contributors/devel/sig-instrumentation/event-style-guide.md:16.
- **Deviation** from a set of four reasons: there is a fifth reason, `DNSEndpointRejected`. Reporting a 422 as `DNSNameInvalid` misleads when the CRD rejects the object for another reason, such as copied types that drifted from the schema.
- An event expires after one hour (`--event-ttl`). After that, the gauges are the durable signal.

### 10.2 Metrics

All carry the `vmdns_` prefix and none has per-VM labels. `metrics.New` runs in step 3 of §5.1, before the discovery gate, so all are exported at 0 from startup, also while the gate waits, except two. `vmdns_source_enabled` appears when the gate passes (step 4). `vmdns_dnsendpoints` appears when the leader finishes syncing the caches.

**Deviation** from the practice that all metrics are exported at 0 from startup. Reason: a 0 before having the data would assert something without knowing it. `vmdns_dnsendpoints` comes from a collector that reads the DNSEndpoint cache. That cache exists only in the leader, after `Start` (§5.1). A 0 before that sync would say "there are no orphans". In the pod that is not the leader there is no cache, and the alerts use `max`. `vmdns_source_enabled` before discovery would say "not served" without having asked. The alternative was to register the collector at startup and export 0 until the caches sync. It meets the letter of the practice, but adds a late `Bind` and a 0 that is not data. `vmdns_vms` (and the last-success timestamp, where 0 means "never") can start at 0, because they describe only this process; the collector and `vmdns_source_enabled` assert facts about the cluster.

| Metric | Type | Source | Meaning |
|---|---|---|---|
| `vmdns_vms{state}` | gauge | Per-key map | Opted-in VMs that this process has already reconciled, by State (the 7 values of §4). It is 0 before the leader's first passes and in the pod that is not the leader (the map starts empty, §7.4); the alerts use `max` |
| `vmdns_dnsendpoints{state}` | gauge | Collector at scrape time, over the unfiltered DNSEndpoint cache; only objects with ManagedLabel | `managed` (Ours), `stale` (Stale), `orphaned` (no ownerReference at all: orphaned by `--cascade=orphan` or created by hand) and `foreign` (any other form) |
| `vmdns_writes_total{verb}` | counter | `apply` | Successful create, update and delete |
| `vmdns_source_enabled{source}` | gauge | `SetSourceEnabled`, when the discovery gate passes (§5.1 step 4) | `vmnetcfg` and `kubeovn` (resource served, not just its group-version) and `static` (flag) |
| `vmdns_reconcile_errors_total` | counter | `apply` | API errors that need attention: 422, RBAC, 5xx, 429 and timeouts. It does not count stale-cache results (§6.5) |
| `vmdns_last_successful_reconcile_timestamp_seconds` | gauge | `OnChange` | Detects a stuck worker; the liveness probe does not see it |

**The collector.** It lists from the cache the DNSEndpoints with ManagedLabel in all namespaces. For each one it takes `VMNameForObject(name)`, looks up the VM in the cache to get the live UID and applies `dns.Classify`. Result: `Ours` → `managed`, `Stale` → `stale`, `Foreign` without ownerReferences → `orphaned`, anything else → `foreign`. If the name does not have the `vm-` prefix (`ok == false`), the object cannot be ours: `Classify` is not called and the VM is not looked up, and it counts as `orphaned` if it has no ownerReferences and as `foreign` if it has any.
- It covers what no reconcile looks at: an object with our label whose VM no longer exists stays published by ExternalDNS (the label filter lets it through). The `not_owned` state only appears while a VM with that name exists.
- Cost: one in-memory pass per scrape, O(number of DNSEndpoints).
- It is registered in the own registry, in the leader callback after `Start`. In the pod that is not the leader the `vmdns_dnsendpoints` series does not exist, and the alerts use `max`.

`writes_total` makes it possible to check in the scale test that the controller does not write in steady state; `source_enabled` shows which optional resources the discovery gate found. The number of records is not exported here: the ExternalDNS instance dedicated to the VM zone (§11.3) already reports record counts (`external_dns_source_records` and `external_dns_controller_verified_records`, by `record_type`). The bundled instance serves them on port 7979, with no Service.

**Own registry**, like vm-dhcp's [Code] vm-dhcp-controller@a04e7de pkg/metrics/metrics.go:68. `metrics.NewRegistry()` registers `collectors.NewGoCollector()`, `collectors.NewProcessCollector(...)` (RSS, to track OOMs) and the lasso metrics with `lassometrics.MustRegisterWithWorkqueue(reg)`, which includes the workqueue ones (`workqueue_depth`, `workqueue_longest_running_processor_seconds`, …) [Code] harvester@e8653cce7 vendor/github.com/rancher/lasso/pkg/metrics/register.go:23-41. **Deviation** from enabling lasso metrics with `CATTLE_PROMETHEUS_METRICS=true`. Reason: that variable only registers in `prometheus.DefaultRegisterer` (register.go:13-17), a registry this process does not serve, because the design requires its own registry. `MustRegisterWithWorkqueue(reg)` registers the same metrics in the own registry. The chart does not set that variable. `/metrics` serves only the own registry.

**Suggested alerts.** The README carries a `PrometheusRule` that is not part of the chart. `test/promtool/run.sh` checks that it equals `test/promtool/rules.yaml` and runs `promtool test rules` on it (§12), so the expressions live there and are not repeated here. They cover:
- a missing target, restarts and OOMKilled;
- VMs in `not_owned`, `name_conflict` or `rejected`; managed DNSEndpoints that are `orphaned` or `foreign`; a `stale` object for 15 min (the GC is not progressing);
- any increase of `vmdns_reconcile_errors_total` in 15 min (for example, RBAC removed on `dnsendpoints`). An isolated 409 does not fire it, because it does not count (§6.5);
- a stuck worker: one reconcile longer than 5 min (`VMDNSControllerWorkerStuck`), or no successful reconcile for 15 min while the queue has work (`VMDNSControllerNoRecentReconcile`). The second one requires pending work because `OnChange` only runs on events: in a quiet cluster up to the lasso resync (600 min) can pass without any pass, and an age-only alert would fire falsely;
- `VMDNSControllerNotStarted`: `vmdns_source_enabled` exists (a pod passed the gate) and `vmdns_dnsendpoints` does not (no pod registered the collector) for 15 min. It covers a pod that never wins the Lease and a leader stuck in its first cache sync, for example after an RBAC regression on a watched resource. lasso creates each workqueue only after its informer syncs [Code] github.com/rancher/lasso@v0.2.5 pkg/controller/controller.go:132-138,168-187, so neither case has `workqueue_*` series and the stuck-worker alerts cannot fire. `/readyz` does not cover it either, because it must not depend on the Lease.

**Logs.** logrus with the fields `vm`, `fqdn`, `state` and `action`. The details of a warning, including the namespace, name and UID of the other claimants of a name, go only to the log, which only admins read: at info level on the pass that emits the Warning event (once per transition), and at debug level on later passes. Each write is logged at info level with `vm`, `fqdn`, `state` and `action`, and passes without a write at debug level; in steady state there is nothing at info level per pass.

### 10.3 N17 without noise

N17 is a VLAN NIC with external DHCP or a static IP and no guest agent. No source has the address, so it cannot be resolved, only reported. The README states this limitation. `Decide` applies this table when step 6 of §6.2 finds no addresses. Rows are evaluated in order and the first one that matches wins:

| Condition | State | Warning | Requeue |
|---|---|---|---|
| No eligible NIC (pod network only) | `no_ip_source` | `NoIPSource`: "no interface on a VM network" | None |
| VMI nil (stopped), VMI with deletionTimestamp (shutting down), or with a phase other than Running | `waiting` | None | None; the VMI watch fires again |
| Running with `AgentConnected=True` | `waiting` | None | None: the agent is there, but the guest has no address yet |
| Running, without `AgentConnected`, with non-empty `status.guestOSInfo.name` | `waiting` | None | None: this VMI already saw an agent (reboot inside the guest, agent restarting); the reconnection updates the VMI and triggers another pass |
| Running, without `AgentConnected`, `Now - runningSince < AgentGrace` | `waiting` | None | `AgentGrace - elapsed` |
| Running, without `AgentConnected`, `Now - runningSince >= AgentGrace` | `no_ip_source` | `NoIPSource`: "interfaces <unsourced> have no IP source: no Managed DHCP, no Kube-OVN IP, no guest agent" | None |

- `runningSince` comes from `status.phaseTransitionTimestamps[phase=Running]`; if there is no Running entry, from `vmi.CreationTimestamp` (without this, the elapsed time would be infinite). `AgentConnected` comes from `status.conditions` [Code] harvester@e8653cce7 vendor/kubevirt.io/api/core/v1/types.go:279,283,704.
- **Why the deletionTimestamp row.** A VMI that is shutting down has a deletionTimestamp and stays in Running. The guest stops qemu-ga before the domain shuts down, and virt-handler removes `AgentConnected` as soon as the channel is not connected [Code] kubevirt/kubevirt@c3d19093 pkg/virt-handler/vm.go:785-798 (`RemoveCondition`, line 797). Without this row, the pass that change triggers would fall into the last row, and every orderly shutdown of a VLAN VM with an agent would emit a false `NoIPSource`. Source 3 of §6.4 already discards that VMI; the table treats it the same way. [Lab] On a stop, `AgentConnected` disappeared 2.5 s after the request and the phase reached Succeeded at 4.4 s (§14.4); the row does not depend on that window's length.
- **Why the `guestOSInfo` row.** A reboot from inside the guest keeps the VMI: the phase does not leave Running and `runningSince` stays at the original start. The agent disconnects and KubeVirt removes `AgentConnected`. [Lab] On the test cluster the IPs stayed in `status.interfaces` during such a reboot (§14.4). If a guest or a KubeVirt version clears them at that moment, the VM would go straight to `no_ip_source`. Only virt-handler writes `status.guestOSInfo`, from agent data, and it never empties it: it only overwrites it when the agent reports a non-empty, different OS name (vm.go:690-701); the domain's `OSInfo` comes from the agent updates (pkg/virt-launcher/notify-client/client.go:480-483). With that, N17 is inferred only if the agent was never seen on this VMI. Limit: an agent that does not report the OS leaves the field empty, and its VM goes back to the previous behavior on a reboot inside the guest.
- **Deviation** from limiting `NoIPSource` to the N17 case: the first row emits `NoIPSource` for an opted-in VM that has only the pod network. Reason: that limit exists to avoid false notices during startup, and this row comes from the VM spec, with no startup window and no grace period. Without the notice, a VM that asked for registration would never get it and nothing would say so. The message distinguishes the case ("no interface on a VM network").
- The rule applies only if the VM publishes no address. A VM with one NIC with a source and another in the N17 situation publishes the first and warns about nothing; the missing NIC shows in the content of the DNSEndpoint.
- `AgentGrace` is 5 min. On Harvester v1.10.0-rc4 with an Ubuntu 24.04 guest, the time from the VMI phase Running to `AgentConnected=True` was 17 to 22 s over six boots (median 17.5 s) [Lab], and 49 s on one first boot where cloud-init installs the agent (a single observation, not recorded). 5 min leaves a wide margin; it stays an internal constant until more guests are measured.
- After the notice there is no periodic requeue. With the §10.1 gate, the Warning is emitted once per transition, and `vmdns_vms{state="no_ip_source"}` stays as the durable signal.
- The README lists the limit and the paths that exist: corporate DHCP with DDNS and self-registration of AD-joined guests, outside Harvester; guest agent; Managed DHCP; the `static-ip` source (off by default; whether VMs on a VLAN carry the annotation is an open question, §13).

## 11. RBAC and configuration

### 11.1 RBAC

ClusterRole `harvester-vm-dns-controller`. It is justified because there are VMs in all namespaces.

| apiGroups | resources | verbs |
|---|---|---|
| `kubevirt.io` | virtualmachines, virtualmachineinstances | list, watch |
| `network.harvesterhci.io` | virtualmachinenetworkconfigs | list, watch |
| `kubeovn.io` | ips | list, watch |
| `externaldns.k8s.io` | dnsendpoints | list, watch, create, update, delete |
| `""` | events | create, patch |

- Role in `kube-system`, vm-dhcp style and not a ClusterRole with `*` [Code] harvester/charts@e082426b charts/harvester-vm-dhcp-controller/templates/rbac.yaml:110-153: `coordination.k8s.io` leases with `create` (resourceNames cannot restrict create, because the name is not known at authorization time), and `get` and `update` only on resourceNames `[vm-dns-controller]`. Without that limit the token could overwrite the Leases of kube-scheduler, kube-controller-manager and the other leaders in kube-system. client-go leader election gets and updates the Lease by name and creates it with that name. The manual runs on the test cluster (§12) used the earlier rule (get, create and update on all leases); the narrowed rule is checked by `test/chart/check.sh`, not on a cluster.
- Nothing on Secrets, CRDs, `dnsendpoints/status` or `*/finalizers`, and no write verb on `kubevirt.io`.
- No `get`: every read goes through the informer caches, which need only list and watch. [Lab] Every test on the v1.10.0-rc4 cluster ran with this role and logged no RBAC Forbidden outside the test that removed the write verbs on purpose (§12).
- Discovery needs no extra RBAC (`system:discovery`).
- Rules on absent CRDs do no harm, and they avoid changing the chart when an add-on is enabled later.

With `externalDNS.enabled`, the bundled ExternalDNS has its own ServiceAccount and ClusterRole `<fullname>-external-dns`, with the rules the upstream chart gives the crd source [Code] external-dns chart 1.24.0 templates/clusterrole.yaml:58-65:

| apiGroups | resources | verbs |
|---|---|---|
| `externaldns.k8s.io` | dnsendpoints | get, list, watch |
| `externaldns.k8s.io` | dnsendpoints/status | update |

- A ClusterRole, because the DNSEndpoints live in the namespace of each VM. No `events` rule: it only comes with event emission, which is not used.
- Nothing on nodes, pods, services or Secrets: the credentials reach the pod through `envFrom` and a volume, which need no RBAC.
- The same token pattern as the controller: `automountServiceAccountToken: false` on the ServiceAccount and `true` on the pod.
- The controller's role does not change, and still has nothing on Secrets or `dnsendpoints/status`.

### 11.2 Configuration

| Chart value | Flag / env | Default | Effect | Test that proves it |
|---|---|---|---|---|
| `zone` | `--zone` / `VMDNS_ZONE` | None; the chart uses `required` | Zone of every FQDN: at most 244 characters, IDNA-stable; outside that the process exits at startup | Unit (`NormalizeZone`, `FQDN`, `TestRunChecksTheFlagsFirst`), envtest (the leader test passes the zone in uppercase with a trailing dot) |
| `recordTTL` | `--record-ttl` | 300 | `recordTTL` of each endpoint, 1 to 2147483647 (the CRD maximum); outside that range the process exits at startup | Unit (`Endpoints`, `TestRunChecksTheFlagsFirst`), chart check (integer render from a values file) |
| `sources.staticIP` | `--static-ip-source` | false | Enables source 4 | §6.4 table, envtest (`vmdns_source_enabled{source="static"}` follows the flag) |
| `debug` | `--debug` | false | Log level | — |
| `service.metricsPort` | `--http-address` | `:8080` | Address of `/healthz`, `/readyz` and `/metrics` | envtest (an address in use ends the process) |
| — | `--no-leader-election` | false | Development only | envtest runs both modes |
| — | `--kubeconfig` | `$KUBECONFIG` or `~/.kube/config`, else in-cluster | Development | — |
| `image`, `resources`, `nodeSelector`, `tolerations`, `affinity` | — | §3 | Standard chart values, for the controller pod | Chart check (`resources`: a memory limit and no CPU limit) |
| `externalDNS.*` | ExternalDNS flags (§11.3) | `enabled: false` | The bundled ExternalDNS | Chart check: schema and template rejections per provider, the flags of each provider, the Secret, RBAC, token, security context and resources of the ExternalDNS pod, and no ExternalDNS object by default |

Internal constants, not flags. QPS 20, Burst 40, timeout 60 s and 2 workers stay constants after the [Lab] scale run (§12), for four reasons: the limit only set the bulk-load time (writes / 20 s); steady state writes nothing; a default ExternalDNS, which writes each DNSEndpoint status at its default of 5 QPS [Code] kubernetes-sigs/external-dns@c40894ac source/crd.go:176-183, pkg/apis/externaldns/types.go:356, is slower anyway; and vm-dhcp and the load balancer use the client-go defaults, while Harvester core uses `ratelimit.None` (harvester@e8653cce7 pkg/server/types.go:108,129). Reopen only on a user-reported need, with ExternalDNS also tuned. `AgentGrace` 5 min (§10.3), `ConflictRecheck` 5 min (§7.3), the discovery poll of 60 s, the label keys and `ObjectPrefix` are also constants.

The controller has five user-facing values: `zone`, `recordTTL`, `sources.staticIP`, `debug` and `service.metricsPort`. Each has a test that proves its effect, except `debug`, which only sets the log level. The zone is mandatory and has no default: a wrong default zone would publish into someone else's DNS. The `externalDNS` block configures the bundled ExternalDNS (§11.3); `test/chart/check.sh` asserts the render of each of its values.

### 11.3 ExternalDNS configuration

With `externalDNS.enabled`, the chart writes these flags and no value changes them:

| Flag | Value | Why |
|---|---|---|
| `--source=crd` | Fixed | Only DNSEndpoints (F2) |
| `--label-filter=dns.harvesterhci.io/managed-by=vm-dns-controller` | Fixed | Only our objects (C4) |
| `--policy=sync` | Fixed | The records of deleted VMs go away (§6.3). With the TXT registry, sync deletes only the records of its owner, so it is safe in a shared zone. `policy` is not a value |
| `--registry=txt`, no `--txt-prefix` or `--txt-suffix` | Fixed | TXT ownership with the default TXT name (BYO list below) |
| `--txt-owner-id` | `externalDNS.txtOwnerId`, required | ExternalDNS would use `default` |
| `--migrate-from-txt-owner` | `externalDNS.migrateFromTxtOwner`, only when set | Adopts the records of an old owner |
| `--domain-filter` | `zone`, or `externalDNS.domainFilter` (`zone` or a parent) | It also limits what a labeled DNSEndpoint can publish with these credentials (N21) |
| `--provider` | `externalDNS.provider`, required | |
| `--interval` | `externalDNS.interval`, `1m` | No `--events`: an event-driven sync would publish at once the short address gap of a restarting VM (§6.3) |
| `--kube-api-qps=20`, `--kube-api-burst=40` | Fixed | The controller's rate. The client-go default (5 QPS) takes about 200 s per 1,000 status writes |

| Provider | Flags from the chart | Secret keys or files |
|---|---|---|
| `rfc2136`, auth `tsig` (BIND) | `--rfc2136-host`, `--rfc2136-port`, `--rfc2136-zone` (`rfc2136.zone`, or `zone`), `--rfc2136-axfr`, `--rfc2136-tsig-keyname`, `--rfc2136-tsig-secret-alg` | `EXTERNAL_DNS_RFC2136_TSIG_SECRET` |
| `rfc2136`, auth `gss-tsig` (Active Directory) | Host, port, zone and AXFR, plus `--rfc2136-gss-tsig`, `--rfc2136-kerberos-realm`, `--rfc2136-kerberos-username`, and `krb5.conf` from a ConfigMap | `EXTERNAL_DNS_RFC2136_KERBEROS_PASSWORD` |
| `rfc2136`, auth `none` | Host, port, zone and AXFR, plus `--rfc2136-insecure` | None: no Secret is mounted |
| `pdns` | `--pdns-server`, `--pdns-server-id` | `EXTERNAL_DNS_PDNS_API_KEY` |
| `aws` | `--aws-zone-match-parent` always, `--aws-zone-type` when set, `AWS_DEFAULT_REGION` | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` |
| `cloudflare` | `--zone-id-filter=<cloudflare.zoneID>`, `--cloudflare-proxied` when set | `CF_API_TOKEN` |
| `azure`, `azure-dns`, `azure-private-dns` | `--azure-config-file=/etc/external-dns/credentials/azure.json`, `--zone-name-filter=<azure.zoneName, or zone>` | File `azure.json` |
| `google` | `--google-project`, `GOOGLE_APPLICATION_CREDENTIALS=/etc/external-dns/credentials/credentials.json` | File `credentials.json` |
| Another in-tree provider | None: its flags go in `extraArgs` | Its own |

- **`--rfc2136-axfr` always.** Without it ExternalDNS cannot list the zone and never updates or deletes, whatever the policy [Code] kubernetes-sigs/external-dns@c40894ac provider/rfc2136/rfc2136.go:138-141.
- **Parent zones.** rfc2136 applies the domain filter record by record, so `--rfc2136-zone` can be the parent. aws, azure, cloudflare, google and pdns match it against the name of the provider's zone, and a filter of `vms.example.com` does not match `example.com` (endpoint/domain_filter.go:134-154). So aws always gets `--aws-zone-match-parent`, azure gets `--zone-name-filter`, and cloudflare gets `--zone-id-filter`, which skips that match. google and pdns need a zone named exactly `zone`, or `externalDNS.domainFilter` set to the parent, which lets a labeled DNSEndpoint publish anywhere in it (N21).
- **Active Directory** is rfc2136 with GSS-TSIG. ExternalDNS takes a user and a password, not a keytab. The zone transfer is not signed, so the zone must allow transfers to the node addresses; Kerberos needs TCP and UDP 88 to the domain controller and clocks in sync. A shared TSIG key with Active Directory is not offered. Untested: the test clusters had no Active Directory.
- **Cloud providers** take static credentials, because Harvester has no workload identity. Untested.
- **Owner ID.** Required, unique per instance and per cluster, and stable. At its first sync ExternalDNS deletes every record of its owner that no DNSEndpoint asks for [Lab] (§12). Reusing an owner therefore adopts its records in place only when the DNSEndpoints for those names already exist, as in a move from a BYO instance that served this controller. Otherwise the records go and come back when the controller writes the DNSEndpoints, about one interval of NXDOMAIN. The controller cannot hold ExternalDNS back until then: `/readyz` turns ready on discovery, before the first reconcile. `migrateFromTxtOwner` is expected to behave the same [Inference].
- **Other instances**, in both modes, exclude the VM zone (`--exclude-domains=<zone>`) and use another `--txt-owner-id` (C5).
- **From BYO to the bundled instance.** The README takes the user's instance off the zone first: 0 replicas, or `--exclude-domains=<zone>`, with which ExternalDNS ignores the records outside its filter instead of deleting them. Never by changing only its `--label-filter`: with the same owner, sync and a filter that covers the zone, its next sync deletes every VM record. Then one Addon change enables the bundled instance, with the old owner if the old instance is at 0 replicas, or with a new owner and `migrateFromTxtOwner`. A new owner without migration cannot update or delete the existing records, because ExternalDNS skips the records of another owner without an error [Code] kubernetes-sigs/external-dns@c40894ac plan/plan.go:236-238,262-274; only new names get published.

**Bring your own ExternalDNS** (`externalDNS.enabled: false`). This list goes in the README; the controller does not check it.

- `--source=crd` and `--label-filter=dns.harvesterhci.io/managed-by=vm-dns-controller`. Without the filter, any DNSEndpoint with the same name, type and TTL is silently merged with ours.
- **Instance dedicated to the VM zone.** `--label-filter` is a single flag per instance and applies to all its sources, Services included [Code] kubernetes-sigs/external-dns@c40894ac source/service.go:117. A single instance with `--source=service` would stop publishing the Services that do not carry our label.
- `--domain-filter=<zone>`, a `--txt-owner-id` specific to this instance, and `--policy=sync` for the §6.3 lifecycle. `--policy` has no default, and with `upsert-only` old records remain.
- With the rfc2136 provider (BIND, AD), `--rfc2136-axfr`. Without it ExternalDNS cannot list the zone and never updates or deletes, whatever the policy [Code] kubernetes-sigs/external-dns@c40894ac provider/rfc2136/rfc2136.go:138-141. The [Lab] runs used the flag with BIND; a run without it was not tried.
- PTR records, if wanted: the global `--create-ptr` (there is no rfc2136-specific flag in v0.24.0, pkg/apis/externaldns/types.go:598), `PTR` in `--managed-record-types` next to `A` and `AAAA`, and the reverse zone in `--domain-filter` and, for rfc2136, as another `--rfc2136-zone` [Lab].
- ExternalDNS v0.24.0 or later, which ships the CRD validation the output is tested against. The chart installs the v0.24.0 CRD, and what Helm does with an existing one depends on its version (§3). When upgrading ExternalDNS, the CRD is reapplied by hand because Helm does not upgrade CRDs.
- `--txt-prefix` and `--txt-suffix` unset. `AffixNameMapper.ToTXTName` writes the affix around the first label [Code] kubernetes-sigs/external-dns@c40894ac registry/mapper/mapper.go:95-117, and the 58/248/244 limits leave room only for the default `<type>-` prefix. With an affix, the TXT name of the longest names is dropped (registry/txt/registry.go:344-366) or too long for DNS, and those records have no owner.
- The other instances (for example, the one from KB #124 for LB Services) exclude the VM zone (`--exclude-domains=<zone>`) and use another `--txt-owner-id`.
- `--kube-api-qps` and `--kube-api-burst` sized for the number of VMs. With the client-go defaults (5 QPS, burst 10), 1,000 writes take about 200 s.

## 12. Test plan

**Pure table tests (`pkg/dns`, testify): they come first and are the majority.**

| Function | Rows |
|---|---|
| `NormalizeZone`, `FQDN` | Valid; trailing dot; uppercase zone; empty; VM name of 58 and of 59; label of 64; FQDN of 248 and of 249; zone of 244 and of 245; VM name with a dot; numeric first character (RFC 1123 allows it); `_`, `*` and non-ASCII; xn-- label that is not valid IDNA (`xn--h09b`, rejected); valid IDNA (`xn--mnchen-3ya`) and `vm--01` (accepted) |
| `VMKeyForFQDN` | Round trip with `FQDN`; another zone; zone suffix without a label boundary (`xvms.example.com`); 1 or 3 labels; invalid label; trailing dot; uppercase; VM name of 58 and of 59; FQDN of 248 and of 249 |
| `ObjectName`, `VMNameForObject` | Round trip; no prefix; only the prefix |
| `FQDNsOf` | Without ManagedLabel → nil; uppercase; trailing dot (`web01.prod.zone.` gives the same key as `web01.prod.zone`); surrounding spaces; fullwidth letters and ß mapped to ASCII as the planner does (`web01`, `strasse`); a label ToASCII reports as invalid (`VM--01.`) kept as `vm--01`; two endpoints A and AAAA with the same name |
| `Classify` | Each row of §8.1, including `kubevirt.io` ownerRef in v1 and v1alpha3, non-controller ownerRef, another label value and `liveUID == ""` |
| `Addresses` | Precedence matrix (4 sources × present/absent per NIC); MAC from the spec or from the annotation; spec MAC in uppercase or with hyphens, copied as-is to the vmnetcfg `status.macAddress` and to the Kube-OVN `spec.macAddress`: the `Allocated` vmnetcfg is ignored and the NIC falls to source 3, while Kube-OVN joins anyway; vmnetcfg with deletionTimestamp, without ownerReferences or with another VM's UID (ignored); Kube-OVN IP with deletionTimestamp (ignored); MAC that does not parse (does not join by MAC, does join by name in the VMI); broken annotation JSON; vmnetcfg Pending and Stale; vmnetcfg entry of another network than the NIC's Multus `networkName` (ignored, the NIC falls to the next source); Kube-OVN v4+v6; VMI outside Running; VMI IPv6 discarded; static on and off; invalid strings; loopback, 169.254, fe80, multicast and `::` discarded; RFC 1918 and ULA kept; IPv6 with mapped IPv4; pod network excluded; guest-only interface excluded; same output with any permutation of the input slices |
| `Endpoints` | Order, deduplication, A/AAAA split, TTL present, empty → nil; golden JSON bytes |
| `Decide` | One row per branch of §6.2 and §10.3: opt-out with Ours/Foreign/Absent; deletionTimestamp; deletionTimestamp with the `orphan` finalizer and `Ours` (`None`, State `""`, no Warning); invalid name; Stale; Foreign; no NIC; stopped; VMI in Running with deletionTimestamp and without `AgentConnected`, long after the grace period (`waiting`, no Warning or requeue); Running without `AgentConnected` with `guestOSInfo.name` set, past the grace period (`waiting`); Running without a Running entry in `phaseTransitionTimestamps` (the grace period counts from `creationTimestamp`); starting within and past the grace period; agent connected; C3 keeps and C3 does not add; published with Create, Update and None. Each row checks Action, State, Warning reason and RequeueAfter. Property: calling twice with the same input gives the same result |
| `resolveByName`, `resolveIP`, `resolveEndpoint` | Each row of §5.4, with object and with `obj == nil`: VMI and vmnetcfg with nil give `ns/name`; IP with nil gives nothing; DNSEndpoint with nil and the `vm-` prefix gives the VM, without the prefix gives nothing; DNSEndpoint with ManagedLabel also gives the victim through `VMKeyForFQDN` |
| `Metrics.Report` | First state with a Warning → emits; same pair → does not emit; the message changes (from "kept" to "not published") → emits; goes through a state without a Warning and back → emits; `Forget` deletes the entry |
| Collector | Object Ours, Stale, without ownerReferences, with an ownerRef of another kind, without label (does not count), with the VM absent; name without the `vm-` prefix without ownerReferences (`orphaned`) and with some (`foreign`) |

**Reconcile tests (`pkg/controller/vm`, fake clientset with the `pkg/util/fakeclient` adapters, Harvester style):**
- Create with label and ownerRef in a single call; second pass without writes.
- An Update reverts a manual edit (`OnChange` called directly; the watch that triggers it is an envtest case).
- Delete carries UID and resourceVersion preconditions.
- Foreign and Stale objects get zero writes, and so does the `Ours` object of a VM with deletionTimestamp and the `orphan` finalizer.
- A labeled object of the same name in another namespace that publishes the FQDN is a claimant: with our object, "kept" and no write; without it, "not published" and no write.
- A `PrependReactor` for each §6.5 error class checks the returned error or nil, that a transient error emits no event and does not change `vmdns_vms`, and that a 422 gives `rejected` and `DNSEndpointRejected`. It also checks the "Counts" column: AlreadyExists on Create, 409 or NotFound on Update and 409 on Delete return an error without moving `vmdns_reconcile_errors_total`; a Forbidden by RBAC and a 422 move it; a Forbidden with the NamespaceTerminating cause does not. Every row also checks that `vmdns_writes_total` does not move, since no write succeeds.
- The fake recorder sees exactly the expected reasons, once per transition.
- `EnqueueAfter` is called with the expected delays (fake VM controller).
- Permuted event order: VMI before vmnetcfg, Kube-OVN IP before the VMI. The final result is the same.

**Discovery tests (`pkg/config`, a real discovery client against a fake apiserver):** a discovery that fails N times keeps the gate waiting, and the gate passes once the API is served; the gate delay doubles and stops at its maximum; a hung request ends with the context; an ended context ends the gate with its error and no discovery warning. During the `WaitForAPIChange` poll an error does not count as a change and the task does not end, and a stop during a poll returns nil with no warning. NotFound for an optional group-version is "not served", not an error. `kubeovn.io/v1` served only with `configurations` (what the installer leaves without Kube-OVN): `KubeOVNIP=false`, no error. `ips` appears in that same group-version: `WaitForAPIChange` returns the change.

**envtest (kube-apiserver 1.36, the exact v0.24.0 DNSEndpoint CRD, and the VM and VMI CRDs exported from a Harvester of the target version):**
- Every shape we produce is accepted: A, AAAA, 58-character VM name and 248-character FQDN (the CRD itself allows 253; the 5 characters below it are the TXT registry prefix).
- Zero writes in steady state. It detects any CRD default that causes an Update loop.
- The copied Go types round-trip against the CRD, and a field the CRD defines and our type lacks fails the test.
- A concurrent Update gets 409 and converges.
- Restart in the middle of loading N VMs: the records of VMs that did not change are not deleted, and every object always has label and ownerRef.
- Two writers without leader election (two Handlers on the same apiserver): stable result, the 409s are retried and foreign objects stay intact.
- DNSEndpoint CRD absent: `/healthz` answers, `/readyz` returns 503 until the gate passes, and `/metrics` already serves the `vmdns_*` series at 0, without `vmdns_source_enabled` or `vmdns_dnsendpoints`. When the CRD is created it becomes ready and `vmdns_source_enabled` appears with what discovery returned. A second run with the static source off reads `vmdns_source_enabled{source="static"}` 0.
- vmnetcfg CRD created later: the process exits and comes back with the cache. Without leader election that exit is an error; with leader election it is 0 (next bullets).
- With leader election: the process takes the Lease (holder = hostname), publishes with a zone typed in uppercase with a trailing dot (records use the normalized zone), and on an API change exits 0 with the Lease released.
- An HTTP address in use ends the process with the error, with and without leader election.
- A SIGTERM during the first cache sync (a user that can discover but not list) exits 0, not fatal.
- The DNSEndpoint watch requeues the VM: a deleted `vm-<name>` is recreated, a hand edit is reverted, and a VM blocked by a squatter is published once the squatter goes, long before `ConflictRecheck`.
- Stopping a controller stops its event broadcaster.
- The controller child process ends with its parent test binary.
- CRD `configurations.kubeovn.io` installed without `ips.kubeovn.io`: `Start` completes, without an IP cache, and `vmdns_source_enabled{source="kubeovn"}` reads 0. When `ips.kubeovn.io` is created, the process exits and comes back with the cache.
- `/metrics` serves `workqueue_depth` of the lasso queues after `Start`. It fails if some dependency called `workqueue.SetProvider` earlier.
- Real recorder: `Management.NewRecorder` emits a Warning on a VM and a `core/v1` Event appears in the VM's namespace with `involvedObject.kind=VirtualMachine`. It fails if `config.Scheme` does not register kubevirt.io/v1; `record.NewFakeRecorder` does not build the reference and does not detect it.

**Cluster checks, run by hand.** The design planned a k3d suite with a CI job (the chart as published, real GC, ExternalDNS v0.24.0 with the inmemory provider). The repo has no such suite and CI runs no cluster test. Instead, each check below ran once by hand on the v1.10.0-rc4 test cluster, with the chart from `chart/` and ExternalDNS v0.24.0 with the rfc2136 provider and BIND [Lab]. Those runs, and the scale run below, used an earlier commit of the code and chart. Of the later changes, the name limits and the vmnetcfg network join have unit tests; for the narrowed Lease rule, the read-only root filesystem and the memory limit, the chart check only asserts the render. [Lab] A later smoke test on the same cluster, with the current code and chart, ran them once by hand: the pod runs as 65532 with a read-only root filesystem, the 768Mi memory limit and no CPU limit; with the narrowed Lease rule, leadership passes to the new pod on a rollout and on a leader pod delete, the leader creates a deleted Lease again, and no pod logs a Forbidden; a 58-character VM name gets its record and a 59-character name gets `DNSNameInvalid` and none; Managed DHCP VMs get and keep their records through the vmnetcfg `networkName` join. It did not repeat the scale run or the checks below. envtest and the process tests run as cluster-admin, so no automated test checks that the chart ClusterRole and Role are sufficient.
- The ClusterRole is sufficient: no RBAC Forbidden in any controller log, up to 12,004 VMs, outside the deliberate test below. It is minimal by review.
- When the VM is deleted, the reconcile or, with the controller scaled to 0, the GC deletes the DNSEndpoint, and ExternalDNS deletes the record.
- With `--label-filter`, a DNSEndpoint without the label is not published.
- C3 end to end, in both orders: the copy first (our object is not created, "not published") and our object first ("kept"; ExternalDNS merges both targets while the copy exists).
- Orphan with `--cascade=orphan`, with a test finalizer that holds the VM in Terminating like the core ones: the DNSEndpoint still exists, without ownerRef, `vmdns_writes_total{verb="delete"}` does not change and `vmdns_dnsendpoints{state="orphaned"}` goes to 1. Everything stays the same after removing the test finalizer and after the VM disappears.
- When the controller is uninstalled (`helm uninstall`, standing in for disabling the add-on) the records remain, and the README uninstall loop reaches 0.
- With the controller uninstalled, delete a VM and then a namespace with VMs: both finish deleting (no finalizer of ours, https://github.com/harvester/harvester/issues/12425).
- Remove the write verbs on `dnsendpoints` from the ClusterRole: `vmdns_reconcile_errors_total` rises on every pass that tries to write, and equals the lasso `has_error="true"` count.

[Lab] The add-on with the bundled ExternalDNS v0.24.0 (rfc2136 with TSIG, against BIND) ran once by hand on a single-node Harvester v1.10.0 test cluster, through the Addon object itself, with the chart served by an HTTP chart repository inside the cluster. The CRD, Secret and CRD deletion cases ran on k3s, through a HelmChart with the packaged chart. What they showed, and the design follows:
- Harvester v1.10.0 runs the add-on job with klipper-helm v0.14.2, which carries Helm v4.3.3. With no CRD before, `crds/` created it with the field manager `helm`.
- An HTTP server inside the cluster, serving the chart `.tgz` and `index.yaml`, works as the Addon `spec.repo`: the air-gapped path of the README.
- Enabling without `zone`: the Addon showed InProgress and the job failed with "zone is required: ..."; a `valuesContent` edit was rejected ("an existing operation is in progress"); after about 3 minutes (`backoffLimit` 5) the Addon showed OperationFailed and stayed in Enabling. A `valuesContent` edit was then accepted and changed nothing. Disable, fix and enable recovered, and the next install took 7 s. The failed install had already created the CRD.
- Opt-in published the A record with the owner in its TXT record at the next sync; opt-out deleted it at the next sync.
- Reusing the owner of records that no DNSEndpoint backed yet: the first sync, 2 s after the install and before the controller had started, deleted all of them, the records of VMs never opted in included. The records of opted-in VMs came back at the first sync after the controller wrote their DNSEndpoints. A record of that owner whose DNSEndpoint existed was rewritten in place, without a skip.
- Disable: no controller or ExternalDNS pod and no release; the DNSEndpoints, the CRD and the Secret stayed, and so did the records in BIND. Enable with the same values: the first sync found "All records are already up to date", with no gap.
- A missing Secret left the ExternalDNS pod in `ContainerCreating` with `FailedMount` events, while the install reported success.
- Helm 4 applied `crds/` over an existing CRD; with a different CRD applied by another field manager, the install failed with a server-side apply conflict. Helm 3 skipped the existing CRD, and an upgrade applied `crds/` in neither.
- Deleting the DNSEndpoint CRD deleted every DNSEndpoint, and ExternalDNS then deleted the records.

PowerDNS ran on k3s only (create, update and delete against PowerDNS Authoritative 5.0). Not run on a cluster: Active Directory (GSS-TSIG), rfc2136 with auth `none` and the cloud providers. ExternalDNS resources are not measured.

The alert side is automated in `test/promtool/rules_test.yaml`: with a rising `vmdns_reconcile_errors_total` the errors alert fires; `VMDNSControllerNoRecentReconcile` does not fire with `workqueue_depth` at 0 even if the last success is hours old; an isolated 409, with `vmdns_reconcile_errors_total` flat (the 409 does not count, §6.5) and an increase of `lasso_controller_total_handler_execution{has_error="true"}`, does not fire the errors alert; `VMDNSControllerNotStarted` fires for a pod with the gate passed and no collector, and not during a rollout where the leader has one.

**Versions.** Planned: envtest and the cluster checks for Harvester N = v1.10 (the fixtures come from v1.10.0-rc4, and the bundled ExternalDNS ran on v1.10.0) and N+1 (master), each with its own VM and VMI CRDs and VMI fixtures. v1.9.x is not tested. RKE2 is the same in origin/v1.10 and in master (v1.36.6+rke2r1, `scripts/version-rke2`), so envtest 1.36 works for both. Today there is no N/N+1 matrix: CI runs one envtest job, with one set of CRDs (`test/envtest/crds/`: the Harvester CRDs exported from v1.10.0-rc4 and the v0.24.0 DNSEndpoint CRD) and one set of fixtures (`test/fixtures/v1.10.0-rc4/`, exported from v1.10.0-rc4): Managed DHCP, Kube-OVN, Kube-OVN with two NICs, VLAN with agent (including shutting down and after a reboot inside the guest) and VLAN without agent. The `Addresses` and `Decide` tests also run on those fixtures.

**CI greps.** The lint job fails on `OnRemove(`, `AddFinalizer`, `SetControllerReference` or `CreateOrUpdate` in `pkg/`. `test/chart/check.sh` (helm, yq and jq, no cluster) runs `helm lint` and the schema rejections, and checks the render: no write verb on `kubevirt.io`, `network.harvesterhci.io` or `kubeovn.io`; across Role and ClusterRole, the only rules on leases are `create` without resourceNames and `get`, `update` with resourceNames `[vm-dns-controller]`; `recordTTL` and `externalDNS.credentials.revision` from a values file render as integers; for the controller and ExternalDNS pods, only the pod mounts the token, a read-only root filesystem, and a memory limit with no CPU limit. For ExternalDNS it also checks: the schema and template rejections of each provider's required values, the `extraArgs` guard, the fixed flags once each with a domain filter equal to `zone`, the flags of each provider and of parent zones, the Secret as variables and volume together (and neither with auth `none`), the krb5 ConfigMap only with GSS-TSIG, a ClusterRole with only the two DNSEndpoint rules, a pod the controller Service does not select, no ExternalDNS object by default, and the chart CRD equal to the envtest copy. CI runs it with Helm 3 and Helm 4. The `validate-ci` job runs `go generate` and `go mod tidy` in the builder image. The image job builds a host-arch image and fails unless its configured user is 65532:65532.

**e2e (on a Harvester cluster, with the vm-dhcp add-on pattern; before leaving experimental, Deviation in §3):** enable the add-on with a zone; VM with Managed DHCP: record before boot, kept when it is stopped; VM with Kube-OVN: record; VLAN VM with guest agent: record after boot, which disappears when it is stopped without any `NoIPSource`, a reboot from inside the guest does not emit `NoIPSource` either, and on a restart count writes and seconds of NXDOMAIN; VLAN VM without agent: `NoIPSource` exactly once after the grace period and no record; opt-out and VM deletion delete the record; disable the add-on and then delete a VM and a namespace (#12425); with the bundled ExternalDNS, disable and enable with the same owner, and an Addon with a missing value (OperationFailed and its exit). These tests are not automated yet. [Lab] Each case ran once by hand on the test cluster, with `helm uninstall` standing in for disabling the Addon object, except the bundled ExternalDNS cases, which used the Addon itself (above); the restart numbers are in §13.

**Scale (before leaving experimental; Deviation in §3):** 1k and 10k synthetic VMs. Measure peak RSS against N (the first run set the chart memory request and limit, §3; repeated runs with running VMs check it); convergence after the load and after a restart; `apiserver_request_total` by verb and `vmdns_writes_total`, with zero writes in steady state; `lasso_controller_total_handler_execution{handler_name="vm-dns-controller",has_error="true"}` minus `vmdns_reconcile_errors_total`, which gives the frequency of stale-cache results (§6.5) only if the run had zero 422s and zero cache errors (any 422 fails the scale test); per-minute churn of VMI status; time from the VM to the DNS answer.

[Lab] First run on the v1.10.0-rc4 test cluster, one run per step, with halted opted-in VMs that carry a Multus NIC and a `static-ip` annotation (so they produce writes without a VMI). Each step added its VMs to those of the previous steps, with 12 parallel `kubectl create`; the load took 36 to 154 s and overlapped the controller:

| Step | VMs added (total) | Peak RSS | Converged, from load start / after load end | Converged after restart | Steady-state writes | Errors and 422s |
|---|---|---|---|---|---|---|
| 1 | 1,000 (1,000) | 87 MiB | 62 s / 22 s | 8.6 s | 0 in 300 s | 0 |
| 2 | 4,000 (5,000) | 168 MiB | 204 s / 81 s | 7.6 s | 0 in 300 s | 0 |
| 3 | 5,000 (10,000) | 266 MiB | 255 s / 99 s | 6.1 s | 0 in a repeated 600 s window; the first 300 s window had 1 delete and 1 create for a running VLAN VM with the guest agent whose guest restarted its network during an OS update (§13) | 0 |
| 4 | 2,000 with ~10 KB objects (12,000) | 331 MiB | 97 s / 37 s | about 6 s | 0 in 120 s after the restart | 0 |

"Converged after restart" counts from the pod delete command and includes about 3 s of pod termination. The times from load start match each step's writes divided by 20 (50 s, 200 s and 250 s for the first three steps) within 4 to 12 s, at about 5 ms of CPU per VM. That match is why this design reads the client rate limit (QPS 20) as the bound [Inference: QPS was not varied]. By the same arithmetic, 10,000 VMs from an empty cluster would take about 500 s [Inference]. The `has_error="true"` series never appeared at scale, so no stale-cache results were seen. Memory grows about 20 KiB per small VM over a base of about 65 MiB. Still open before preview: running VMs (each adds a VMI about the size of its VM) and repeated runs.

## 13. Risks and open questions

| Topic | Why it matters | How it closes |
|---|---|---|
| N17: VLAN without IPAM or agent | Those VMs are not registered. It is the main limit of the add-on | The README states it. Open question: whether `static-ip.harvesterhci.io/<nic>` is a valid source on VLAN without Managed DHCP. Until that is settled, source 4 stays off by default |
| Rejecting VM names that are not DNS labels | VMs with dots or with names longer than 58 characters get no record. How many there are is not verified | Measure on real clusters. If it bothers users, sanitize with a winner per namespace (the claimants and a total order go into `Decide`, and the shell does not change) |
| Name overrides (annotation or `spec.hostname`) | They reintroduce collisions between VMs and, with them, the claims machinery, including the loser that waits forever | Possible stage 2, only on a user request: the claimants and a total order go into `Decide`, and the shell does not change |
| Address gaps with the VMI as the only source | The record is deleted while the VMI reports no IPv4 for the NIC, and with `--policy=sync` the name returns NXDOMAIN if an ExternalDNS sync falls in that window | [Lab] A restart through the `restart` subresource cost 2 writes (one delete, one create) and 30.7 s of NXDOMAIN; a stop and start, 91.9 s. During the 10k scale run, a running VLAN VM with the guest agent lost its record for 10 s with no restart: an OS update in the guest restarted the network service and the guest agent together, the guest had no IPv4 for 1.1 s, and the guest-info poll that KubeVirt runs when the agent connects fell inside that window. The controller deleted the record and created it again on the next poll, 10 s later. No ExternalDNS sync fell inside the 10 s, so DNS did not change. [Inference: the VMI status in that window was not captured; Delete is the only outcome of `Decide` for that VM with no address.] KubeVirt polls the agent right after it connects, then after 10, 20, 40 and 80 s, then every 120 s [Code] kubevirt/kubevirt@v1.9.0 pkg/virt-launcher/virtwrap/agent-poller/agent_poller.go:48,239-272,393-397, cmd/virt-launcher/virt-launcher.go:369, so a guest whose address comes back later stays unpublished until a later poll [Inference]. This is F5 working as written. A "hold" rule (while a running VMI that saw an agent reports no address, keep the targets of our DNSEndpoint) would close this case, but it contradicts F5 and keeps a name on an address the guest may have lost, which external DHCP can lease to another host. It does not cover a restart: the restart deletes the VMI, and the pass without a VMI deletes the record. Closing that window would need the VM status (for example `printableStatus`), which the design does not read. Keep F5 and revisit on user reports |
| Shape of `ips.kubeovn.io` for secondary NICs | In v1.14.10, `IPSpec` also has `AttachIPs` and `AttachMacs` [Code] harvester@e8653cce7 vendor/github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1/ip.go:35,37. If a NIC appears there and not as its own IP, the join by `spec.macAddress` does not find it [Inference] | [Lab] On v1.10.0-rc4, with Kube-OVN as a secondary CNI, each NIC of a two-NIC VM is its own IP object whose `spec.macAddress` equals the VM spec MAC, and `attachIps`/`attachMacs` are empty. Still open: Kube-OVN as the primary CNI, and `enableKeepVMIP=false` |
| vm-dhcp or kubeovn-operator disabled after use | The frozen vmnetcfg objects or IPs that remain win over the agent's IP (§8.2). The deletionTimestamp and ownerRef check covers only part of it | [Lab] vm-dhcp on v1.10.0-rc4: disabling leaves the CRDs, the IPPool, every vmnetcfg (still `Allocated`, with its finalizer), the agent pod and both webhook configurations; the validating webhook keeps `failurePolicy: Fail` with its Service gone. A VM deleted meanwhile leaves its vmnetcfg stuck with a deletionTimestamp and the old VM UID, which the deletionTimestamp and UID checks ignore. Re-enabling recovers. Still open: disabling kubeovn-operator, and whether the README is enough |
| VMs with only the pod network | They stay in `no_ip_source` without a record. It can surprise someone who uses only the management network | README in a visible place. Measure on real clusters how many opted-in VMs have no Multus NIC |
| VM labels: whether the UI puts them in the VM metadata or only in the template | Opt-in UX. `kubectl` works either way | Read in harvester-ui-extension v1.10.0-rc4 (not clicked through): the "Labels" tab writes the VM `metadata.labels`, which is where the opt-in label must go; "Instance Labels" writes only `spec.template.metadata.labels`, and the backend copies nothing between them. The README must say which tab to use |
| DNSEndpoint v0.24.0 CRD defaults | If they change the stored spec, there is an Update loop | Steady-state test in envtest |
| `AgentGrace` and `ConflictRecheck` | N17 noise versus delay; cost of rechecking | [Lab] Running to `AgentConnected=True`: 17 to 22 s over six boots, 49 s on one first boot that installs the agent (a single observation, §10.3). The condition has a null `lastTransitionTime`, so only the observation time is available. `ConflictRecheck` is still unmeasured |
| Churn of the VMI `status.interfaces` and memory with running VMs at 1k/10k | No-op passes; the 768Mi limit rests on an estimate for running VMs (§3) | [Lab] The first scale run measured halted VMs (§12). Repeat it with running VMs before preview |
| In-memory notices only (per-transition events + gauges) | It is a known limitation that the VM owner loses the signal when the event expires. It is an open question whether that is acceptable without a status | The least invasive alternative is an annotation on our DNSEndpoint, which does not cover VMs without a DNSEndpoint |
| No N6 webhook | A namespace-to-suffix admission check is a common safeguard | With derived names there is no suffix to choose; the remaining risk is RBAC on `dnsendpoints` (N21) |
| N20: restoring or cloning a VM | With derived names it cannot duplicate an FQDN. A restore that recreates the VM with the same name goes through Stale | Document. The records are rebuilt from the VMs (DR) |
| N28: one zone per cluster and one `--txt-owner-id` per instance | If two clusters share a zone, or two instances share an owner, each takes the other's records as its own and sync deletes them [Inference] | `externalDNS.txtOwnerId` is required with the bundled instance; the README covers BYO |
| Reusing an owner whose records no DNSEndpoint backs yet | The first sync deletes them, and they come back when the controller writes the DNSEndpoints: about one interval of NXDOMAIN [Lab] (§12) | The README says it. A start gate for ExternalDNS would close it; `/readyz` cannot, because it turns ready before the first reconcile |
| Disabling the add-on with the bundled ExternalDNS | The records stay frozen in DNS, with no running owner [Lab] | The README cleans up before the disable (§8.2), and NOTES repeats it. A pre-delete hook is rejected for now (§14.1) |
| A DNSEndpoint CRD of another version before the install | Helm 3 skips it and the old schema stays. Helm 4 applies ours server-side, and another field manager's different values make the install fail, with the Addon in OperationFailed [Lab] (§12) | The README applies the chart's CRD over it as the `helm` field manager before enabling (not run on a cluster) |
| A release that ships the CRD as a template, or a hand delete of the CRD | Deleting the CRD deletes every DNSEndpoint, and a running ExternalDNS then deletes every record [Lab] (§12) | The README warns, and scales such a release to 0 instead of uninstalling it |
| A schema or `required` error through the CLI | InProgress while the job retries, then OperationFailed; values saved after that are ignored [Lab] (§12) | The README gives the exit: disable, fix, enable. A future add-on page validates before saving |
| A missing Secret or a wrong key | ExternalDNS does not start (`ContainerCreating`, `FailedMount`) or fails to authenticate, while the Addon reports success [Lab] | README and NOTES: the pod events and the ExternalDNS log |
| A replaced Secret without a new `credentials.revision` | ExternalDNS keeps the old credentials: there is no HelmChart update | The README asks for the revision or a `rollout restart` |
| Flags through the Secret | `envFrom` lets a key add a flag the chart does not pass, such as `EXTERNAL_DNS_REGEX_DOMAIN_FILTER`, which overrides the domain filter (N21) | Accepted: whoever writes that Secret is already an administrator. The README says it |
| Active Directory, rfc2136 with auth `none` and the cloud providers | Never run on a cluster; rfc2136 with TSIG against BIND ran on Harvester, PowerDNS on k3s | Marked untested in the README, with the Active Directory requirements |
| No add-on page in the Harvester UI | A standalone Harvester shows only enable and disable for this add-on; the values are set with Edit YAML or `kubectl` | An add-on page and a DNS tab on the VM, in harvester-ui-extension |
| ExternalDNS image and resources | A CVE needs an add-on release; the pod resources are starting values | `externalDNS.image.tag` overrides the image; measure the pod |
| Names of the repo, of the `dns.harvesterhci.io` label prefix and of the image | Naming | Open |

## 14. Alternatives considered

### 14.1 Rejected approaches

| Alternative | Why it is rejected |
|---|---|
| Name override through the `dns.harvesterhci.io/hostname` annotation, with winner election and retries | It reintroduces collisions inside the namespace, and with them the winner, the peers, the holders, the moderate-delay waits, the fan-out and the defect of the loser that waits forever. The retry was a fixed 10 s without backoff, also for a foreign claim, where a wait of minutes is needed. Nobody asked for it |
| Holders found with a per-namespace `List` on every pass, plus a 10 s `BlockedRetry` | O(N) per pass, does not see other namespaces, and repeats the scan forever for a foreign claim. The cluster-wide `byFQDN` index stays |
| A single `relatedresource` resolver with a type switch | `Watch` passes the same resolver to all watched controllers (changeset.go:51-55), and lasso calls the handler with `obj == nil` when the key is not in the cache (controller.go:239-249, sharedhandler.go:80-98). With a single type switch, `nil` returned nothing, so the `nil` path did not cover lost tombstones. With one resolver per type it does for VMI, vmnetcfg and `vm-<name>`. It does not for the IP, which is cluster-scoped and whose name is not parsed, or for the C3 victim, which `ConflictRecheck` covers (§5.4) |
| Normalizing MACs on the vmnetcfg side | vm-dhcp stores the lease under the literal string (vmnetcfg/controller.go:204, ippool.go:44, dhcp.go:130) and looks up each request by `ClientHWAddr.String()` (dhcp.go:206-209). Canonicalizing that side published an IP the guest never receives and hid the agent's IP. Kube-OVN keeps `CanonicalMAC` on both ends (§6.4) |
| Discovery by group-version | The installer always creates the ManagedChart `kubeovn-operator-crd` (cos.go:754-771), whose only CRD is `configurations.kubeovn.io` in `kubeovn.io/v1` (crd.yaml:7-17,1310). With a per-GV check, `KubeOVNIP` was true without `ips.kubeovn.io` and `Start` hung. In harvester/charts@e082426, `network.harvesterhci.io/v1alpha1` is served only by the two vm-dhcp CRDs (the harvester-network-controller CRDs are in v1beta1), so there the GV was enough, but the rule is the same for all three (§5.1) |
| Deleting the record on `deletionTimestamp` also with `--cascade=orphan` | Step 2 used to delete it if it ran before the GC, against the documented `--cascade=orphan` semantics. Now `Decide` returns `None` with the `orphan` finalizer even if the object is ours, and the GC leaves it orphaned (§6.2). This honors `--cascade=orphan` and still deletes promptly when core finalizers retain a VM. If the VM cache runs ahead of the DNSEndpoint cache, the Delete resourceVersion precondition gives 409 |
| vmnetcfg index by `spec.vmName` | The name equal to the VM's is not a coincidence: it is the contract vm-dhcp itself uses, which creates the vmnetcfg with `Name: vm.Name` and looks it up with `vmnetcfgCache.Get(vm.Namespace, vm.Name)` [Code] vm-dhcp-controller@a04e7de pkg/controller/vm/common.go:33, pkg/controller/vm/controller.go:124. `spec.vmName` is immutable and holds the same value (pkg/apis/network.harvesterhci.io/v1alpha1/virtualmachinenetworkconfig.go:43-45). Also, the mapping by name is what lets `resolveByName` enqueue the VM with `obj == nil` (§5.4); an index on a spec field would need the deleted object. A Get is enough |
| NIC annotation, with "first NIC in the spec" as default | It can publish the pod IP (it does not exclude the pod network), and adds a configuration key. This design publishes the union of the Multus NICs |
| `--default-opt-in` | It publishes names nobody asked for into a corporate zone, and is a second form of opt-in |
| Reorderable `--sources` | More API and more tests per flag, without a real case. The N1 precedence is fixed |
| `--ttl 0` to omit the TTL | The explicit TTL prevents ExternalDNS from using TTL 0 and prevents different TTLs on the same name |
| `harvesterhci.io/vmName` label | The object name already gives the VM key |
| Core with its own structs (`VMFacts`, `Observation`) | A conversion layer without benefit: depguard already keeps clients out of `pkg/dns`, and the kubevirt.io/api types are data |
| Fallback MAC from the VMI status | It skips the `harvesterhci.io/mac-address` annotation, which holds the MACs Harvester copied from the VMI status once it was Running [Code] harvester@e8653cce7 pkg/controller/master/virtualmachine/vmi_network_controller.go:20-96 and which vm-dhcp reads when the spec MAC is empty |
| 128Mi memory limit | [Lab] Peak RSS was 168 MiB at 5,000 halted VMs and 266 MiB at 10,000 (§12) |
| 512Mi memory limit | It sits inside the 500 to 600 MiB estimate for 10,000 running VMs (§3) and leaves no headroom |
| Running the full 1k/10k test, with running VMs, before publishing the experimental release | The add-ons HEP does not require it for that stage; it stays a requirement for preview |
| Optional ServiceMonitor | Harvester's vm-dhcp does not ship one. It can be added later, conditional on `monitoring.coreos.com/v1` existing |
| Forcing `os.Exit(1)` before cancelling the context | It skips `ReleaseOnCancel` (leader.go:128) and the new pod waits for the Lease to expire |
| Setting `CATTLE_PROMETHEUS_METRICS=true` in the chart and keeping the default registry | The process uses its own registry, and the variable calls the same registration function on `prometheus.DefaultRegisterer` (register.go:13-17,23-41). The own registry costs one call plus the Go and process collectors |
| Exporting the collector series at 0 until the cache syncs | A 0 without a cache asserts "no orphans" without knowing it, and adds a late `Bind` (§10.2) |
| Exporting `vmdns_source_enabled` at 0 before the gate | It would say "not served" without having asked discovery |
| Declaring that the `vmdns_*` series appear only after the gate | It extended the deviation to all series and left a pod that waits for the DNSEndpoint CRD without `vmdns_*`, which can last while the CRD is missing (for example after an upgrade from 0.1.x without it) |
| `SetSourceEnabled(config.APIs)` | `pkg/config` imports `pkg/metrics` through `Management.Metrics`, and the reverse import is a cycle that Go does not compile. It takes a `map[string]bool`, the shape `New` already had |
| A sustained errors alert instead of not counting stale-cache results | A threshold that tolerates repeated 409s also delays detecting a removed RBAC rule, and the frequency of those 409s with real churn is not measured (§6.5) |
| Raising the last-success alert threshold above the resync (more than 600 min) | The alert would stop being useful. The pending-work condition is used instead (§10.2) |
| Removing `NoIPSource` for VMs without a Multus NIC | The case comes from the spec, has no startup window, and without a notice the VM would never get a record without anything saying so. It stays a deviation (§10.3) |
| Having the controller detect a foreign DNSEndpoint without the label that publishes our FQDN (C4) | The controller cannot see the flags of ExternalDNS. The chart fixes `--label-filter` on the bundled instance, it is a requirement with BYO (§11.3), and a manual cluster check showed that an object without the label is not published (§12) |
| Publishing through the ExternalDNS `unstructured` source (templates over virt-launcher pods, VMIs, vmnetcfg and Kube-OVN IPs) instead of DNSEndpoints | A template sees one object at a time. Templates over pods and VMIs lose the record when the VM stops; templates over vmnetcfg and IP objects keep it (§6.3) [Lab], but cannot join a NIC by MAC and network or check that the object belongs to the live VM (§6.4). The source honors the `external-dns.kubernetes.io/hostname` and `target` annotations of every watched object, KubeVirt copies VM template annotations to the VMI and the launcher pod, and the source does not honor `--ignore-hostname-annotation` (kubernetes-sigs/external-dns#7087): anyone who can edit a VM can publish any name in the zone or add a target to another VM's record [Lab]. `--annotation-filter` can drop every object that carries those annotations, and with it that VM's own record. One object can stop every update: a DNS label over 63 characters makes ExternalDNS v0.24 panic (kubernetes-sigs/external-dns#7052, fix pending in #7066), and a template error fails the whole sync [Code] kubernetes-sigs/external-dns@v0.24.0 source/unstructured.go:134-141 |
| Writing the resolved addresses to a VMI annotation for ExternalDNS `unstructured` to publish | It keeps the address logic but loses the record of a stopped VM whose IP is still reserved (§6.3), needs `patch` on every VMI in the cluster, and inherits the annotation and panic problems of the row above |
| ExternalDNS `unstructured` for Kube-OVN and VLAN NICs, the controller only for Managed DHCP and static IPs | Two writers for one name resolve silently (the first TXT owner wins) while the controller reports `published`. Kube-OVN addresses would come from the launcher pod's `network-status` annotation, which namespace editors can change, instead of the IP object, and Kube-OVN VMs would lose the record on stop. Opt-in would live in two places. The DNSEndpoint code stays, so nothing is removed |
| Removing C3 detection, because ExternalDNS publishes a duplicate anyway | ExternalDNS merges same-name endpoints or keeps one set without a warning. C3 is what turns that into `DNSNameConflict` (§7.3) |
| One replica with `strategy: Recreate` instead of leader election | Harvester's add-ons use a Lease, and its maintainers prefer leader election as "the norm in Kubernetes" [Doc] https://github.com/harvester/vm-dhcp-controller/pull/54#pullrequestreview-2944479519. It costs one Role and RoleBinding in kube-system, and if two leaders ever overlap they still converge (§7.3, §12) |
| The upstream external-dns chart (1.24.0) as a subchart for the bundled ExternalDNS | `valuesContent` can override any subchart value and the parent chart cannot block it, so `--source`, `--label-filter`, `--policy` and `--domain-filter` would not be guaranteed. Its `domainFilters` do not go through `tpl`, so the zone would be set twice. klipper-helm runs no `helm dependency build`, so the published package would have to carry the subchart. It also brings the `dnsrecords` CRD, which the TXT registry does not need, and mounts the token on the ServiceAccount. The own templates are a Deployment, its RBAC and a ConfigMap, and they reuse the controller's security settings |
| The DNSEndpoint CRD as a template with `helm.sh/resource-policy: keep` | It would be upgraded with each release, but the install fails when the CRD already exists without the metadata of our release, which is the BYO case [Inference] |
| `externalDNS.enabled: true` by default | A 0.1.x `valuesContent` with only `zone` would fail the render on upgrade and leave the Addon in OperationFailed, whose exit (disable, enable) uninstalls the controller in between. With `false`, a forgotten `enabled: true` publishes nothing and fails nothing: NOTES says "ExternalDNS not installed", and a normal save fixes it |
| Credentials in `valuesContent` | The Addon, the HelmChart and the Helm release keep `valuesContent` in clear text |
| A required Secret name | A missing name would fail the schema and leave the Addon in OperationFailed. With a default name, a missing Secret shows on the pod (`FailedMount`) and is fixed by creating it |
| `txtOwnerId` derived with `lookup` from the `kube-system` UID, or random | `lookup` is empty in `helm template`, and a rebuilt cluster gets another UID, which leaves the old records in place and blocks their names. A random value changes on every upgrade. The owner is a required value |
| A pre-delete hook that runs ExternalDNS once to delete the records when the add-on is disabled | The running ExternalDNS can recreate records before Helm deletes it, and the hook was not tried. The README cleanup before the disable is used instead (§8.2) |
| Active Directory with a shared TSIG key | The upstream Microsoft DNS tutorial has only GSS-TSIG or unsigned updates. Not offered until it is tested |
| A configurable `--policy`, or `--events`, on the bundled ExternalDNS | `upsert-only` leaves the records of deleted VMs (§6.3), and with TXT ownership `sync` is safe in a shared zone. `--events` would publish at once the short address gap of a restarting VM |

### 14.2 Deviations from common controller practice

| Deviation | Where |
|---|---|
| No index from claimed FQDN to VMs and no winner: names are injective | §5.3, §7.1 |
| The FQDN index over DNSEndpoints only includes labeled objects, because `--label-filter` is fixed by the chart or required with BYO | §5.3, §7.2 C4 |
| Events per transition, remembered in memory, instead of on every reconcile | §10.1 |
| Fifth reason, `DNSEndpointRejected` | §6.5, §10.1 |
| e2e on a Harvester cluster and scale test outside the experimental MVP (requirement for preview) | §3, §12 |
| No cluster test suite in CI: the planned k3d checks ran once by hand on a test cluster | §3, §12 |
| `NoIPSource` also for an opted-in VM without a Multus NIC | §10.3 |
| No `harvesterhci.io/vmName` label | §9 |
| No LB controller | §2.2 |
| `vmdns_source_enabled` appears when the discovery gate passes, and `vmdns_dnsendpoints` when the leader syncs; the other `vmdns_*` series are exported at 0 from step 3 of §5.1, before the gate | §5.1, §10.2 |
| lasso metrics with `MustRegisterWithWorkqueue(reg)` in the own registry, instead of `CATTLE_PROMETHEUS_METRICS=true` | §10.2 |

Real VMI fixtures follow common practice; they are not a deviation. The N/N+1 CI matrix would too, but it does not exist yet (§12).

**Machinery this design does not need:** the index from claimed FQDN to VMs and LBs, the total order, the winner and the fan-out (§7.1); the `EnqueueAfter` delays that would wait for another VM to release a name or for the GC (`ConflictRecheck` remains, and separately `AgentGrace`); the LB controller and the ranking across kinds; the metric of names waiting, because that wait cannot happen; the `harvesterhci.io/vmName` label; the N6 webhook.

### 14.3 Defects this design avoids

| Defect avoided | Property |
|---|---|
| No metric for labeled DNSEndpoints without ownerRef (orphans of `--cascade=orphan` with no VM) | The `vmdns_dnsendpoints{state}` collector over the unfiltered cache, with the `stale` state for a stuck GC (§10.2) |
| A Warning on every pass, bounded only by the client-go correlator | Warnings only on transition, through the per-key map already in `pkg/metrics`, with no new state owner. It compares (State, Warning) and not only State, so the change from "kept" to "not published" is visible (§6.1 steps 4-5, §10.1) |
| Dead branch: Update "if ManagedLabel is missing" when `Classify` already returns Foreign without the label | Update changes only the spec and does not check the label (§6.2 step 8) |
| Every 422 reported as `DNSNameInvalid` | Reason `DNSEndpointRejected` and State `rejected` (§6.5, §10.1) |
| No test of two writers without leader election | envtest case (§12) |
| The gauge updated even when the pass ended in a transient error | The state is reported only on complete passes (§6.1) |
| `Classify` needed the VM and did not work for the collector | Signature with `liveUID` (§4) |
| The Kube-OVN MAC join might miss NICs listed in `AttachMacs` (v1.14.10) | Open question with a lab test (§13) |
| A VM with only the pod network stays in `no_ip_source` without a record, which can surprise | The exclusion stays. The README states it in a visible place (§3, §6.4) and §13 has a row |

### 14.4 Unverified points

- [Lab] Resolved: a reboot inside the guest keeps `status.interfaces` (with the old guest-agent IPs) and `guestOSInfo.name`, while `AgentConnected` is False for about 19 s. On stop, the VMI gets its deletionTimestamp 2.3 s after the request with the agent still connected, `AgentConnected` disappears at 2.5 s, the phase is Succeeded at 4.4 s and the VMI is gone at 7.9 s. Both N17 rows (§10.3) hold.
- How Kube-OVN writes `spec.macAddress` for a MAC that is not canonical in the VM spec. [Lab] With a canonical spec MAC, it is written unchanged. `CanonicalMAC` stays on both ends.
- What a disable of kubeovn-operator leaves in a Harvester cluster (§8.2, §13). The vm-dhcp case is measured in §13.
- How many stale-cache 409s happen with real churn. The scale test measures it with `handler_name="vm-dns-controller",has_error="true"` minus `vmdns_reconcile_errors_total`, valid only without 422s or cache errors (§12).
- [Lab] Resolved: enabling kubeovn-operator on v1.10.0-rc4 serves `ips.kubeovn.io` (no chart in harvester/charts@e082426 ships the CRD).
- Whether applying the chart's CRD as the `helm` field manager with `--force-conflicts` clears the Helm 4 conflict with a CRD of another manager (§13). The bundled ExternalDNS with Active Directory, with rfc2136 auth `none` and with the cloud providers; PowerDNS on Harvester (it ran on k3s). The memory and CPU of the ExternalDNS pod.
