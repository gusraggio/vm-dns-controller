package dns_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
)

func TestClassify(t *testing.T) {
	const uid types.UID = "live-uid"
	otherLabel := map[string]string{dns.ManagedLabel: "someone-else"}
	nonController := metav1.OwnerReference{APIVersion: "kubevirt.io/v1", Kind: "VirtualMachine", Name: "web01", UID: uid}
	notController := nonController
	notController.Controller = ptr.To(false)

	tests := []struct {
		name    string
		obj     *dnsv1alpha1.DNSEndpoint
		liveUID types.UID
		want    dns.Ownership
	}{
		{name: "does not exist", obj: nil, liveUID: uid, want: dns.Absent},
		{name: "does not exist and the VM neither", obj: nil, want: dns.Absent},

		{name: "label, controller ownerRef v1, live UID", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{vmRef("web01", uid)}), liveUID: uid, want: dns.Ours},
		{name: "ownerRef in v1alpha3", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{controllerRef("kubevirt.io/v1alpha3", "VirtualMachine", "web01", uid)}), liveUID: uid, want: dns.Ours},
		{name: "controller ownerRef among others", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{nonController, controllerRef("kubevirt.io/v1", "VirtualMachine", "web01", uid)}), liveUID: uid, want: dns.Ours},

		{name: "UID of an earlier VM", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{vmRef("web01", "old-uid")}), liveUID: uid, want: dns.Stale},
		{name: "the VM does not exist", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{vmRef("web01", uid)}), liveUID: "", want: dns.Stale},
		{name: "the VM does not exist and the ownerRef has no UID either", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{vmRef("web01", "")}), liveUID: "", want: dns.Stale},
		{name: "stale ownerRef in v1alpha3", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{controllerRef("kubevirt.io/v1alpha3", "VirtualMachine", "web01", "old-uid")}), liveUID: uid, want: dns.Stale},

		{name: "label without ownerRef", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), nil), liveUID: uid, want: dns.Foreign},
		{name: "ownerRef without controller field", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{nonController}), liveUID: uid, want: dns.Foreign},
		{name: "ownerRef with controller false", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{notController}), liveUID: uid, want: dns.Foreign},
		{name: "controller of another kind", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{controllerRef("kubevirt.io/v1", "VirtualMachineInstance", "web01", uid)}), liveUID: uid, want: dns.Foreign},
		{name: "controller with another name", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{vmRef("web02", uid)}), liveUID: uid, want: dns.Foreign},
		{name: "controller of another group", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{controllerRef("example.com/v1", "VirtualMachine", "web01", uid)}), liveUID: uid, want: dns.Foreign},
		{name: "controller in the core group", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{controllerRef("v1", "VirtualMachine", "web01", uid)}), liveUID: uid, want: dns.Foreign},
		{name: "unparsable apiVersion", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{controllerRef("kubevirt.io/v1/x", "VirtualMachine", "web01", uid)}), liveUID: uid, want: dns.Foreign},
		{name: "another controller kind with a stale UID is still foreign", obj: dnsEndpoint("prod", "vm-web01", managedLabels(), []metav1.OwnerReference{controllerRef("apps/v1", "Deployment", "web01", "old-uid")}), liveUID: uid, want: dns.Foreign},
		{name: "no label", obj: dnsEndpoint("prod", "vm-web01", nil, []metav1.OwnerReference{vmRef("web01", uid)}), liveUID: uid, want: dns.Foreign},
		{name: "another label value", obj: dnsEndpoint("prod", "vm-web01", otherLabel, []metav1.OwnerReference{vmRef("web01", uid)}), liveUID: uid, want: dns.Foreign},
		{name: "empty label value", obj: dnsEndpoint("prod", "vm-web01", map[string]string{dns.ManagedLabel: ""}, []metav1.OwnerReference{vmRef("web01", uid)}), liveUID: uid, want: dns.Foreign},
		{name: "no label and no ownerRef", obj: dnsEndpoint("prod", "vm-web01", nil, nil), liveUID: uid, want: dns.Foreign},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, dns.Classify(tt.obj, "web01", tt.liveUID))
		})
	}
}

func TestFQDNsOf(t *testing.T) {
	ep := func(name string) *dnsv1alpha1.Endpoint { return endpoint(name, "A", 300, "10.0.0.1") }
	tests := []struct {
		name string
		obj  *dnsv1alpha1.DNSEndpoint
		want []string
	}{
		{name: "nil object", obj: nil},
		{name: "without ManagedLabel", obj: dnsEndpoint("prod", "x", nil, nil, ep("web01.prod.zone"))},
		// ExternalDNS runs with --label-filter on the exact value, so only that value can collide with us.
		{name: "ManagedLabel with another value", obj: dnsEndpoint("prod", "x", map[string]string{dns.ManagedLabel: "other"}, nil, ep("web01.prod.zone"))},
		{name: "ManagedLabel without endpoints", obj: dnsEndpoint("prod", "x", managedLabels(), nil)},
		{name: "plain", obj: dnsEndpoint("prod", "x", managedLabels(), nil, ep("web01.prod.zone")), want: []string{"web01.prod.zone"}},
		{name: "uppercase", obj: dnsEndpoint("prod", "x", managedLabels(), nil, ep("Web01.PROD.Zone")), want: []string{"web01.prod.zone"}},
		{name: "trailing dot", obj: dnsEndpoint("prod", "x", managedLabels(), nil, ep("web01.prod.zone.")), want: []string{"web01.prod.zone"}},
		{name: "surrounding spaces", obj: dnsEndpoint("prod", "x", managedLabels(), nil, ep("  web01.prod.zone \t")), want: []string{"web01.prod.zone"}},
		{name: "spaces and a trailing dot", obj: dnsEndpoint("prod", "x", managedLabels(), nil, ep(" Web01.prod.zone. ")), want: []string{"web01.prod.zone"}},
		// Objects created before the v0.24.0 CRD pattern can hold names the planner maps onto ours.
		{name: "fullwidth letters", obj: dnsEndpoint("prod", "x", managedLabels(), nil, ep("ｗｅｂ01.prod.zone")), want: []string{"web01.prod.zone"}},
		{name: "sharp s, transitional", obj: dnsEndpoint("prod", "x", managedLabels(), nil, ep("straße.prod.zone")), want: []string{"strasse.prod.zone"}},
		// ToASCII reports "--" in positions 3 and 4 as an invalid label; the planner still compares the mapped name.
		{name: "invalid label is kept", obj: dnsEndpoint("prod", "x", managedLabels(), nil, ep("VM--01.prod.zone.")), want: []string{"vm--01.prod.zone"}},
		{name: "only one trailing dot is dropped", obj: dnsEndpoint("prod", "x", managedLabels(), nil, ep("web01.prod.zone..")), want: []string{"web01.prod.zone."}},
		{
			name: "A and AAAA with the same name",
			obj:  dnsEndpoint("prod", "x", managedLabels(), nil, endpoint("web01.prod.zone", "A", 300, "10.0.0.1"), endpoint("web01.prod.zone", "AAAA", 300, "fd00::1")),
			want: []string{"web01.prod.zone"},
		},
		{
			name: "same name written two ways",
			obj:  dnsEndpoint("prod", "x", managedLabels(), nil, ep("web01.prod.zone"), ep("WEB01.prod.zone.")),
			want: []string{"web01.prod.zone"},
		},
		{
			name: "several names are sorted",
			obj:  dnsEndpoint("prod", "x", managedLabels(), nil, ep("b.prod.zone"), ep("a.prod.zone")),
			want: []string{"a.prod.zone", "b.prod.zone"},
		},
		{name: "nil endpoint is skipped", obj: dnsEndpoint("prod", "x", managedLabels(), nil, nil, ep("a.prod.zone")), want: []string{"a.prod.zone"}},
		{name: "empty names claim nothing", obj: dnsEndpoint("prod", "x", managedLabels(), nil, ep(""), ep("  "), ep(".")), want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, dns.FQDNsOf(tt.obj))
		})
	}
}
