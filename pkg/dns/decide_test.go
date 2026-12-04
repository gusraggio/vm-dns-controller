package dns_test

import (
	"encoding/json"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
)

const (
	testFQDN  = "web01.prod.vms.example.com"
	grace     = 5 * time.Minute
	recheck   = 7 * time.Minute // distinct from grace, so a row cannot pass with the wrong delay
	longAfter = 3 * time.Hour
)

var (
	testNow = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	testCfg = dns.Config{Zone: "vms.example.com", TTL: 300, StaticIPSource: true, AgentGrace: grace, ConflictRecheck: recheck}
)

func ago(d time.Duration) metav1.Time { return metav1.NewTime(testNow.Add(-d)) }

// baseInputs is an opted-in VM, running for an hour, whose guest agent reports 10.0.2.1: the happy path
// with nothing published yet. Every row of the table bends it with mutators.
func baseInputs() dns.Inputs {
	vmi := newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1"))
	vmi.CreationTimestamp = ago(time.Hour)
	vmi.Status.PhaseTransitionTimestamps = []kubevirtv1.VirtualMachineInstancePhaseTransitionTimestamp{
		{Phase: kubevirtv1.Scheduled, PhaseTransitionTimestamp: ago(time.Hour)},
		{Phase: kubevirtv1.Running, PhaseTransitionTimestamp: ago(time.Hour)},
	}
	return dns.Inputs{VM: newVM(nicDef{"net1", mac1}), VMI: vmi, Now: testNow}
}

type mut func(*dns.Inputs)

func onVMI(f func(*kubevirtv1.VirtualMachineInstance)) mut {
	return func(in *dns.Inputs) {
		if in.VMI != nil {
			f(in.VMI)
		}
	}
}

func current(obj *dnsv1alpha1.DNSEndpoint) mut { return func(in *dns.Inputs) { in.Current = obj } }

func ourObj(eps ...*dnsv1alpha1.Endpoint) *dnsv1alpha1.DNSEndpoint {
	return dnsEndpoint(testNS, "vm-web01", managedLabels(), []metav1.OwnerReference{vmRef("web01", testUID)}, eps...)
}

func claimant(ns, name string, uid types.UID, dnsName string) *dnsv1alpha1.DNSEndpoint {
	c := dnsEndpoint(ns, name, managedLabels(), nil, endpoint(dnsName, "A", 300, "10.9.9.9"))
	c.UID = uid
	return c
}

var (
	optOut     mut = func(in *dns.Inputs) { delete(in.VM.Labels, dns.OptInLabel) }
	optedFalse mut = func(in *dns.Inputs) { in.VM.Labels[dns.OptInLabel] = "false" }
	deleting   mut = func(in *dns.Inputs) { t := ago(time.Second); in.VM.DeletionTimestamp = &t }
	coreFinal  mut = func(in *dns.Inputs) {
		in.VM.Finalizers = append(in.VM.Finalizers, "kubevirt.io/virtualMachineControllerFinalize")
	}
	orphanFinal mut = func(in *dns.Inputs) { in.VM.Finalizers = append(in.VM.Finalizers, metav1.FinalizerOrphanDependents) }
	badName     mut = func(in *dns.Inputs) { in.VM.Name = "web.01" }

	ours      = current(ourObj(endpoint(testFQDN, "A", 300, "10.0.2.1")))
	oursOld   = current(ourObj(endpoint(testFQDN, "A", 300, "10.0.9.9")))
	oursTTL   = current(ourObj(endpoint(testFQDN, "A", 60, "10.0.2.1")))
	oursExtra = current(ourObj(endpoint(testFQDN, "A", 300, "10.0.2.1"), endpoint(testFQDN, "AAAA", 300, "fd00::1")))
	oursDot   = current(ourObj(endpoint(testFQDN+".", "A", 300, "10.0.2.1")))
	oursNone  = current(ourObj())
	oursOther = current(ourObj(endpoint("other.prod.vms.example.com", "A", 300, "10.0.2.1")))
	oursBad   = current(dnsEndpoint(testNS, "vm-web.01", managedLabels(), []metav1.OwnerReference{vmRef("web.01", testUID)}, endpoint("web.01.prod.vms.example.com", "A", 300, "10.0.2.1")))
	stale     = current(dnsEndpoint(testNS, "vm-web01", managedLabels(), []metav1.OwnerReference{vmRef("web01", "old-uid")}, endpoint(testFQDN, "A", 300, "10.0.2.1")))
	unlabeled = current(dnsEndpoint(testNS, "vm-web01", nil, []metav1.OwnerReference{vmRef("web01", testUID)}, endpoint(testFQDN, "A", 300, "10.0.2.1")))
	orphaned  = current(dnsEndpoint(testNS, "vm-web01", managedLabels(), nil, endpoint(testFQDN, "A", 300, "10.0.2.1")))

	podOnly  mut = func(in *dns.Inputs) { in.VM = withPodNetwork(newVM()) }
	twoNICs  mut = func(in *dns.Inputs) { in.VM = newVM(nicDef{"net2", mac2}, nicDef{"net1", mac1}) }
	noIP         = onVMI(func(v *kubevirtv1.VirtualMachineInstance) { v.Status.Interfaces = nil })
	vmiNil   mut = func(in *dns.Inputs) { in.VMI = nil }
	vmiGone      = onVMI(func(v *kubevirtv1.VirtualMachineInstance) { t := ago(time.Second); v.DeletionTimestamp = &t })
	vmiPhase     = func(p kubevirtv1.VirtualMachineInstancePhase) mut {
		return onVMI(func(v *kubevirtv1.VirtualMachineInstance) { v.Status.Phase = p })
	}
	agentUp   = onVMI(func(v *kubevirtv1.VirtualMachineInstance) { setAgent(v, corev1.ConditionTrue) })
	agentDown = onVMI(func(v *kubevirtv1.VirtualMachineInstance) { setAgent(v, corev1.ConditionFalse) })
	sawAgent  = onVMI(func(v *kubevirtv1.VirtualMachineInstance) { v.Status.GuestOSInfo.Name = "Fedora Linux" })

	withOVN    mut = func(in *dns.Inputs) { in.OVNIPs = []*kubeovnv1.IP{ovnIP(mac1, "10.0.1.1", "fd00::1")} }
	withNetCfg mut = func(in *dns.Inputs) { in.NetCfg = netCfg(testUID, allocated(mac1, "10.0.0.1")) }

	claimed mut = func(in *dns.Inputs) {
		in.Claimants = []*dnsv1alpha1.DNSEndpoint{claimant("other", "copy", "u1", testFQDN)}
	}
)

func setAgent(v *kubevirtv1.VirtualMachineInstance, status corev1.ConditionStatus) {
	v.Status.Conditions = []kubevirtv1.VirtualMachineInstanceCondition{{Type: kubevirtv1.VirtualMachineInstanceAgentConnected, Status: status}}
}

// runningFor puts the VMI in Running for d, with a creation far earlier: the Running entry must be the one used.
func runningFor(d time.Duration) mut {
	return onVMI(func(v *kubevirtv1.VirtualMachineInstance) {
		v.CreationTimestamp = ago(d + 24*time.Hour)
		v.Status.PhaseTransitionTimestamps = []kubevirtv1.VirtualMachineInstancePhaseTransitionTimestamp{
			{Phase: kubevirtv1.Scheduled, PhaseTransitionTimestamp: ago(d + time.Minute)},
			{Phase: kubevirtv1.Running, PhaseTransitionTimestamp: ago(d)},
		}
	})
}

// createdAgo drops the Running entry, so the grace period counts from creationTimestamp.
func createdAgo(d time.Duration, others ...kubevirtv1.VirtualMachineInstancePhaseTransitionTimestamp) mut {
	return onVMI(func(v *kubevirtv1.VirtualMachineInstance) {
		v.CreationTimestamp = ago(d)
		v.Status.PhaseTransitionTimestamps = others
	})
}

func withCfg(f func(*dns.Config)) func(dns.Config) dns.Config {
	return func(c dns.Config) dns.Config { f(&c); return c }
}

type want struct {
	action  dns.Action
	state   dns.State
	reason  string // "" = no Warning
	message string // checked when set
	msgHas  string // a fragment of the message, for text that comes from a library
	requeue time.Duration
	targets []*dnsv1alpha1.Endpoint // checked against Desired.Spec.Endpoints for Create and Update
}

const (
	noIPMsg = "interfaces net1 have no IP source: no Managed DHCP, no Kube-OVN IP, no guest agent"
	podMsg  = "no interface on a VM network"
)

func TestDecide(t *testing.T) {
	a10021 := []*dnsv1alpha1.Endpoint{endpoint(testFQDN, "A", 300, "10.0.2.1")}

	tests := []struct {
		name string
		cfg  func(dns.Config) dns.Config
		mods []mut
		want want
	}{
		// step 2: no opt-in, or the VM is going away
		{name: "opt-out label absent, record is ours", mods: []mut{optOut, ours}, want: want{action: dns.Delete}},
		{name: "opt-out label false, record is ours", mods: []mut{optedFalse, ours}, want: want{action: dns.Delete}},
		{name: "opt-out, record is foreign", mods: []mut{optOut, unlabeled}, want: want{action: dns.None}},
		{name: "opt-out, record is an orphan", mods: []mut{optOut, orphaned}, want: want{action: dns.None}},
		{name: "opt-out, record is stale", mods: []mut{optOut, stale}, want: want{action: dns.None}},
		{name: "opt-out, no record", mods: []mut{optOut}, want: want{action: dns.None}},
		{name: "deletionTimestamp, record is ours", mods: []mut{deleting, ours}, want: want{action: dns.Delete}},
		{name: "deletionTimestamp with a core finalizer, record is ours", mods: []mut{deleting, coreFinal, ours}, want: want{action: dns.Delete}},
		{name: "deletionTimestamp, no record", mods: []mut{deleting}, want: want{action: dns.None}},
		{name: "deletionTimestamp, record is foreign", mods: []mut{deleting, unlabeled}, want: want{action: dns.None}},
		{name: "deletionTimestamp, record is stale", mods: []mut{deleting, stale}, want: want{action: dns.None}},
		{name: "deletionTimestamp with the orphan finalizer, record is ours", mods: []mut{deleting, orphanFinal, ours}, want: want{action: dns.None}},
		{name: "deletionTimestamp with the orphan finalizer among others", mods: []mut{deleting, coreFinal, orphanFinal, ours}, want: want{action: dns.None}},
		{name: "deletionTimestamp with the orphan finalizer, no record", mods: []mut{deleting, orphanFinal}, want: want{action: dns.None}},
		{name: "deletion wins over an invalid name", mods: []mut{deleting, badName, oursBad}, want: want{action: dns.Delete}},
		{name: "opt-out wins over an invalid name", mods: []mut{optOut, badName}, want: want{action: dns.None}},

		// step 3: the name
		{name: "invalid name, no record", mods: []mut{badName}, want: want{action: dns.None, state: dns.InvalidName, reason: "DNSNameInvalid", msgHas: `VM name "web.01" is not a DNS-1123 label`}},
		{name: "invalid name, record is ours", mods: []mut{badName, oursBad}, want: want{action: dns.Delete, state: dns.InvalidName, reason: "DNSNameInvalid"}},
		{name: "invalid name, record is foreign", mods: []mut{badName, unlabeled}, want: want{action: dns.None, state: dns.InvalidName, reason: "DNSNameInvalid"}},
		{
			name: "FQDN longer than 253",
			cfg:  withCfg(func(c *dns.Config) { c.Zone = zoneOfLength(245) }),
			want: want{action: dns.None, state: dns.InvalidName, reason: "DNSNameInvalid", msgHas: "limit is 253"},
		},
		{
			name: "FQDN longer than 253 after a zone change, record is ours",
			cfg:  withCfg(func(c *dns.Config) { c.Zone = zoneOfLength(245) }),
			mods: []mut{ours},
			want: want{action: dns.Delete, state: dns.InvalidName, reason: "DNSNameInvalid", msgHas: "limit is 253"},
		},

		// step 4: ownership of vm-<name>
		{name: "record exists without our label", mods: []mut{unlabeled}, want: want{action: dns.None, state: dns.NotOwned, reason: "DNSEndpointNotOwned", message: "DNSEndpoint vm-web01 exists and is not managed by vm-dns-controller"}},
		{name: "record exists with the label and no ownerRef", mods: []mut{orphaned}, want: want{action: dns.None, state: dns.NotOwned, reason: "DNSEndpointNotOwned"}},
		{name: "record of an earlier VM", mods: []mut{stale}, want: want{action: dns.None, state: dns.Waiting}},
		{name: "foreign record wins over missing addresses", mods: []mut{unlabeled, noIP}, want: want{action: dns.None, state: dns.NotOwned, reason: "DNSEndpointNotOwned"}},
		{name: "foreign record wins over a conflict", mods: []mut{unlabeled, claimed}, want: want{action: dns.None, state: dns.NotOwned, reason: "DNSEndpointNotOwned"}},
		{name: "stale record wins over missing addresses", mods: []mut{stale, noIP, vmiNil}, want: want{action: dns.None, state: dns.Waiting}},
		{name: "stale record wins over a conflict", mods: []mut{stale, claimed}, want: want{action: dns.None, state: dns.Waiting}},

		// steps 5 and 6: no address, the N17 table of section 10.3 in order
		{name: "no NIC on a VM network", mods: []mut{podOnly}, want: want{action: dns.None, state: dns.NoIPSource, reason: "NoIPSource", message: podMsg}},
		{name: "no NIC on a VM network, record is ours", mods: []mut{podOnly, ours}, want: want{action: dns.Delete, state: dns.NoIPSource, reason: "NoIPSource", message: podMsg}},
		{name: "no NIC on a VM network wins over a stopped VM", mods: []mut{podOnly, vmiNil}, want: want{action: dns.None, state: dns.NoIPSource, reason: "NoIPSource", message: podMsg}},
		{name: "stopped VM, no record", mods: []mut{noIP, vmiNil}, want: want{action: dns.None, state: dns.Waiting}},
		{name: "stopped VM with only the VMI as a source, record is ours", mods: []mut{noIP, vmiNil, ours}, want: want{action: dns.Delete, state: dns.Waiting}},
		{name: "VMI shutting down without AgentConnected, long past the grace period", mods: []mut{noIP, vmiGone, runningFor(longAfter)}, want: want{action: dns.None, state: dns.Waiting}},
		{name: "VMI shutting down, record is ours", mods: []mut{noIP, vmiGone, runningFor(longAfter), ours}, want: want{action: dns.Delete, state: dns.Waiting}},
		{name: "VMI Pending", mods: []mut{noIP, vmiPhase(kubevirtv1.Pending), runningFor(longAfter)}, want: want{action: dns.None, state: dns.Waiting}},
		{name: "VMI Scheduled", mods: []mut{noIP, vmiPhase(kubevirtv1.Scheduled), runningFor(longAfter)}, want: want{action: dns.None, state: dns.Waiting}},
		{name: "VMI Succeeded", mods: []mut{noIP, vmiPhase(kubevirtv1.Succeeded), runningFor(longAfter)}, want: want{action: dns.None, state: dns.Waiting}},
		{name: "VMI Failed", mods: []mut{noIP, vmiPhase(kubevirtv1.Failed), runningFor(longAfter)}, want: want{action: dns.None, state: dns.Waiting}},
		{name: "agent connected, no address yet", mods: []mut{noIP, agentUp, runningFor(longAfter)}, want: want{action: dns.None, state: dns.Waiting}},
		{name: "agent connected, record is ours", mods: []mut{noIP, agentUp, ours}, want: want{action: dns.Delete, state: dns.Waiting}},
		{name: "reboot inside the guest: guestOSInfo set, past the grace period", mods: []mut{noIP, sawAgent, runningFor(longAfter)}, want: want{action: dns.None, state: dns.Waiting}},
		{name: "guestOSInfo set and the agent reported disconnected", mods: []mut{noIP, sawAgent, agentDown, runningFor(longAfter)}, want: want{action: dns.None, state: dns.Waiting}},
		{name: "starting, within the grace period", mods: []mut{noIP, runningFor(2 * time.Minute)}, want: want{action: dns.None, state: dns.Waiting, requeue: 3 * time.Minute}},
		{name: "starting, one second before the grace period ends", mods: []mut{noIP, runningFor(grace - time.Second)}, want: want{action: dns.None, state: dns.Waiting, requeue: time.Second}},
		{name: "starting, record is ours", mods: []mut{noIP, runningFor(time.Minute), ours}, want: want{action: dns.Delete, state: dns.Waiting, requeue: 4 * time.Minute}},
		{name: "clock behind the VMI: never waits more than the grace period", mods: []mut{noIP, runningFor(-time.Minute)}, want: want{action: dns.None, state: dns.Waiting, requeue: grace}},
		{name: "grace period just ended", mods: []mut{noIP, runningFor(grace)}, want: want{action: dns.None, state: dns.NoIPSource, reason: "NoIPSource", message: noIPMsg}},
		{name: "past the grace period", mods: []mut{noIP, runningFor(longAfter)}, want: want{action: dns.None, state: dns.NoIPSource, reason: "NoIPSource", message: noIPMsg}},
		{name: "past the grace period, agent reported disconnected", mods: []mut{noIP, agentDown, runningFor(longAfter)}, want: want{action: dns.None, state: dns.NoIPSource, reason: "NoIPSource", message: noIPMsg}},
		{name: "past the grace period, record is ours", mods: []mut{noIP, runningFor(longAfter), ours}, want: want{action: dns.Delete, state: dns.NoIPSource, reason: "NoIPSource", message: noIPMsg}},
		{
			name: "no Running entry: grace counts from creation, within",
			mods: []mut{noIP, createdAgo(2 * time.Minute)},
			want: want{action: dns.None, state: dns.Waiting, requeue: 3 * time.Minute},
		},
		{
			name: "no Running entry: grace counts from creation, past",
			mods: []mut{noIP, createdAgo(longAfter)},
			want: want{action: dns.None, state: dns.NoIPSource, reason: "NoIPSource", message: noIPMsg},
		},
		{
			name: "entries for other phases do not stand in for Running",
			mods: []mut{noIP, createdAgo(longAfter, kubevirtv1.VirtualMachineInstancePhaseTransitionTimestamp{Phase: kubevirtv1.Scheduled, PhaseTransitionTimestamp: ago(time.Minute)})},
			want: want{action: dns.None, state: dns.NoIPSource, reason: "NoIPSource", message: noIPMsg},
		},
		{
			name: "a zero Running entry is no entry",
			mods: []mut{noIP, createdAgo(longAfter, kubevirtv1.VirtualMachineInstancePhaseTransitionTimestamp{Phase: kubevirtv1.Running})},
			want: want{action: dns.None, state: dns.NoIPSource, reason: "NoIPSource", message: noIPMsg},
		},
		{
			name: "without a grace period it warns at once",
			cfg:  withCfg(func(c *dns.Config) { c.AgentGrace = 0 }),
			mods: []mut{noIP, runningFor(0)},
			want: want{action: dns.None, state: dns.NoIPSource, reason: "NoIPSource", message: noIPMsg},
		},
		{
			name: "the message lists every NIC without a source, sorted",
			mods: []mut{twoNICs, noIP, runningFor(longAfter)},
			want: want{action: dns.None, state: dns.NoIPSource, reason: "NoIPSource", message: "interfaces net1, net2 have no IP source: no Managed DHCP, no Kube-OVN IP, no guest agent"},
		},
		{
			name: "no address wins over a conflict",
			mods: []mut{noIP, vmiNil, claimed},
			want: want{action: dns.None, state: dns.Waiting},
		},
		{
			name: "one NIC with an address publishes and does not warn about the other",
			mods: []mut{twoNICs},
			want: want{action: dns.Create, state: dns.Published, targets: a10021},
		},

		// step 7: C3, never take and never release
		{
			name: "a foreign claim on a free name: not published",
			mods: []mut{claimed},
			want: want{action: dns.None, state: dns.NameConflict, reason: "DNSNameConflict", message: testFQDN + " is also published by another DNSEndpoint; not published", requeue: recheck},
		},
		{
			name: "a foreign claim on a name we publish: kept, unchanged",
			mods: []mut{claimed, ours},
			want: want{action: dns.None, state: dns.NameConflict, reason: "DNSNameConflict", message: testFQDN + " is also published by another DNSEndpoint; kept", requeue: recheck},
		},
		{
			name: "a foreign claim on a name we publish: kept, targets updated",
			mods: []mut{claimed, oursOld},
			want: want{action: dns.Update, state: dns.NameConflict, reason: "DNSNameConflict", message: testFQDN + " is also published by another DNSEndpoint; kept", requeue: recheck, targets: a10021},
		},
		{
			name: "a foreign claim on a name we publish with a trailing dot: still held",
			mods: []mut{claimed, oursDot},
			want: want{action: dns.Update, state: dns.NameConflict, reason: "DNSNameConflict", message: testFQDN + " is also published by another DNSEndpoint; kept", requeue: recheck, targets: a10021},
		},
		{
			name: "a foreign claim, our record does not publish the name: released",
			mods: []mut{claimed, oursOther},
			want: want{action: dns.Delete, state: dns.NameConflict, reason: "DNSNameConflict", message: testFQDN + " is also published by another DNSEndpoint; not published", requeue: recheck},
		},
		{
			name: "a foreign claim, our record has no endpoints: released",
			mods: []mut{claimed, oursNone},
			want: want{action: dns.Delete, state: dns.NameConflict, reason: "DNSNameConflict", requeue: recheck},
		},

		// step 8: publish
		{name: "create", want: want{action: dns.Create, state: dns.Published, targets: a10021}},
		{name: "nothing to change", mods: []mut{ours}, want: want{action: dns.None, state: dns.Published}},
		{name: "targets changed", mods: []mut{oursOld}, want: want{action: dns.Update, state: dns.Published, targets: a10021}},
		{name: "TTL changed", mods: []mut{oursTTL}, want: want{action: dns.Update, state: dns.Published, targets: a10021}},
		{name: "an endpoint we no longer want", mods: []mut{oursExtra}, want: want{action: dns.Update, state: dns.Published, targets: a10021}},
		{name: "name written with a trailing dot is rewritten canonical", mods: []mut{oursDot}, want: want{action: dns.Update, state: dns.Published, targets: a10021}},
		{
			name: "dual stack",
			mods: []mut{withOVN, ours},
			want: want{action: dns.Update, state: dns.Published, targets: []*dnsv1alpha1.Endpoint{endpoint(testFQDN, "A", 300, "10.0.1.1"), endpoint(testFQDN, "AAAA", 300, "fd00::1")}},
		},
		{
			name: "the winning source decides the content",
			mods: []mut{withNetCfg},
			want: want{action: dns.Create, state: dns.Published, targets: []*dnsv1alpha1.Endpoint{endpoint(testFQDN, "A", 300, "10.0.0.1")}},
		},
		{
			name: "stopped VM whose IP comes from vmnetcfg keeps its record",
			mods: []mut{withNetCfg, vmiNil, ours},
			want: want{action: dns.Update, state: dns.Published, targets: []*dnsv1alpha1.Endpoint{endpoint(testFQDN, "A", 300, "10.0.0.1")}},
		},
		{
			name: "TTL comes from the config",
			cfg:  withCfg(func(c *dns.Config) { c.TTL = 60 }),
			want: want{action: dns.Create, state: dns.Published, targets: []*dnsv1alpha1.Endpoint{endpoint(testFQDN, "A", 60, "10.0.2.1")}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testCfg
			if tt.cfg != nil {
				cfg = tt.cfg(cfg)
			}
			in := build(tt.mods...)
			before := snapshot(in)

			got := dns.Decide(cfg, in)

			assert.Equal(t, tt.want.action, got.Action, "action")
			assert.Equal(t, tt.want.state, got.State, "state")
			assert.Equal(t, tt.want.requeue, got.RequeueAfter, "requeue")
			if tt.want.reason == "" {
				assert.Nil(t, got.Warning, "warning")
			} else if assert.NotNil(t, got.Warning, "warning") {
				assert.Equal(t, tt.want.reason, got.Warning.Reason)
				if tt.want.message != "" {
					assert.Equal(t, tt.want.message, got.Warning.Message)
				}
				assert.Contains(t, got.Warning.Message, tt.want.msgHas)
			}
			if tt.want.action == dns.Create || tt.want.action == dns.Update {
				require.NotNil(t, got.Desired)
				assert.Equal(t, tt.want.targets, got.Desired.Spec.Endpoints)
			} else {
				assert.Nil(t, got.Desired, "Desired is only for Create and Update")
			}
			assert.Equal(t, snapshot(in), before, "Decide must not modify the objects the caches share")
		})
	}
}

func build(mods ...mut) dns.Inputs {
	in := baseInputs()
	for _, m := range mods {
		m(&in)
	}
	return in
}

type snap struct {
	vm      *kubevirtv1.VirtualMachine
	vmi     *kubevirtv1.VirtualMachineInstance
	current *dnsv1alpha1.DNSEndpoint
	claims  []*dnsv1alpha1.DNSEndpoint
	netcfg  []byte
	ovn     []byte
}

// snapshot deep-copies what Decide reads, to prove it leaves the shared cache objects alone.
func snapshot(in dns.Inputs) snap {
	s := snap{vm: in.VM.DeepCopy(), vmi: in.VMI.DeepCopy(), current: in.Current.DeepCopy()}
	for _, c := range in.Claimants {
		s.claims = append(s.claims, c.DeepCopy())
	}
	s.netcfg, _ = json.Marshal(in.NetCfg)
	s.ovn, _ = json.Marshal(in.OVNIPs)
	return s
}

func TestDecideDesiredObject(t *testing.T) {
	in := build()
	in.OVNIPs = []*kubeovnv1.IP{ovnIP(mac1, "10.0.2.1", "fd00::1")}
	in.VM.UID = "5f0b7a4e"
	got := dns.Decide(testCfg, in)
	require.Equal(t, dns.Create, got.Action)

	b, err := json.Marshal(got.Desired)
	require.NoError(t, err)
	// Label and controller ownerRef in the object that Create sends; no blockOwnerDeletion, annotations or status.
	const golden = `{"metadata":{"name":"vm-web01","namespace":"prod",` +
		`"labels":{"dns.harvesterhci.io/managed-by":"vm-dns-controller"},` +
		`"ownerReferences":[{"apiVersion":"kubevirt.io/v1","kind":"VirtualMachine","name":"web01","uid":"5f0b7a4e","controller":true}]},` +
		`"spec":{"endpoints":[` +
		`{"dnsName":"web01.prod.vms.example.com","targets":["10.0.2.1"],"recordType":"A","recordTTL":300},` +
		`{"dnsName":"web01.prod.vms.example.com","targets":["fd00::1"],"recordType":"AAAA","recordTTL":300}]},"status":{}}`
	assert.Equal(t, golden, string(b))

	// Whatever Create sends is recognized as ours when it comes back.
	assert.Equal(t, dns.Ours, dns.Classify(got.Desired, "web01", "5f0b7a4e"))
	assert.Equal(t, []string{testFQDN}, dns.FQDNsOf(got.Desired))
}

func TestDecideDetailNamesClaimantsInStableOrder(t *testing.T) {
	a := claimant("zeta", "copy", "u2", testFQDN)
	b := claimant("alpha", "copy", "u1", testFQDN)
	want := "also published by alpha/copy (uid u1), zeta/copy (uid u2)"
	for _, claimants := range [][]*dnsv1alpha1.DNSEndpoint{{a, b}, {b, a}} {
		in := build()
		in.Claimants = claimants
		got := dns.Decide(testCfg, in)
		assert.Equal(t, want, got.Detail)
		assert.NotContains(t, got.Warning.Message, "alpha", "the event never names another namespace")
		assert.NotContains(t, got.Warning.Message, "zeta", "the event never names another namespace")
	}
}

// The mutators the table above is made of, shuffled together into inputs nobody wrote by hand.
var allMutators = []mut{
	optOut, optedFalse, deleting, coreFinal, orphanFinal, badName,
	ours, oursOld, oursTTL, oursExtra, oursDot, oursNone, oursOther, stale, unlabeled, orphaned,
	podOnly, twoNICs, noIP, vmiNil, vmiGone, vmiPhase(kubevirtv1.Pending), agentUp, agentDown, sawAgent,
	runningFor(time.Minute), runningFor(longAfter), runningFor(grace), createdAgo(time.Minute),
	withOVN, withNetCfg, claimed,
}

func TestDecideProperties(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for i := range 2000 {
		var mods []mut
		for _, m := range allMutators {
			if rng.Intn(4) == 0 {
				mods = append(mods, m)
			}
		}
		twoClaimants := rng.Intn(2) == 0
		// Extra facts so that the order of the slices can matter: two claimants and two Kube-OVN IPs.
		makeInputs := func() dns.Inputs {
			in := build(mods...)
			if twoClaimants {
				in.Claimants = []*dnsv1alpha1.DNSEndpoint{claimant("other", "copy", "u1", testFQDN), claimant("zz", "copy", "u2", testFQDN)}
			}
			in.OVNIPs = append(in.OVNIPs, ovnIP(mac1, "10.1.0.1", ""), ovnIP(mac2, "10.1.0.2", ""))
			return in
		}
		in := makeInputs()
		first := dns.Decide(testCfg, in)

		assert.Equal(t, first, dns.Decide(testCfg, in), "iteration %d: the same input must give the same result", i)

		permuted := makeInputs()
		shuffle(rng, permuted.Claimants)
		shuffle(rng, permuted.OVNIPs)
		if permuted.VMI != nil {
			shuffle(rng, permuted.VMI.Status.Interfaces)
		}
		assert.Equal(t, first, dns.Decide(testCfg, permuted), "iteration %d: the order of the input slices must not matter", i)

		// Safety: only an object that is ours is ever changed or deleted, and Create needs a free name.
		own := dns.Classify(in.Current, in.VM.Name, in.VM.UID)
		switch first.Action {
		case dns.Create:
			assert.Equal(t, dns.Absent, own, "iteration %d", i)
		case dns.Update, dns.Delete:
			assert.Equal(t, dns.Ours, own, "iteration %d", i)
		}
		assert.Equal(t, first.Action == dns.Create || first.Action == dns.Update, first.Desired != nil, "iteration %d", i)
		// A VM deleted with --cascade=orphan never loses its record to us.
		if in.VM.DeletionTimestamp != nil && slices.Contains(in.VM.Finalizers, metav1.FinalizerOrphanDependents) {
			assert.Equal(t, dns.None, first.Action, "iteration %d", i)
		}
	}
}
