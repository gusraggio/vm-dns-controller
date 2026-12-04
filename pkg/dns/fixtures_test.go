package dns_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	networkv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/network.harvesterhci.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	"github.com/gusraggio/vm-dns-controller/pkg/metrics"
)

const fixtureVersion = "../../test/fixtures/v1.10.0-rc4"

func loadFixture[T any](t *testing.T, dir, file string) *T {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fixtureVersion, dir, file))
	require.NoError(t, err)
	obj := new(T)
	require.NoError(t, yaml.Unmarshal(raw, obj), file)
	return obj
}

// fixture names the exported files of one state; "" leaves the object out, as the cluster did (a stopped VM has no VMI).
type fixture struct {
	dir, vm, vmi, netcfg string
	ips                  []string
	mods                 []mut // for states the export did not capture, applied on top of the real objects
}

func (f fixture) inputs(t *testing.T) dns.Inputs {
	t.Helper()
	in := dns.Inputs{VM: loadFixture[kubevirtv1.VirtualMachine](t, f.dir, f.vm)}
	if f.vmi != "" {
		in.VMI = loadFixture[kubevirtv1.VirtualMachineInstance](t, f.dir, f.vmi)
	}
	if f.netcfg != "" {
		in.NetCfg = loadFixture[networkv1alpha1.VirtualMachineNetworkConfig](t, f.dir, f.netcfg)
	}
	for _, name := range f.ips {
		in.OVNIPs = append(in.OVNIPs, loadFixture[kubeovnv1.IP](t, f.dir, name))
	}
	for _, m := range f.mods {
		m(&in)
	}
	return in
}

func runningSince(t *testing.T, vmi *kubevirtv1.VirtualMachineInstance) time.Time {
	t.Helper()
	for _, p := range vmi.Status.PhaseTransitionTimestamps {
		if p.Phase == kubevirtv1.Running {
			return p.PhaseTransitionTimestamp.Time
		}
	}
	require.Fail(t, "fixture VMI has no Running transition")
	return time.Time{}
}

var (
	dhcp         = fixture{dir: "a-managed-dhcp", vm: "vm.yaml", vmi: "vmi.yaml", netcfg: "vmnetcfg.yaml"}
	dhcpStopped  = fixture{dir: "a-managed-dhcp", vm: "vm-stopped.yaml", netcfg: "vmnetcfg-stopped.yaml"}
	dhcpDisabled = fixture{dir: "a-managed-dhcp", vm: "vm-addon-disabled.yaml", vmi: "vmi-addon-disabled.yaml", netcfg: "vmnetcfg-addon-disabled.yaml"}
	// The VM that was deleted and created again with the add-on off, next to the vmnetcfg of the first one.
	dhcpRecreated = fixture{dir: "a-managed-dhcp", vm: "vm-addon-disabled-vm-recreated.yaml", vmi: "vmi-addon-disabled-vm-recreated.yaml", netcfg: "vmnetcfg-stuck-addon-disabled-vm-deleted.yaml"}
	// The stuck vmnetcfg still pointing at the VM that owns it, as before that VM was deleted.
	dhcpStuck = fixture{dir: "a-managed-dhcp", vm: "vm-addon-disabled.yaml", vmi: "vmi-addon-disabled.yaml", netcfg: "vmnetcfg-stuck-addon-disabled-vm-deleted.yaml"}

	ovn        = fixture{dir: "b-kubeovn", vm: "vm.yaml", vmi: "vmi.yaml", ips: []string{"ips.yaml"}}
	ovnStopped = fixture{dir: "b-kubeovn", vm: "vm-stopped.yaml", ips: []string{"ips-stopped.yaml"}}
	ovnTwoNICs = fixture{dir: "e-kubeovn-two-nics", vm: "vm.yaml", vmi: "vmi.yaml", ips: []string{"ips.yaml"}}

	agent           = fixture{dir: "c-vlan-agent", vm: "vm-steady.yaml", vmi: "vmi-steady.yaml"}
	agentReboot     = fixture{dir: "c-vlan-agent", vm: "vm-after-reboot.yaml", vmi: "vmi-after-reboot.yaml"}
	agentGone       = fixture{dir: "c-vlan-agent", vm: "vm-steady.yaml", vmi: "vmi-agent-gone-guestosinfo-kept.yaml"}
	agentStopping   = fixture{dir: "c-vlan-agent", vm: "vm-steady.yaml", vmi: "vmi-shutting-down.yaml"}
	agentStopping2  = fixture{dir: "c-vlan-agent", vm: "vm-steady.yaml", vmi: "vmi-shutting-down-agent-gone.yaml"}
	agentSucceeded  = fixture{dir: "c-vlan-agent", vm: "vm-steady.yaml", vmi: "vmi-shutting-down-succeeded.yaml"}
	agentStopped    = fixture{dir: "c-vlan-agent", vm: "vm-stopped.yaml"}
	noAgent         = fixture{dir: "d-vlan-noagent", vm: "vm.yaml", vmi: "vmi.yaml"}
	noIPSourceFor   = "interfaces vlan have no IP source: no Managed DHCP, no Kube-OVN IP, no guest agent"
	clearInterfaces = onVMI(func(v *kubevirtv1.VirtualMachineInstance) { v.Status.Interfaces = nil })
	// A stuck vmnetcfg of an earlier VM without the deletionTimestamp: only its ownerRef can tell it is not ours.
	notTerminating mut = func(in *dns.Inputs) { in.NetCfg.DeletionTimestamp = nil }
)

// exp is the expectation for one fixture state; the Create targets are the A record at the VM's FQDN.
type exp struct {
	action          dns.Action
	state           dns.State
	targets         []string
	reason, message string
	requeue         time.Duration
}

// TestAddressesOnFixtures: docs/design.md §6.4 on objects exported from a cluster.
func TestAddressesOnFixtures(t *testing.T) {
	tests := []struct {
		name      string
		fx        fixture
		v4, v6    []string
		unsourced []string
	}{
		// §6.4 source 1 and §6.3 "stopped, vmnetcfg": the pool address survives the VMI.
		{name: "Managed DHCP running", fx: dhcp, v4: []string{"172.16.1.19"}},
		{name: "Managed DHCP stopped", fx: dhcpStopped, v4: []string{"172.16.1.19"}},
		{name: "Managed DHCP add-on disabled, vmnetcfg of this VM left behind", fx: dhcpDisabled, v4: []string{"172.16.1.19"}},
		// §6.4 source 1 "deletionTimestamp" and "ownerReference whose UID is the live VM's".
		{name: "stuck vmnetcfg with deletionTimestamp is ignored", fx: dhcpStuck, unsourced: []string{"vlan"}},
		{name: "stuck vmnetcfg of the previous VM is ignored", fx: dhcpRecreated, unsourced: []string{"vlan"}},
		{name: "vmnetcfg of the previous VM is ignored by its ownerRef alone", fx: withMods(dhcpRecreated, notTerminating), unsourced: []string{"vlan"}},
		// §6.4 source 2 and §6.3 "stopped, Kube-OVN (keep-vm-ip)".
		{name: "Kube-OVN running", fx: ovn, v4: []string{"10.20.1.2"}},
		{name: "Kube-OVN stopped", fx: ovnStopped, v4: []string{"10.20.1.2"}},
		{name: "Kube-OVN two NICs give both addresses", fx: ovnTwoNICs, v4: []string{"10.20.1.3", "10.20.2.2"}},
		// §6.4 source 3 and Validity: the pod network is not eligible, fe80:: is not global unicast.
		{name: "VLAN with agent", fx: agent, v4: []string{"192.0.2.10"}},
		{name: "VLAN with agent after a reboot inside the guest", fx: agentReboot, v4: []string{"192.0.2.10"}},
		{name: "VLAN with agent gone, interfaces kept by KubeVirt", fx: agentGone, v4: []string{"192.0.2.10"}},
		// §6.4 source 3 "only with phase Running and without deletionTimestamp".
		{name: "VLAN shutting down, agent still connected", fx: agentStopping, unsourced: []string{"vlan"}},
		{name: "VLAN shutting down, agent gone", fx: agentStopping2, unsourced: []string{"vlan"}},
		{name: "VLAN shutting down, Succeeded", fx: agentSucceeded, unsourced: []string{"vlan"}},
		{name: "VLAN stopped", fx: agentStopped, unsourced: []string{"vlan"}},
		// N17.
		{name: "VLAN without agent", fx: noAgent, unsourced: []string{"vlan"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v4, v6, unsourced := dns.Addresses(testCfg, tt.fx.inputs(t))

			assert.Equal(t, addrs(tt.v4...), v4, "A")
			assert.Equal(t, addrs(tt.v6...), v6, "AAAA")
			assert.Equal(t, tt.unsourced, unsourced, "unsourced")
		})
	}
}

func withMods(f fixture, mods ...mut) fixture {
	f.mods = append(slices.Clone(f.mods), mods...)
	return f
}

// TestDecideOnFixtures: the lifecycle table of §6.3 and the N17 table of §10.3 on exported objects.
// The clock is the moment the VMI entered Running plus at; a stopped VM has no VMI, so it counts from the VM.
func TestDecideOnFixtures(t *testing.T) {
	const later = time.Hour
	// A record that is ours and already says what the VM should publish.
	type recorded []string
	published := func(a dns.Action, targets ...string) exp {
		return exp{action: a, state: dns.Published, targets: targets}
	}
	waiting := exp{action: dns.None, state: dns.Waiting}
	noIP := exp{action: dns.None, state: dns.NoIPSource, reason: dns.ReasonNoIPSource, message: noIPSourceFor}
	remove := exp{action: dns.Delete, state: dns.Waiting}

	tests := []struct {
		name   string
		fx     fixture
		at     time.Duration
		record recorded
		want   exp
	}{
		// §6.3 "running": vmnetcfg Allocated, Kube-OVN IP or VMI IPv4, the union over the NICs.
		{name: "Managed DHCP running", fx: dhcp, at: later, want: published(dns.Create, "172.16.1.19")},
		{name: "Kube-OVN running", fx: ovn, at: later, want: published(dns.Create, "10.20.1.2")},
		{name: "Kube-OVN two NICs, one RRset with both", fx: ovnTwoNICs, at: later, want: published(dns.Create, "10.20.1.3", "10.20.2.2")},
		{name: "VLAN with agent", fx: agent, at: later, want: published(dns.Create, "192.0.2.10")},
		{name: "VLAN with agent after a reboot inside the guest", fx: agentReboot, at: later, want: published(dns.Create, "192.0.2.10")},
		{name: "Managed DHCP running, record already right", fx: dhcp, at: later, record: recorded{"172.16.1.19"}, want: published(dns.None)},
		{name: "VLAN with agent, record already right", fx: agent, at: later, record: recorded{"192.0.2.10"}, want: published(dns.None)},

		// §6.3 "stopped": kept when vmnetcfg or Kube-OVN still has the IP.
		{name: "Managed DHCP stopped", fx: dhcpStopped, at: later, want: published(dns.Create, "172.16.1.19")},
		{name: "Managed DHCP stopped, record stays", fx: dhcpStopped, at: later, record: recorded{"172.16.1.19"}, want: published(dns.None)},
		{name: "Kube-OVN stopped", fx: ovnStopped, at: later, want: published(dns.Create, "10.20.1.2")},
		{name: "Kube-OVN stopped, record stays", fx: ovnStopped, at: later, record: recorded{"10.20.1.2"}, want: published(dns.None)},

		// §6.3 "stopped, VMI only" and §10.3 row 2: nothing to publish and nothing to warn about.
		{name: "VLAN stopped", fx: agentStopped, at: later, want: waiting},
		{name: "VLAN stopped, record is removed", fx: agentStopped, at: later, record: recorded{"192.0.2.10"}, want: remove},
		{name: "VLAN shutting down, agent still connected", fx: agentStopping, at: later, want: waiting},
		{name: "VLAN shutting down, agent gone", fx: agentStopping2, at: later, want: waiting},
		{name: "VLAN shutting down, agent gone, record is removed", fx: agentStopping2, at: later, record: recorded{"192.0.2.10"}, want: remove},
		{name: "VLAN shut down, Succeeded", fx: agentSucceeded, at: later, want: waiting},

		// §10.3 row 4: the agent is gone in a reboot inside the guest; KubeVirt keeps the interfaces, so the record stays.
		{name: "VLAN agent gone in a reboot, no record yet", fx: agentGone, at: later, want: published(dns.Create, "192.0.2.10")},
		{name: "VLAN agent gone in a reboot, record stays", fx: agentGone, at: later, record: recorded{"192.0.2.10"}, want: published(dns.None)},
		{name: "VLAN agent gone in a reboot, interfaces also gone", fx: withMods(agentGone, clearInterfaces), at: later, want: waiting},

		// §10.3 rows 5 and 6: no agent was ever seen.
		{name: "VLAN without agent at start", fx: noAgent, want: exp{action: dns.None, state: dns.Waiting, requeue: grace}},
		{name: "VLAN without agent, just inside the grace period", fx: noAgent, at: grace - time.Second, want: exp{action: dns.None, state: dns.Waiting, requeue: time.Second}},
		{name: "VLAN without agent, grace period over", fx: noAgent, at: grace, want: noIP},
		{name: "VLAN without agent, long after", fx: noAgent, at: later, want: noIP},

		// §6.4 source 1: the vmnetcfg left by the previous VM must not publish its address for the new one.
		{name: "recreated VM next to a stuck vmnetcfg, inside the grace period", fx: dhcpRecreated, at: time.Minute, want: exp{action: dns.None, state: dns.Waiting, requeue: grace - time.Minute}},
		{name: "recreated VM next to a stuck vmnetcfg, grace period over", fx: dhcpRecreated, at: later, want: noIP},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.fx.inputs(t)
			in.Now = clockOf(t, in).Add(tt.at)
			fqdn := in.VM.Name + "." + in.VM.Namespace + "." + testCfg.Zone
			if tt.record != nil {
				in.Current = dnsEndpoint(in.VM.Namespace, "vm-"+in.VM.Name, managedLabels(), []metav1.OwnerReference{vmRef(in.VM.Name, in.VM.UID)}, endpoint(fqdn, "A", 300, tt.record...))
			}

			got := dns.Decide(testCfg, in)

			assert.Equal(t, tt.want.action, got.Action, "action")
			assert.Equal(t, tt.want.state, got.State, "state")
			assert.Equal(t, tt.want.requeue, got.RequeueAfter, "requeue")
			if tt.want.reason == "" {
				assert.Nil(t, got.Warning, "warning")
			} else if assert.NotNil(t, got.Warning, "warning") {
				assert.Equal(t, tt.want.reason, got.Warning.Reason)
				assert.Equal(t, tt.want.message, got.Warning.Message)
			}
			if tt.want.action == dns.Create {
				require.NotNil(t, got.Desired)
				assert.Equal(t, []*dnsv1alpha1.Endpoint{endpoint(fqdn, "A", 300, tt.want.targets...)}, got.Desired.Spec.Endpoints)
			}
		})
	}
}

// TestNoIPSourceIsEmittedOnceOnFixture follows the VM that never had an agent through the passes it gets, §10.3 "once per transition".
func TestNoIPSourceIsEmittedOnceOnFixture(t *testing.T) {
	m := metrics.New(prometheus.NewRegistry())
	for _, step := range []struct {
		at   time.Duration
		emit bool
	}{
		{time.Minute, false},
		{grace, true},
		{grace + 30*time.Second, false},
		{time.Hour, false},
	} {
		in := noAgent.inputs(t)
		in.Now = clockOf(t, in).Add(step.at)

		res := dns.Decide(testCfg, in)

		assert.Equal(t, step.emit, m.Report("default/"+in.VM.Name, res.State, res.Warning), "pass at +%s", step.at)
	}
}

func clockOf(t *testing.T, in dns.Inputs) time.Time {
	t.Helper()
	if in.VMI == nil {
		return in.VM.CreationTimestamp.Time
	}
	return runningSince(t, in.VMI)
}
