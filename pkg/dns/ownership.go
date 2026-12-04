package dns

import (
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
)

// Ownership is how a vm-<name> object relates to the VM it is named after.
type Ownership int

const (
	Absent  Ownership = iota // vm-<name> does not exist
	Ours                     // ManagedLabel + controller ownerRef kubevirt.io/VirtualMachine with this name and the live UID
	Stale                    // same, but the UID is not the live VM's (or the VM does not exist): wait for the GC
	Foreign                  // any other case: not modified and not deleted
)

// Classify implements the ownership table of docs/design.md §8.1.
// liveUID "" means the VM does not exist.
func Classify(obj *dnsv1alpha1.DNSEndpoint, vmName string, liveUID types.UID) Ownership {
	if obj == nil {
		return Absent
	}
	if !hasManagedLabel(obj) {
		return Foreign
	}
	ref := metav1.GetControllerOfNoCopy(obj)
	if ref == nil || ref.Kind != kubevirtv1.VirtualMachineGroupVersionKind.Kind || ref.Name != vmName {
		return Foreign
	}
	// Any version of the group counts: the apiserver may hand out kubevirt.io/v1alpha3 refs written long ago.
	if gv, err := schema.ParseGroupVersion(ref.APIVersion); err != nil || gv.Group != kubevirtv1.GroupVersion.Group {
		return Foreign
	}
	if liveUID == "" || ref.UID != liveUID {
		return Stale
	}
	return Ours
}

// FQDNsOf returns the canonical, sorted, distinct dnsNames the object publishes, or nil if it does not carry
// ManagedLabel. Canonical means what the ExternalDNS planner compares: trimmed, lowercase, one trailing dot dropped.
func FQDNsOf(obj *dnsv1alpha1.DNSEndpoint) []string {
	if obj == nil || !hasManagedLabel(obj) {
		return nil
	}
	var names []string
	for _, ep := range obj.Spec.Endpoints {
		if ep == nil {
			continue
		}
		if n := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(ep.DNSName)), "."); n != "" {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// hasManagedLabel matches the exact selector ExternalDNS runs with (--label-filter, docs/design.md §11.3).
func hasManagedLabel(obj *dnsv1alpha1.DNSEndpoint) bool {
	return obj.Labels[ManagedLabel] == ManagedValue
}
