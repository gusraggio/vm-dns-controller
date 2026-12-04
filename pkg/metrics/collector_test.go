package metrics_test

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	"github.com/gusraggio/vm-dns-controller/pkg/generated/clientset/versioned/fake"
	"github.com/gusraggio/vm-dns-controller/pkg/metrics"
	"github.com/gusraggio/vm-dns-controller/pkg/util/fakeclient"
)

func vmRef(name string, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: "kubevirt.io/v1", Kind: "VirtualMachine", Name: name, UID: uid, Controller: ptr.To(true)}
}

func ep(namespace, name string, label bool, refs []metav1.OwnerReference, recordTypes ...string) *dnsv1alpha1.DNSEndpoint {
	obj := &dnsv1alpha1.DNSEndpoint{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, OwnerReferences: refs}}
	if label {
		obj.Labels = map[string]string{dns.ManagedLabel: dns.ManagedValue}
	}
	for _, rt := range recordTypes {
		obj.Spec.Endpoints = append(obj.Spec.Endpoints, &dnsv1alpha1.Endpoint{DNSName: "x.prod.zone", RecordType: rt})
	}
	return obj
}

func vmObj(namespace, name string, uid types.UID) *kubevirtv1.VirtualMachine {
	return &kubevirtv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: uid}}
}

func TestEndpointCollector(t *testing.T) {
	cs := fake.NewSimpleClientset(
		vmObj("prod", "ours", "uid-ours"),
		vmObj("prod", "stale", "uid-new"),
		vmObj("prod", "other-kind", "uid-ok"),
		// managed: two objects, one with A and AAAA, one with A only
		ep("prod", "vm-ours", true, []metav1.OwnerReference{vmRef("ours", "uid-ours")}, "A", "AAAA"),
		ep("prod", "vm-stale", true, []metav1.OwnerReference{vmRef("stale", "uid-old")}, "A"),
		// the VM is gone: stale, never managed
		ep("prod", "vm-gone", true, []metav1.OwnerReference{vmRef("gone", "uid-gone")}, "A", "AAAA"),
		// orphaned: our label, no ownerReference at all
		ep("prod", "vm-orphan", true, nil, "A"),
		// foreign: ownerRef of another kind
		ep("prod", "vm-other-kind", true, []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "other-kind", UID: "uid-ok", Controller: ptr.To(true)}}, "A"),
		// no vm- prefix: never looked up in the VM cache
		ep("prod", "handmade", true, nil, "A"),
		ep("prod", "handmade-owned", true, []metav1.OwnerReference{vmRef("handmade-owned", "uid-x")}, "A"),
		// without the label: does not count
		ep("prod", "vm-nolabel", false, nil, "A"),
	)
	reg := prometheus.NewRegistry()
	reg.MustRegister(metrics.NewEndpointCollector(fakeclient.DNSEndpointCache(cs), fakeclient.VirtualMachineCache(cs)))

	for state, want := range map[string]float64{"managed": 1, "stale": 2, "orphaned": 2, "foreign": 2} {
		v, ok := value(t, reg, "vmdns_dnsendpoints", map[string]string{"state": state})
		require.True(t, ok, state)
		assert.Equal(t, want, v, state)
	}
	// vmdns_records counts the managed objects only: vm-ours has one A and one AAAA.
	v, _ := value(t, reg, "vmdns_records", map[string]string{"type": "A"})
	assert.Equal(t, 1.0, v)
	v, _ = value(t, reg, "vmdns_records", map[string]string{"type": "AAAA"})
	assert.Equal(t, 1.0, v)
}

func TestEndpointCollector_EmptyCacheExportsZeros(t *testing.T) {
	cs := fake.NewSimpleClientset()
	reg := prometheus.NewRegistry()
	reg.MustRegister(metrics.NewEndpointCollector(fakeclient.DNSEndpointCache(cs), fakeclient.VirtualMachineCache(cs)))

	for _, state := range []string{"managed", "stale", "orphaned", "foreign"} {
		v, ok := value(t, reg, "vmdns_dnsendpoints", map[string]string{"state": state})
		assert.True(t, ok, state)
		assert.Zero(t, v, state)
	}
}
