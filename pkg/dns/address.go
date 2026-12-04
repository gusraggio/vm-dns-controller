package dns

import (
	"encoding/json"
	"net"
	"net/netip"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubevirtv1 "kubevirt.io/api/core/v1"
)

// nic is an eligible interface of the VM: a Multus network.
type nic struct {
	name    string
	network string // the Multus networkName, as written in the spec
	mac     string // CanonicalMAC of the NIC's MAC; "" if it has none or it does not parse
}

// source yields the raw address candidates one IP source has for a NIC.
type source struct {
	candidates func(cfg Config, in Inputs, n nic) []string
	v4Only     bool
}

// addressSources is the per-NIC precedence of docs/design.md §6.4: the first source with at least one valid
// address wins and the rest are ignored for that NIC.
var addressSources = []source{
	{candidates: fromNetCfg},
	{candidates: fromKubeOVN},
	{candidates: fromVMI, v4Only: true},
	{candidates: fromStaticAnnotation, v4Only: true},
}

const netCfgAllocated = "Allocated"

// Addresses returns the union, sorted and deduplicated, of the addresses of the VM's Multus NICs, split by
// family, and the sorted names of the NICs that no source gave an address.
func Addresses(cfg Config, in Inputs) (v4, v6 []netip.Addr, unsourced []string) {
	var all []netip.Addr
	for _, n := range eligibleNICs(in.VM) {
		got := nicAddresses(cfg, in, n)
		if len(got) == 0 {
			unsourced = append(unsourced, n.name)
		}
		all = append(all, got...)
	}
	slices.SortFunc(all, netip.Addr.Compare)
	all = slices.Compact(all)
	for _, a := range all {
		if a.Is4() {
			v4 = append(v4, a)
		} else {
			v6 = append(v6, a)
		}
	}
	slices.Sort(unsourced)
	return v4, v6, slices.Compact(unsourced)
}

func nicAddresses(cfg Config, in Inputs, n nic) []netip.Addr {
	for _, s := range addressSources {
		var valid []netip.Addr
		for _, raw := range s.candidates(cfg, in, n) {
			if a, ok := validAddr(raw); ok && (a.Is4() || !s.v4Only) {
				valid = append(valid, a)
			}
		}
		if len(valid) > 0 {
			return valid
		}
	}
	return nil
}

// validAddr keeps global unicast addresses (RFC 1918 and ULA included) and unmaps IPv4-in-IPv6.
func validAddr(raw string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Addr{}, false
	}
	a = a.Unmap()
	// A zoned address would put "%eth0" in a DNS target.
	return a, a.IsGlobalUnicast() && a.Zone() == ""
}

// CanonicalMAC returns the lowercase, colon-separated form of a hardware address.
func CanonicalMAC(s string) (string, bool) {
	hw, err := net.ParseMAC(s)
	if err != nil {
		return "", false
	}
	return hw.String(), true
}

func eligibleNICs(vm *kubevirtv1.VirtualMachine) []nic {
	if vm.Spec.Template == nil {
		return nil
	}
	spec := &vm.Spec.Template.Spec
	annotated := annotatedMACs(vm)
	var nics []nic
	for _, network := range spec.Networks {
		if network.Multus == nil {
			continue
		}
		mac := annotated[network.Name]
		for _, iface := range spec.Domain.Devices.Interfaces {
			if iface.Name == network.Name && iface.MacAddress != "" {
				mac = iface.MacAddress // the spec wins over the annotation, as in vm-dhcp
			}
		}
		n := nic{name: network.Name, network: network.Multus.NetworkName}
		n.mac, _ = CanonicalMAC(mac)
		nics = append(nics, n)
	}
	return nics
}

// annotatedMACs reads the nic->mac JSON that Harvester copies from the VMI status once the VMI is Running, and
// backfills into empty spec MACs. A broken value is ignored.
func annotatedMACs(vm *kubevirtv1.VirtualMachine) map[string]string {
	raw := vm.Annotations[MACAnnotation]
	if raw == "" {
		return nil
	}
	var macs map[string]string
	if err := json.Unmarshal([]byte(raw), &macs); err != nil {
		return nil // a half-read map would be worse than none
	}
	return macs
}

// fromNetCfg joins only an entry of the NIC's network whose MAC is the canonical form of the NIC's MAC. vm-dhcp
// keys an allocation by both, copied as-is from the spec, and its DHCP server serves the pool of that network and
// answers only to the canonical MAC: any other entry is an IP the guest never gets.
// Only a vmnetcfg of this very VM counts: vm-dhcp sets the ownerRef, and one left by an earlier VM of the same
// name or stuck in Terminating after the add-on was disabled must not win.
func fromNetCfg(_ Config, in Inputs, n nic) []string {
	nc := in.NetCfg
	if nc == nil || nc.DeletionTimestamp != nil || n.mac == "" || !ownedBy(nc.OwnerReferences, in.VM) {
		return nil
	}
	var out []string
	for _, c := range nc.Status.NetworkConfigs {
		if c.State == netCfgAllocated && c.NetworkName == n.network && c.MACAddress == n.mac {
			out = append(out, c.AllocatedIPAddress)
		}
	}
	return out
}

// fromKubeOVN canonicalizes both ends: OVN compares hardware addresses, not strings.
func fromKubeOVN(_ Config, in Inputs, n nic) []string {
	if n.mac == "" {
		return nil
	}
	var out []string
	for _, ip := range in.OVNIPs {
		if ip == nil || ip.DeletionTimestamp != nil {
			continue
		}
		if mac, ok := CanonicalMAC(ip.Spec.MacAddress); ok && mac == n.mac {
			out = append(out, ip.Spec.V4IPAddress, ip.Spec.V6IPAddress)
		}
	}
	return out
}

func fromVMI(_ Config, in Inputs, n nic) []string {
	vmi := in.VMI
	if vmi == nil || vmi.DeletionTimestamp != nil || vmi.Status.Phase != kubevirtv1.Running {
		return nil
	}
	var out []string
	for _, iface := range vmi.Status.Interfaces {
		if iface.Name == n.name {
			out = append(out, iface.IPs...)
		}
	}
	return out
}

func fromStaticAnnotation(cfg Config, in Inputs, n nic) []string {
	if !cfg.StaticIPSource {
		return nil
	}
	if ip, ok := in.VM.Annotations[StaticIPAnnotationPrefix+n.name]; ok {
		return []string{ip}
	}
	return nil
}

func ownedBy(refs []metav1.OwnerReference, vm *kubevirtv1.VirtualMachine) bool {
	return slices.ContainsFunc(refs, func(r metav1.OwnerReference) bool { return r.UID == vm.UID })
}
