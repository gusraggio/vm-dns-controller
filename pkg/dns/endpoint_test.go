package dns_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
)

func TestEndpoints(t *testing.T) {
	const fqdn = "web01.prod.vms.example.com"
	tests := []struct {
		name string
		ttl  int64
		v4   []string
		v6   []string
		want []*dnsv1alpha1.Endpoint
	}{
		{name: "no addresses", ttl: 300, want: nil},
		{name: "only A", ttl: 300, v4: []string{"10.0.0.2"}, want: []*dnsv1alpha1.Endpoint{endpoint(fqdn, "A", 300, "10.0.0.2")}},
		{name: "only AAAA", ttl: 300, v6: []string{"fd00::1"}, want: []*dnsv1alpha1.Endpoint{endpoint(fqdn, "AAAA", 300, "fd00::1")}},
		{
			name: "A first, then AAAA",
			ttl:  300, v4: []string{"10.0.0.2"}, v6: []string{"fd00::1"},
			want: []*dnsv1alpha1.Endpoint{endpoint(fqdn, "A", 300, "10.0.0.2"), endpoint(fqdn, "AAAA", 300, "fd00::1")},
		},
		{
			name: "targets are sorted numerically",
			ttl:  300, v4: []string{"10.30.0.7", "10.9.0.1", "10.20.0.15"}, v6: []string{"fd00:20::15", "fd00:2::1"},
			want: []*dnsv1alpha1.Endpoint{
				endpoint(fqdn, "A", 300, "10.9.0.1", "10.20.0.15", "10.30.0.7"),
				endpoint(fqdn, "AAAA", 300, "fd00:2::1", "fd00:20::15"),
			},
		},
		{
			name: "duplicates are dropped",
			ttl:  60, v4: []string{"10.0.0.2", "10.0.0.2"}, v6: []string{"fd00::1", "fd00::1"},
			want: []*dnsv1alpha1.Endpoint{endpoint(fqdn, "A", 60, "10.0.0.2"), endpoint(fqdn, "AAAA", 60, "fd00::1")},
		},
		{name: "the TTL is the configured one", ttl: 86400, v4: []string{"10.0.0.2"}, want: []*dnsv1alpha1.Endpoint{endpoint(fqdn, "A", 86400, "10.0.0.2")}},
		{name: "IPv6 is written compressed", ttl: 300, v6: []string{"2001:0db8:0000:0000:0000:0000:0000:0001"}, want: []*dnsv1alpha1.Endpoint{endpoint(fqdn, "AAAA", 300, "2001:db8::1")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, dns.Endpoints(fqdn, tt.ttl, addrs(tt.v4...), addrs(tt.v6...)))
		})
	}
}

func TestEndpointsDoesNotReorderItsInput(t *testing.T) {
	v4 := addrs("10.0.0.9", "10.0.0.1")
	dns.Endpoints("a.b.zone", 300, v4, nil)
	assert.Equal(t, addrs("10.0.0.9", "10.0.0.1"), v4)
}

// Same input, same bytes: no annotation, timestamp or counter ever reaches the spec.
func TestEndpointsGoldenJSON(t *testing.T) {
	eps := dns.Endpoints("web01.prod.vms.dc1.example.com", 300,
		addrs("10.30.0.7", "10.20.0.15", "10.20.0.15"), addrs("fd00:20::15"))
	got, err := json.Marshal(eps)
	require.NoError(t, err)
	const want = `[` +
		`{"dnsName":"web01.prod.vms.dc1.example.com","targets":["10.20.0.15","10.30.0.7"],"recordType":"A","recordTTL":300},` +
		`{"dnsName":"web01.prod.vms.dc1.example.com","targets":["fd00:20::15"],"recordType":"AAAA","recordTTL":300}]`
	assert.Equal(t, want, string(got))
}
