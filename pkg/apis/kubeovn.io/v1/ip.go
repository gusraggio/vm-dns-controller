package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +genclient:noStatus
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// IP mirrors the fields of the Kube-OVN type of the same name that this
// controller reads. It is never written back.
type IP struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec IPSpec `json:"spec"`
}

type IPSpec struct {
	PodName     string `json:"podName"`
	Namespace   string `json:"namespace"`
	PodType     string `json:"podType"`
	MacAddress  string `json:"macAddress"`
	V4IPAddress string `json:"v4IpAddress"`
	V6IPAddress string `json:"v6IpAddress"`
}
