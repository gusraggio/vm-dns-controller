package dns_test

import (
	"net/netip"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	networkv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/network.harvesterhci.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
)

func managedLabels() map[string]string {
	return map[string]string{dns.ManagedLabel: dns.ManagedValue}
}

// controllerRef is a controller ownerRef to a VirtualMachine written by hand, not by the core.
func controllerRef(apiVersion, kind, name string, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: apiVersion, Kind: kind, Name: name, UID: uid, Controller: ptr.To(true)}
}

func vmRef(name string, uid types.UID) metav1.OwnerReference {
	return controllerRef("kubevirt.io/v1", "VirtualMachine", name, uid)
}

func endpoint(dnsName, recordType string, ttl int64, targets ...string) *dnsv1alpha1.Endpoint {
	return &dnsv1alpha1.Endpoint{
		DNSName:    dnsName,
		RecordType: recordType,
		RecordTTL:  dnsv1alpha1.TTL(ttl),
		Targets:    targets,
	}
}

func dnsEndpoint(namespace, name string, labels map[string]string, refs []metav1.OwnerReference, eps ...*dnsv1alpha1.Endpoint) *dnsv1alpha1.DNSEndpoint {
	return &dnsv1alpha1.DNSEndpoint{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: labels, OwnerReferences: refs},
		Spec:       dnsv1alpha1.DNSEndpointSpec{Endpoints: eps},
	}
}

// addrs parses addresses; with none it returns nil, which is what the core returns for an empty family.
func addrs(ss ...string) []netip.Addr {
	var out []netip.Addr
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

const (
	testNS  = "prod"
	testUID = types.UID("uid-web01")
	mac1    = "aa:bb:cc:dd:ee:01"
	mac2    = "aa:bb:cc:dd:ee:02"
)

// nicDef is a Multus NIC; an empty mac leaves the interface without one.
type nicDef struct{ name, mac string }

func newVM(nics ...nicDef) *kubevirtv1.VirtualMachine {
	vm := &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "web01", Namespace: testNS, UID: testUID, Labels: map[string]string{dns.OptInLabel: "true"}},
		Spec:       kubevirtv1.VirtualMachineSpec{Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{}},
	}
	spec := &vm.Spec.Template.Spec
	for _, n := range nics {
		spec.Networks = append(spec.Networks, kubevirtv1.Network{
			Name:          n.name,
			NetworkSource: kubevirtv1.NetworkSource{Multus: &kubevirtv1.MultusNetwork{NetworkName: "default/" + n.name}},
		})
		spec.Domain.Devices.Interfaces = append(spec.Domain.Devices.Interfaces, kubevirtv1.Interface{Name: n.name, MacAddress: n.mac})
	}
	return vm
}

func withPodNetwork(vm *kubevirtv1.VirtualMachine) *kubevirtv1.VirtualMachine {
	spec := &vm.Spec.Template.Spec
	spec.Networks = append(spec.Networks, kubevirtv1.Network{Name: "default", NetworkSource: kubevirtv1.NetworkSource{Pod: &kubevirtv1.PodNetwork{}}})
	spec.Domain.Devices.Interfaces = append(spec.Domain.Devices.Interfaces, kubevirtv1.Interface{Name: "default"})
	return vm
}

func newVMI(phase kubevirtv1.VirtualMachineInstancePhase, ifaces ...kubevirtv1.VirtualMachineInstanceNetworkInterface) *kubevirtv1.VirtualMachineInstance {
	return &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "web01", Namespace: testNS},
		Status:     kubevirtv1.VirtualMachineInstanceStatus{Phase: phase, Interfaces: ifaces},
	}
}

func vmiIface(name string, ips ...string) kubevirtv1.VirtualMachineInstanceNetworkInterface {
	return kubevirtv1.VirtualMachineInstanceNetworkInterface{Name: name, IPs: ips}
}

// allocated is a vmnetcfg entry as vm-dhcp writes it for the NIC net1, with the MAC copied from the VM spec.
func allocated(mac, ip string) networkv1alpha1.NetworkConfigStatus {
	return networkv1alpha1.NetworkConfigStatus{MACAddress: mac, NetworkName: "default/net1", AllocatedIPAddress: ip, State: "Allocated"}
}

// netCfg is owned by the VM with the given UID, as vm-dhcp creates it (no controller flag).
func netCfg(owner types.UID, entries ...networkv1alpha1.NetworkConfigStatus) *networkv1alpha1.VirtualMachineNetworkConfig {
	return &networkv1alpha1.VirtualMachineNetworkConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: "web01", Namespace: testNS,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "kubevirt.io/v1", Kind: "VirtualMachine", Name: "web01", UID: owner}},
		},
		Status: networkv1alpha1.VirtualMachineNetworkConfigStatus{NetworkConfigs: entries},
	}
}

func ovnIP(mac, v4, v6 string) *kubeovnv1.IP {
	return &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: "web01.prod.net1"},
		Spec: kubeovnv1.IPSpec{
			PodName: "web01", Namespace: testNS, PodType: "VirtualMachine",
			MacAddress: mac, V4IPAddress: v4, V6IPAddress: v6,
		},
	}
}
