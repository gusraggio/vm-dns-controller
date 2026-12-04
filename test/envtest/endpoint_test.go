package envtest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	"github.com/gusraggio/vm-dns-controller/test/envtest/testenv"
)

// Every object dns.Decide produces must pass the validation of the real v0.24.0 CRD.
func TestEveryShapeWeProduceIsAccepted(t *testing.T) {
	cs := clients(t)
	label63, label58 := strings.Repeat("a", 63), strings.Repeat("a", 58)
	zone125 := strings.Repeat("z", 62) + "." + strings.Repeat("z", 62)

	for _, tc := range []struct {
		name         string
		namespace    string
		vm           string
		zone         string
		v4, v6       string
		wantTypes    []string
		wantFQDNSize int
	}{
		{name: "A", vm: "a", zone: "vms.example.com", v4: "10.0.0.1", wantTypes: []string{"A"}},
		{name: "AAAA", vm: "a", zone: "vms.example.com", v6: "fd00::1", wantTypes: []string{"AAAA"}},
		{name: "A and AAAA", vm: "a", zone: "vms.example.com", v4: "10.0.0.1", v6: "fd00::1", wantTypes: []string{"A", "AAAA"}},
		{name: "58-character VM name", vm: label58, zone: "vms.example.com", v4: "10.0.0.1", wantTypes: []string{"A"}},
		{name: "248-character FQDN", namespace: label63, vm: label58, zone: zone125, v4: "10.0.0.1", v6: "fd00::1", wantTypes: []string{"A", "AAAA"}, wantFQDNSize: 248},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := newNamespace(t, tc.namespace)
			vm := testenv.VM(ns, tc.vm)
			vm.UID = types.UID("00000000-0000-0000-0000-000000000001")
			in := dns.Inputs{VM: vm, Now: time.Now(), OVNIPs: []*kubeovnv1.IP{testenv.KubeOVNIP(ns, tc.vm, tc.v4, tc.v6)}}

			res := dns.Decide(dns.Config{Zone: tc.zone, TTL: 300}, in)
			require.Equal(t, dns.Create, res.Action, res.Detail)
			if tc.wantFQDNSize > 0 {
				require.Len(t, res.Desired.Spec.Endpoints[0].DNSName, tc.wantFQDNSize)
			}

			got, err := cs.ExternaldnsV1alpha1().DNSEndpoints(ns).Create(context.Background(), res.Desired, metav1.CreateOptions{})
			require.NoError(t, err)

			var gotTypes []string
			for _, ep := range got.Spec.Endpoints {
				gotTypes = append(gotTypes, ep.RecordType)
			}
			assert.Equal(t, tc.wantTypes, gotTypes)
			assert.Equal(t, res.Desired.Spec, got.Spec, "the CRD must not default or prune anything we write")
		})
	}
}

// The CRD's own limit is 253 characters, above the 248 of pkg/dns: one more character is rejected.
func TestTheCRDRejectsAnFQDNOfTwoHundredFiftyFourCharacters(t *testing.T) {
	cs := clients(t)
	ns := newNamespace(t, "")
	name := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 62)
	require.Len(t, name, 254)

	ep := &dnsv1alpha1.DNSEndpoint{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "too-long"},
		Spec: dnsv1alpha1.DNSEndpointSpec{Endpoints: []*dnsv1alpha1.Endpoint{
			{DNSName: name, RecordType: "A", Targets: []string{"10.0.0.1"}},
		}},
	}
	_, err := cs.ExternaldnsV1alpha1().DNSEndpoints(ns).Create(context.Background(), ep, metav1.CreateOptions{})
	require.Error(t, err)
	assert.True(t, apierrors.IsInvalid(err), "%v", err)
}
