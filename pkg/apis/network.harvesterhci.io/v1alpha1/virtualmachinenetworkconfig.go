package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// VirtualMachineNetworkConfig mirrors the fields of the vm-dhcp-controller type
// of the same name that this controller reads. It is never written back.
type VirtualMachineNetworkConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Status VirtualMachineNetworkConfigStatus `json:"status,omitempty"`
}

type VirtualMachineNetworkConfigStatus struct {
	NetworkConfigs []NetworkConfigStatus `json:"networkConfigs,omitempty"`
}

type NetworkConfigStatus struct {
	AllocatedIPAddress string `json:"allocatedIPAddress,omitempty"`
	MACAddress         string `json:"macAddress,omitempty"`
	// NetworkName is the Multus network of the NIC, copied from the VM spec.
	NetworkName string `json:"networkName,omitempty"`
	// State is one of Allocated, Pending or Stale.
	State string `json:"state,omitempty"`
}
