package vm

import (
	"testing"

	"github.com/rancher/wrangler/v3/pkg/relatedresource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	networkv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/network.harvesterhci.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
)

func keys(pairs ...string) []relatedresource.Key {
	var out []relatedresource.Key
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, relatedresource.NewKey(pairs[i], pairs[i+1]))
	}
	return out
}

func managed(namespace, name string, fqdns ...string) *dnsv1alpha1.DNSEndpoint {
	ep := &dnsv1alpha1.DNSEndpoint{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{dns.ManagedLabel: dns.ManagedValue}}}
	for _, f := range fqdns {
		ep.Spec.Endpoints = append(ep.Spec.Endpoints, &dnsv1alpha1.Endpoint{DNSName: f, RecordType: "A"})
	}
	return ep
}

func TestResolveByName(t *testing.T) {
	h := &Handler{cfg: dns.Config{Zone: "vms.example.com"}}
	for name, obj := range map[string]runtime.Object{
		"VMI":                 &kubevirtv1.VirtualMachineInstance{},
		"vmnetcfg":            &networkv1alpha1.VirtualMachineNetworkConfig{},
		"obj == nil (VMI)":    nil,
		"obj == nil (netcfg)": runtime.Object(nil),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := h.resolveByName("prod", "web01", obj)

			require.NoError(t, err)
			assert.Equal(t, keys("prod", "web01"), got)
		})
	}
}

func TestResolveIP(t *testing.T) {
	h := &Handler{cfg: dns.Config{Zone: "vms.example.com"}}
	ip := func(podType, namespace, podName string) *kubeovnv1.IP {
		return &kubeovnv1.IP{
			ObjectMeta: metav1.ObjectMeta{Name: "something-we-never-parse.prod"},
			Spec:       kubeovnv1.IPSpec{PodType: podType, Namespace: namespace, PodName: podName},
		}
	}
	tests := []struct {
		name string
		obj  runtime.Object
		want []relatedresource.Key
	}{
		{"a VM IP", ip("VirtualMachine", "prod", "web01"), keys("prod", "web01")},
		{"a pod IP", ip("", "prod", "virt-launcher-web01-abcde"), nil},
		{"a VM IP without a namespace", ip("VirtualMachine", "", "web01"), nil},
		{"a VM IP without a pod name", ip("VirtualMachine", "prod", ""), nil},
		{"obj == nil: the IP is cluster-scoped and its name is not parsed", nil, nil},
		{"a typed nil", (*kubeovnv1.IP)(nil), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := h.resolveIP("", "something-we-never-parse.prod", tt.obj)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveEndpoint(t *testing.T) {
	h := &Handler{cfg: dns.Config{Zone: "vms.example.com"}}
	tests := []struct {
		name      string
		namespace string
		objName   string
		obj       runtime.Object
		want      []relatedresource.Key
	}{
		{"our object", "prod", "vm-web01", managed("prod", "vm-web01", "web01.prod.vms.example.com"), keys("prod", "web01")},
		{"an object with the prefix and no label", "prod", "vm-web01", &dnsv1alpha1.DNSEndpoint{}, keys("prod", "web01")},
		{"obj == nil with the prefix", "prod", "vm-web01", nil, keys("prod", "web01")},
		{"obj == nil without the prefix", "prod", "copy", nil, nil},
		{"obj == nil with only the prefix", "prod", "vm-", nil, nil},
		{"a labeled copy requeues the victim", "other", "copy", managed("other", "copy", "web01.prod.vms.example.com"), keys("prod", "web01")},
		{"a labeled copy with the prefix requeues both", "other", "vm-web01", managed("other", "vm-web01", "web01.prod.vms.example.com"), keys("other", "web01", "prod", "web01")},
		{"the victim through a canonical form", "other", "copy", managed("other", "copy", "WEB01.prod.vms.example.com."), keys("prod", "web01")},
		{"a name outside the zone", "other", "copy", managed("other", "copy", "web01.prod.elsewhere.example.com"), nil},
		{"an unlabeled copy is ignored", "other", "copy", &dnsv1alpha1.DNSEndpoint{Spec: managed("other", "copy", "web01.prod.vms.example.com").Spec}, nil},
		{"a typed nil", "prod", "vm-web01", (*dnsv1alpha1.DNSEndpoint)(nil), keys("prod", "web01")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := h.resolveEndpoint(tt.namespace, tt.objName, tt.obj)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIndexFunctions(t *testing.T) {
	t.Run("ipByVM", func(t *testing.T) {
		got, err := ipByVM(&kubeovnv1.IP{Spec: kubeovnv1.IPSpec{PodType: "VirtualMachine", Namespace: "prod", PodName: "web01"}})
		require.NoError(t, err)
		assert.Equal(t, []string{"prod/web01"}, got)

		got, err = ipByVM(&kubeovnv1.IP{Spec: kubeovnv1.IPSpec{PodType: "", Namespace: "prod", PodName: "web01"}})
		require.NoError(t, err)
		assert.Empty(t, got)
	})
	t.Run("endpointByFQDN", func(t *testing.T) {
		got, err := endpointByFQDN(managed("prod", "vm-web01", "Web01.prod.vms.example.com.", "web01.prod.vms.example.com"))
		require.NoError(t, err)
		assert.Equal(t, []string{"web01.prod.vms.example.com"}, got)

		got, err = endpointByFQDN(&dnsv1alpha1.DNSEndpoint{Spec: managed("prod", "x", "web01.prod.vms.example.com").Spec})
		require.NoError(t, err)
		assert.Empty(t, got, "an object without our label is not indexed")
	})
}
