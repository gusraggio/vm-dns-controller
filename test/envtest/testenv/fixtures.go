package testenv

import (
	"crypto/sha1"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"

	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
)

// NIC is the name of the one Multus interface of a fixture VM.
const NIC = "nic1"

// MAC is a locally administered MAC address derived from a name, so a VM and its Kube-OVN IP agree.
func MAC(name string) string {
	h := sha1.Sum([]byte(name))
	return fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", h[0], h[1], h[2], h[3], h[4])
}

// VM is a VirtualMachine that opted in, with one Multus interface and no address source.
func VM(namespace, name string) *kubevirtv1.VirtualMachine {
	return &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{dns.OptInLabel: "true"}},
		Spec: kubevirtv1.VirtualMachineSpec{
			RunStrategy: ptr.To(kubevirtv1.RunStrategyHalted),
			Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{Spec: kubevirtv1.VirtualMachineInstanceSpec{
				Domain: kubevirtv1.DomainSpec{Devices: kubevirtv1.Devices{Interfaces: []kubevirtv1.Interface{{
					Name:                   NIC,
					MacAddress:             MAC(name),
					InterfaceBindingMethod: kubevirtv1.InterfaceBindingMethod{Bridge: &kubevirtv1.InterfaceBridge{}},
				}}}},
				Networks: []kubevirtv1.Network{{
					Name:          NIC,
					NetworkSource: kubevirtv1.NetworkSource{Multus: &kubevirtv1.MultusNetwork{NetworkName: "default/net"}},
				}},
			}},
		},
	}
}

// WithStaticIP adds the static-ip annotation of the NIC. Start the controller with StaticIPSource for it to count.
func WithStaticIP(vm *kubevirtv1.VirtualMachine, ip string) *kubevirtv1.VirtualMachine {
	if vm.Annotations == nil {
		vm.Annotations = map[string]string{}
	}
	vm.Annotations[dns.StaticIPAnnotationPrefix+NIC] = ip
	return vm
}

// KubeOVNIP is the IP Kube-OVN allocated to the VM's NIC.
func KubeOVNIP(namespace, vmName, v4, v6 string) *kubeovnv1.IP {
	return &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: vmName + "." + namespace},
		Spec: kubeovnv1.IPSpec{
			PodName: vmName, Namespace: namespace, PodType: "VirtualMachine",
			MacAddress: MAC(vmName), V4IPAddress: v4, V6IPAddress: v6,
		},
	}
}
