package vm

import (
	"slices"

	"github.com/rancher/wrangler/v3/pkg/relatedresource"
	"k8s.io/apimachinery/pkg/runtime"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
)

const podTypeVirtualMachine = "VirtualMachine"

// The resolvers run with obj == nil when the key left the cache, so each one works from (namespace, name) first.

// resolveByName serves the VMI and the vmnetcfg: both carry the VM's name.
func (h *Handler) resolveByName(namespace, name string, _ runtime.Object) ([]relatedresource.Key, error) {
	return []relatedresource.Key{relatedresource.NewKey(namespace, name)}, nil
}

// resolveIP serves ips.kubeovn.io. An IP is cluster-scoped and its name is never parsed, so with obj == nil
// there is nothing to resolve.
func (h *Handler) resolveIP(_, _ string, obj runtime.Object) ([]relatedresource.Key, error) {
	ip, ok := obj.(*kubeovnv1.IP)
	if !ok || ip == nil {
		return nil, nil
	}
	ids, _ := ipByVM(ip)
	var keys []relatedresource.Key
	for _, id := range ids {
		keys = append(keys, relatedresource.FromString(id))
	}
	return keys, nil
}

// resolveEndpoint serves DNSEndpoints: the VM that owns vm-<name>, and, for an object with our label, the VM
// whose name it publishes, so a foreign claim that appears or goes away requeues its victim.
func (h *Handler) resolveEndpoint(namespace, name string, obj runtime.Object) ([]relatedresource.Key, error) {
	var keys []relatedresource.Key
	if vmName, ok := dns.VMNameForObject(name); ok {
		keys = append(keys, relatedresource.NewKey(namespace, vmName))
	}
	ep, ok := obj.(*dnsv1alpha1.DNSEndpoint)
	if !ok || ep == nil {
		return keys, nil
	}
	for _, fqdn := range dns.FQDNsOf(ep) {
		if ns, vmName, ok := dns.VMKeyForFQDN(h.cfg.Zone, fqdn); ok {
			if key := relatedresource.NewKey(ns, vmName); !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	return keys, nil
}

// ipByVM indexes an IP by the VM it belongs to. metadata.name is never parsed.
func ipByVM(ip *kubeovnv1.IP) ([]string, error) {
	if ip.Spec.PodType != podTypeVirtualMachine || ip.Spec.Namespace == "" || ip.Spec.PodName == "" {
		return nil, nil
	}
	return []string{ip.Spec.Namespace + "/" + ip.Spec.PodName}, nil
}

func endpointByFQDN(ep *dnsv1alpha1.DNSEndpoint) ([]string, error) {
	return dns.FQDNsOf(ep), nil
}
