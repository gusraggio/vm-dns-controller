package dns

import (
	"net/netip"
	"slices"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
)

// Endpoints builds the spec of the DNSEndpoint: one A endpoint, then one AAAA endpoint, each with sorted,
// distinct targets and an explicit TTL. It returns nil when there is no address.
func Endpoints(fqdn string, ttl int64, v4, v6 []netip.Addr) []*dnsv1alpha1.Endpoint {
	var eps []*dnsv1alpha1.Endpoint
	for _, rr := range []struct {
		recordType string
		addrs      []netip.Addr
	}{
		{dnsv1alpha1.RecordTypeA, v4},
		{dnsv1alpha1.RecordTypeAAAA, v6},
	} {
		if len(rr.addrs) == 0 {
			continue
		}
		eps = append(eps, &dnsv1alpha1.Endpoint{
			DNSName:    fqdn,
			RecordType: rr.recordType,
			RecordTTL:  dnsv1alpha1.TTL(ttl),
			Targets:    targets(rr.addrs),
		})
	}
	return eps
}

func targets(addrs []netip.Addr) dnsv1alpha1.Targets {
	sorted := slices.SortedFunc(slices.Values(addrs), netip.Addr.Compare)
	sorted = slices.Compact(sorted)
	out := make(dnsv1alpha1.Targets, len(sorted))
	for i, a := range sorted {
		out[i] = a.String()
	}
	return out
}
