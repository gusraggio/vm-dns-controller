package dns_test

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubevirtv1 "kubevirt.io/api/core/v1"

	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	networkv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/network.harvesterhci.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
)

func TestCanonicalMAC(t *testing.T) {
	tests := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{in: "aa:bb:cc:dd:ee:01", want: "aa:bb:cc:dd:ee:01", wantOK: true},
		{in: "AA:BB:CC:DD:EE:01", want: "aa:bb:cc:dd:ee:01", wantOK: true},
		{in: "AA-BB-CC-DD-EE-01", want: "aa:bb:cc:dd:ee:01", wantOK: true},
		{in: "aabb.ccdd.ee01", want: "aa:bb:cc:dd:ee:01", wantOK: true},
		{in: ""},
		{in: "not-a-mac"},
		{in: "aa:bb:cc:dd:ee"},
		{in: "aa:bb:cc:dd:ee:0g"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, ok := dns.CanonicalMAC(tt.in)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Every combination of the four sources on one NIC: the first present one wins and the rest are ignored.
func TestAddressesPrecedenceMatrix(t *testing.T) {
	type src struct {
		name   string
		v4, v6 []string
	}
	sources := []src{
		{name: "vmnetcfg", v4: []string{"10.0.0.1"}},
		{name: "kubeovn", v4: []string{"10.0.1.1"}, v6: []string{"fd00:1::1"}},
		{name: "vmi", v4: []string{"10.0.2.1"}},
		{name: "static", v4: []string{"10.0.3.1"}},
	}
	for mask := range 1 << len(sources) {
		var present []string
		for i, s := range sources {
			if mask&(1<<i) != 0 {
				present = append(present, s.name)
			}
		}
		t.Run(fmt.Sprintf("%v", present), func(t *testing.T) {
			vm := newVM(nicDef{"net1", mac1})
			vm.Annotations = map[string]string{}
			in := dns.Inputs{VM: vm}
			if mask&1 != 0 {
				in.NetCfg = netCfg(testUID, allocated(mac1, "10.0.0.1"))
			}
			if mask&2 != 0 {
				in.OVNIPs = []*kubeovnv1.IP{ovnIP(mac1, "10.0.1.1", "fd00:1::1")}
			}
			if mask&4 != 0 {
				in.VMI = newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1"))
			}
			if mask&8 != 0 {
				vm.Annotations[dns.StaticIPAnnotationPrefix+"net1"] = "10.0.3.1"
			}

			v4, v6, unsourced := dns.Addresses(dns.Config{StaticIPSource: true}, in)

			if mask == 0 {
				assert.Nil(t, v4)
				assert.Nil(t, v6)
				assert.Equal(t, []string{"net1"}, unsourced)
				return
			}
			var winner src
			for i, s := range sources {
				if mask&(1<<i) != 0 {
					winner = s
					break
				}
			}
			assert.Equal(t, addrs(winner.v4...), v4)
			assert.Equal(t, addrs(winner.v6...), v6)
			assert.Nil(t, unsourced)
		})
	}
}

func TestAddresses(t *testing.T) {
	staticOn := dns.Config{StaticIPSource: true}
	withStatic := func(vm *kubevirtv1.VirtualMachine, nic, ip string) *kubevirtv1.VirtualMachine {
		vm.Annotations = map[string]string{dns.StaticIPAnnotationPrefix + nic: ip}
		return vm
	}
	annotated := func(vm *kubevirtv1.VirtualMachine, json string) *kubevirtv1.VirtualMachine {
		vm.Annotations = map[string]string{dns.MACAnnotation: json}
		return vm
	}
	now := metav1.NewTime(time.Unix(1700000000, 0))
	deleting := func(c *networkv1alpha1.VirtualMachineNetworkConfig) *networkv1alpha1.VirtualMachineNetworkConfig {
		c.DeletionTimestamp = &now
		return c
	}
	deletingIP := func(ip *kubeovnv1.IP) *kubeovnv1.IP { ip.DeletionTimestamp = &now; return ip }
	vmiDeleting := func(v *kubevirtv1.VirtualMachineInstance) *kubevirtv1.VirtualMachineInstance {
		v.DeletionTimestamp = &now
		return v
	}
	noRefs := func(c *networkv1alpha1.VirtualMachineNetworkConfig) *networkv1alpha1.VirtualMachineNetworkConfig {
		c.OwnerReferences = nil
		return c
	}
	pending := allocated(mac1, "10.0.0.1")
	pending.State = "Pending"
	stale := allocated(mac1, "10.0.0.1")
	stale.State = "Stale"
	noState := allocated(mac1, "10.0.0.1")
	noState.State = ""
	otherNetwork := allocated(mac1, "10.0.0.1")
	otherNetwork.NetworkName = "default/net2"

	tests := []struct {
		name          string
		cfg           dns.Config
		in            dns.Inputs
		wantV4        []string
		wantV6        []string
		wantUnsourced []string
	}{
		// MAC of the NIC
		{
			name:   "MAC from the spec",
			in:     dns.Inputs{VM: newVM(nicDef{"net1", mac1}), NetCfg: netCfg(testUID, allocated(mac1, "10.0.0.1"))},
			wantV4: []string{"10.0.0.1"},
		},
		{
			name:   "MAC from the annotation when the spec has none",
			in:     dns.Inputs{VM: annotated(newVM(nicDef{"net1", ""}), `{"net1":"`+mac1+`"}`), NetCfg: netCfg(testUID, allocated(mac1, "10.0.0.1"))},
			wantV4: []string{"10.0.0.1"},
		},
		{
			name: "the spec MAC wins over the annotation",
			in: dns.Inputs{
				VM:     annotated(newVM(nicDef{"net1", mac1}), `{"net1":"`+mac2+`"}`),
				NetCfg: netCfg(testUID, allocated(mac1, "10.0.0.1"), allocated(mac2, "10.0.0.2")),
			},
			wantV4: []string{"10.0.0.1"},
		},
		{
			name: "an empty annotation MAC does not join",
			in: dns.Inputs{
				VM:     annotated(newVM(nicDef{"net1", ""}), `{"net1":""}`),
				NetCfg: netCfg(testUID, allocated("", "10.0.0.1")),
				VMI:    newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1")),
			},
			wantV4: []string{"10.0.2.1"},
		},
		{
			name: "broken annotation JSON is ignored and falls to the VMI",
			in: dns.Inputs{
				VM:     annotated(newVM(nicDef{"net1", ""}), `{"net1":`),
				NetCfg: netCfg(testUID, allocated(mac1, "10.0.0.1")),
				VMI:    newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1")),
			},
			wantV4: []string{"10.0.2.1"},
		},
		{
			name: "annotation of the wrong shape is ignored as a whole",
			in: dns.Inputs{
				VM:     annotated(newVM(nicDef{"net1", ""}), `{"net1":"`+mac1+`","net2":5}`),
				NetCfg: netCfg(testUID, allocated(mac1, "10.0.0.1")),
				VMI:    newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1")),
			},
			wantV4: []string{"10.0.2.1"},
		},
		{
			name:   "broken annotation JSON does not hide the spec MAC",
			in:     dns.Inputs{VM: annotated(newVM(nicDef{"net1", mac1}), `{"net1":`), NetCfg: netCfg(testUID, allocated(mac1, "10.0.0.1"))},
			wantV4: []string{"10.0.0.1"},
		},
		{
			name: "MAC that does not parse does not join by MAC but joins by name in the VMI",
			in: dns.Inputs{
				VM:     newVM(nicDef{"net1", "not-a-mac"}),
				NetCfg: netCfg(testUID, allocated("not-a-mac", "10.0.0.1")),
				OVNIPs: []*kubeovnv1.IP{ovnIP("not-a-mac", "10.0.1.1", "")},
				VMI:    newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1")),
			},
			wantV4: []string{"10.0.2.1"},
		},
		{
			name: "MAC that does not parse still joins by name in the static annotation",
			cfg:  staticOn,
			in: dns.Inputs{
				VM:     withStatic(newVM(nicDef{"net1", "not-a-mac"}), "net1", "10.0.3.1"),
				NetCfg: netCfg(testUID, allocated("not-a-mac", "10.0.0.1")),
			},
			wantV4: []string{"10.0.3.1"},
		},
		{
			name: "NIC without a MAC joins only by name",
			in: dns.Inputs{
				VM:     newVM(nicDef{"net1", ""}),
				NetCfg: netCfg(testUID, allocated("", "10.0.0.1")),
				OVNIPs: []*kubeovnv1.IP{ovnIP("", "10.0.1.1", "")},
				VMI:    newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1")),
			},
			wantV4: []string{"10.0.2.1"},
		},
		{
			name: "vmnetcfg written in canonical form joins a spec MAC written in uppercase",
			in: dns.Inputs{
				VM:     newVM(nicDef{"net1", "AA:BB:CC:DD:EE:01"}),
				NetCfg: netCfg(testUID, allocated(mac1, "10.0.0.1")),
			},
			wantV4: []string{"10.0.0.1"},
		},

		// vmnetcfg
		{
			name:          "vmnetcfg with deletionTimestamp is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), NetCfg: deleting(netCfg(testUID, allocated(mac1, "10.0.0.1")))},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "vmnetcfg without ownerReferences is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), NetCfg: noRefs(netCfg(testUID, allocated(mac1, "10.0.0.1")))},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "vmnetcfg of another VM with the same name is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), NetCfg: netCfg("older-uid", allocated(mac1, "10.0.0.1"))},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "vmnetcfg Pending is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), NetCfg: netCfg(testUID, pending)},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "vmnetcfg Stale is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), NetCfg: netCfg(testUID, stale)},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "vmnetcfg without a state is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), NetCfg: netCfg(testUID, noState)},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "vmnetcfg for another MAC is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), NetCfg: netCfg(testUID, allocated(mac2, "10.0.0.2"))},
			wantUnsourced: []string{"net1"},
		},
		{
			// vm-dhcp keys an allocation by network and MAC: a NIC moved to another network keeps its MAC.
			name: "vmnetcfg of another network is ignored",
			in: dns.Inputs{
				VM:     newVM(nicDef{"net1", mac1}),
				NetCfg: netCfg(testUID, otherNetwork),
				VMI:    newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1")),
			},
			wantV4: []string{"10.0.2.1"},
		},
		{
			name:          "Allocated without an address falls through",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), NetCfg: netCfg(testUID, allocated(mac1, ""))},
			wantUnsourced: []string{"net1"},
		},
		{
			name: "a vmnetcfg that only has addresses to discard falls through to the next source",
			in: dns.Inputs{
				VM:     newVM(nicDef{"net1", mac1}),
				NetCfg: netCfg(testUID, allocated(mac1, "169.254.1.1")),
				VMI:    newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1")),
			},
			wantV4: []string{"10.0.2.1"},
		},
		{
			name: "a stale vmnetcfg lets the guest agent's address through",
			in: dns.Inputs{
				VM:     newVM(nicDef{"net1", mac1}),
				NetCfg: deleting(netCfg(testUID, allocated(mac1, "10.0.0.1"))),
				VMI:    newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1")),
			},
			wantV4: []string{"10.0.2.1"},
		},

		// Kube-OVN
		{
			name:   "Kube-OVN v4 and v6",
			in:     dns.Inputs{VM: newVM(nicDef{"net1", mac1}), OVNIPs: []*kubeovnv1.IP{ovnIP(mac1, "10.1.0.5", "fd00:1::5")}},
			wantV4: []string{"10.1.0.5"},
			wantV6: []string{"fd00:1::5"},
		},
		{
			name:   "Kube-OVN with only v6",
			in:     dns.Inputs{VM: newVM(nicDef{"net1", mac1}), OVNIPs: []*kubeovnv1.IP{ovnIP(mac1, "", "fd00:1::5")}},
			wantV6: []string{"fd00:1::5"},
		},
		{
			name:          "Kube-OVN IP with deletionTimestamp is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), OVNIPs: []*kubeovnv1.IP{deletingIP(ovnIP(mac1, "10.1.0.5", ""))}},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "Kube-OVN IP of another MAC is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), OVNIPs: []*kubeovnv1.IP{ovnIP(mac2, "10.1.0.5", "")}},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "Kube-OVN IP with a MAC that does not parse is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), OVNIPs: []*kubeovnv1.IP{ovnIP("zz", "10.1.0.5", "")}},
			wantUnsourced: []string{"net1"},
		},
		{
			name:   "nil entries among the Kube-OVN IPs are skipped",
			in:     dns.Inputs{VM: newVM(nicDef{"net1", mac1}), OVNIPs: []*kubeovnv1.IP{nil, ovnIP(mac1, "10.1.0.5", "")}},
			wantV4: []string{"10.1.0.5"},
		},
		{
			name:   "Kube-OVN IPs of two NICs are told apart by MAC",
			in:     dns.Inputs{VM: newVM(nicDef{"net1", mac1}, nicDef{"net2", mac2}), OVNIPs: []*kubeovnv1.IP{ovnIP(mac1, "10.1.0.5", ""), ovnIP(mac2, "10.2.0.5", "")}},
			wantV4: []string{"10.1.0.5", "10.2.0.5"},
		},

		// VMI
		{
			name:   "VMI IPv4 of the NIC",
			in:     dns.Inputs{VM: newVM(nicDef{"net1", mac1}), VMI: newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1"))},
			wantV4: []string{"10.0.2.1"},
		},
		{
			name:   "VMI IPv6 is discarded, IPv4 kept",
			in:     dns.Inputs{VM: newVM(nicDef{"net1", mac1}), VMI: newVMI(kubevirtv1.Running, vmiIface("net1", "fd00::2", "10.0.2.1", "2001:db8::2"))},
			wantV4: []string{"10.0.2.1"},
		},
		{
			name:          "VMI with only IPv6 gives nothing",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), VMI: newVMI(kubevirtv1.Running, vmiIface("net1", "fd00::2"))},
			wantUnsourced: []string{"net1"},
		},
		{
			name: "VMI with only IPv6 falls through to the static annotation",
			cfg:  staticOn,
			in: dns.Inputs{
				VM:  withStatic(newVM(nicDef{"net1", mac1}), "net1", "10.0.3.1"),
				VMI: newVMI(kubevirtv1.Running, vmiIface("net1", "fd00::2")),
			},
			wantV4: []string{"10.0.3.1"},
		},
		{
			name:          "VMI interface of another name (guest-only interface) is excluded",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), VMI: newVMI(kubevirtv1.Running, vmiIface("eth9", "10.0.2.1"))},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "VMI nil",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1})},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "VMI with deletionTimestamp",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), VMI: vmiDeleting(newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1")))},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "VMI outside Running is ignored even with an address in its status",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), VMI: newVMI(kubevirtv1.Scheduled, vmiIface("net1", "10.0.2.1"))},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "VMI that has Succeeded is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), VMI: newVMI(kubevirtv1.Succeeded, vmiIface("net1", "10.0.2.1"))},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "VMI without a phase is ignored",
			in:            dns.Inputs{VM: newVM(nicDef{"net1", mac1}), VMI: newVMI("", vmiIface("net1", "10.0.2.1"))},
			wantUnsourced: []string{"net1"},
		},
		{
			name:   "VMI phase Running with a mapped IPv4",
			in:     dns.Inputs{VM: newVM(nicDef{"net1", mac1}), VMI: newVMI(kubevirtv1.Running, vmiIface("net1", "::ffff:10.0.2.1"))},
			wantV4: []string{"10.0.2.1"},
		},

		// static annotation
		{
			name:   "static annotation on",
			cfg:    staticOn,
			in:     dns.Inputs{VM: withStatic(newVM(nicDef{"net1", mac1}), "net1", "10.0.3.1")},
			wantV4: []string{"10.0.3.1"},
		},
		{
			name:          "static annotation off",
			in:            dns.Inputs{VM: withStatic(newVM(nicDef{"net1", mac1}), "net1", "10.0.3.1")},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "static annotation for another NIC",
			cfg:           staticOn,
			in:            dns.Inputs{VM: withStatic(newVM(nicDef{"net1", mac1}), "net2", "10.0.3.1")},
			wantUnsourced: []string{"net1"},
		},
		{
			name:          "static annotation with IPv6 is discarded",
			cfg:           staticOn,
			in:            dns.Inputs{VM: withStatic(newVM(nicDef{"net1", mac1}), "net1", "fd00::3")},
			wantUnsourced: []string{"net1"},
		},

		// NIC eligibility
		{
			name: "pod network is excluded",
			in: dns.Inputs{
				VM:  withPodNetwork(newVM()),
				VMI: newVMI(kubevirtv1.Running, vmiIface("default", "10.244.0.5")),
			},
		},
		{
			name: "pod network is excluded next to a Multus NIC",
			in: dns.Inputs{
				VM:  withPodNetwork(newVM(nicDef{"net1", mac1})),
				VMI: newVMI(kubevirtv1.Running, vmiIface("default", "10.244.0.5"), vmiIface("net1", "10.0.2.1")),
			},
			wantV4: []string{"10.0.2.1"},
		},
		{
			name: "VM without a template",
			in:   dns.Inputs{VM: &kubevirtv1.VirtualMachine{}},
		},
		{
			name: "NICs are a union, deduplicated",
			in: dns.Inputs{
				VM:  newVM(nicDef{"net1", mac1}, nicDef{"net2", mac2}),
				VMI: newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1"), vmiIface("net2", "10.0.2.1", "10.0.1.9")),
			},
			wantV4: []string{"10.0.1.9", "10.0.2.1"},
		},
		{
			name: "each NIC picks its own source and the missing NICs are listed sorted",
			in: dns.Inputs{
				VM:     newVM(nicDef{"net3", "aa:bb:cc:dd:ee:03"}, nicDef{"net2", mac2}, nicDef{"net1", mac1}),
				NetCfg: netCfg(testUID, allocated(mac1, "10.0.0.1")),
			},
			wantV4:        []string{"10.0.0.1"},
			wantUnsourced: []string{"net2", "net3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v4, v6, unsourced := dns.Addresses(tt.cfg, tt.in)
			assert.Equal(t, addrs(tt.wantV4...), v4)
			assert.Equal(t, addrs(tt.wantV6...), v6)
			assert.Equal(t, tt.wantUnsourced, unsourced)
		})
	}
}

// Uppercase, hyphens and dots are spelled the way vm-dhcp copies them: as-is to the vmnetcfg. That is not the
// form its DHCP server answers to, so the guest never gets that IP and we do not publish it.
func TestAddressesMACSpelling(t *testing.T) {
	for _, spelling := range []string{"AA:BB:CC:DD:EE:01", "AA-BB-CC-DD-EE-01", "aa-bb-cc-dd-ee-01", "aabb.ccdd.ee01"} {
		t.Run(spelling, func(t *testing.T) {
			vm := newVM(nicDef{"net1", spelling})
			vmi := newVMI(kubevirtv1.Running, vmiIface("net1", "10.0.2.1"))
			netcfg := netCfg(testUID, allocated(spelling, "10.0.0.1"))
			ovn := []*kubeovnv1.IP{ovnIP(spelling, "10.1.0.5", "")}

			v4, _, _ := dns.Addresses(dns.Config{}, dns.Inputs{VM: vm, VMI: vmi, NetCfg: netcfg})
			assert.Equal(t, addrs("10.0.2.1"), v4, "the Allocated vmnetcfg does not join and the NIC falls to the VMI")

			v4, _, _ = dns.Addresses(dns.Config{}, dns.Inputs{VM: vm, VMI: vmi, NetCfg: netcfg, OVNIPs: ovn})
			assert.Equal(t, addrs("10.1.0.5"), v4, "Kube-OVN joins whatever the spelling")
		})
	}
}

func TestAddressesValidity(t *testing.T) {
	// Through Kube-OVN (v6 field) and the VMI (v4 only), the two ways an address of each family arrives.
	tests := []struct {
		raw    string
		want   string // "" = discarded
		wantV6 bool
	}{
		{raw: "10.1.2.3", want: "10.1.2.3"},
		{raw: "172.16.0.1", want: "172.16.0.1"},
		{raw: "192.168.1.1", want: "192.168.1.1"},
		{raw: "100.64.0.1", want: "100.64.0.1"},
		{raw: "8.8.8.8", want: "8.8.8.8"},
		{raw: "fd00::1", want: "fd00::1", wantV6: true},
		{raw: "2001:db8::1", want: "2001:db8::1", wantV6: true},
		{raw: "::ffff:10.0.0.5", want: "10.0.0.5"},
		{raw: "127.0.0.1"},
		{raw: "169.254.1.1"},
		{raw: "224.0.0.1"},
		{raw: "0.0.0.0"},
		{raw: "255.255.255.255"},
		{raw: "::1"},
		{raw: "fe80::1"},
		{raw: "ff02::1"},
		{raw: "::"},
		{raw: "::ffff:127.0.0.1"},
		{raw: "2001:db8::1%eth0"}, // a zone would end up in the DNS target
		{raw: ""},
		{raw: "not-an-ip"},
		{raw: "10.0.0.256"},
		{raw: " 10.0.0.1"},
		{raw: "10.0.0.1/24"},
		{raw: "10.0.0"},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			want4, want6 := addrs(), addrs()
			if tt.want != "" && tt.wantV6 {
				want6 = addrs(tt.want)
			} else if tt.want != "" {
				want4 = addrs(tt.want)
			}

			// the address in the v6 field of Kube-OVN (any family may come through it)
			vm := newVM(nicDef{"net1", mac1})
			v4, v6, _ := dns.Addresses(dns.Config{}, dns.Inputs{VM: vm, OVNIPs: []*kubeovnv1.IP{ovnIP(mac1, "", tt.raw)}})
			assert.Equal(t, want4, v4)
			assert.Equal(t, want6, v6)

			// the same string from the VMI: only IPv4 survives
			v4, v6, _ = dns.Addresses(dns.Config{}, dns.Inputs{VM: vm, VMI: newVMI(kubevirtv1.Running, vmiIface("net1", tt.raw))})
			assert.Equal(t, want4, v4)
			assert.Nil(t, v6)
		})
	}
}

// The output does not depend on the order of any slice in the inputs.
func TestAddressesPermutation(t *testing.T) {
	nics := []nicDef{{"net1", mac1}, {"net2", mac2}, {"net3", "aa:bb:cc:dd:ee:03"}, {"net4", "aa:bb:cc:dd:ee:04"}, {"net5", ""}}
	build := func() dns.Inputs {
		vm := withPodNetwork(newVM(nics...))
		vm.Annotations = map[string]string{dns.StaticIPAnnotationPrefix + "net4": "10.0.3.4"}
		net2 := allocated(mac2, "10.0.0.2")
		net2.NetworkName = "default/net2"
		return dns.Inputs{
			VM:     vm,
			NetCfg: netCfg(testUID, allocated(mac1, "10.0.0.1"), net2, allocated("aa:bb:cc:dd:ee:09", "10.0.0.9")),
			OVNIPs: []*kubeovnv1.IP{ovnIP("aa:bb:cc:dd:ee:03", "10.0.1.3", "fd00::3"), ovnIP("aa:bb:cc:dd:ee:04", "", ""), ovnIP(mac2, "10.0.1.2", "fd00::2")},
			VMI: newVMI(kubevirtv1.Running,
				vmiIface("net1", "10.0.2.1"), vmiIface("net2", "10.0.2.2"), vmiIface("net5", "10.0.2.5", "10.0.2.6"), vmiIface("eth0", "10.9.9.9")),
		}
	}
	cfg := dns.Config{StaticIPSource: true}
	wantV4, wantV6, wantUnsourced := dns.Addresses(cfg, build())
	require.NotEmpty(t, wantV4)
	require.NotEmpty(t, wantV6)

	rng := rand.New(rand.NewSource(1))
	for i := range 50 {
		in := build()
		shuffle(rng, in.NetCfg.Status.NetworkConfigs)
		shuffle(rng, in.OVNIPs)
		shuffle(rng, in.VMI.Status.Interfaces)
		shuffle(rng, in.VM.Spec.Template.Spec.Networks)
		shuffle(rng, in.VM.Spec.Template.Spec.Domain.Devices.Interfaces)
		for j := range in.VMI.Status.Interfaces {
			shuffle(rng, in.VMI.Status.Interfaces[j].IPs)
		}
		v4, v6, unsourced := dns.Addresses(cfg, in)
		assert.Equal(t, wantV4, v4, "permutation %d", i)
		assert.Equal(t, wantV6, v6, "permutation %d", i)
		assert.Equal(t, wantUnsourced, unsourced, "permutation %d", i)
	}
}

func shuffle[T any](rng *rand.Rand, s []T) {
	rng.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] })
}
