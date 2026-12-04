package dns_test

import (
	"net/netip"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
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
