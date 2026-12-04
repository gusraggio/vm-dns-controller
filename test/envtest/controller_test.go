package envtest

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	"github.com/gusraggio/vm-dns-controller/test/envtest/testenv"
)

// metricValue reads one series of the controller's registry, or fails when it is absent.
func metricValue(t *testing.T, ctl *testenv.Controller, series string) float64 {
	t.Helper()
	raw, ok := testenv.Series(ctl.Metrics(t), series)
	require.True(t, ok, "series %s is not exposed", series)
	v, err := strconv.ParseFloat(raw, 64)
	require.NoError(t, err)
	return v
}

func touchVMs(t *testing.T, f *fleet, names ...string) {
	t.Helper()
	for _, name := range names {
		patch := fmt.Sprintf(`{"metadata":{"annotations":{"test/touched":"%d"}}}`, time.Now().UnixNano())
		_, err := f.cs.KubevirtV1().VirtualMachines(f.ns).Patch(context.Background(), name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
		require.NoError(t, err)
	}
}

// With every IP source, a foreign object and an opted-out VM in play, a converged controller writes nothing,
// even when each VM is reconciled again. A CRD default the controller does not write would make it Update on
// every pass, and each Update triggers the next.
func TestSteadyStateWritesNothing(t *testing.T) {
	f := newFleet(t)
	ctl := shared.StartController(t, controllerOptions(), nil)

	for i := range 10 {
		f.addStatic(t, fmt.Sprintf("static%d", i), fmt.Sprintf("10.1.0.%d", i+1))
	}
	f.addVMI(t, "vmi", "10.2.0.1")
	f.addNetCfg(t, "dhcp", "10.3.0.1")
	f.addKubeOVN(t, "ovn", "10.4.0.1", "fd00:4::1")

	// A VM that did not opt in, and one whose vm-<name> belongs to somebody else.
	optedOut := testenv.WithStaticIP(testenv.VM(f.ns, "optout"), "10.5.0.1")
	optedOut.Labels = nil
	f.createVM(t, optedOut)
	foreign, err := f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns).Create(context.Background(), &dnsv1alpha1.DNSEndpoint{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "vm-foreign"},
		Spec: dnsv1alpha1.DNSEndpointSpec{Endpoints: []*dnsv1alpha1.Endpoint{
			{DNSName: "foreign.example.net", RecordType: "A", Targets: []string{"192.0.2.1"}},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	f.createVM(t, testenv.WithStaticIP(testenv.VM(f.ns, "foreign"), "10.6.0.1"))

	f.waitConverged(t)
	require.Eventually(t, func() bool {
		return metricValue(t, ctl, `vmdns_vms{state="published"}`) == float64(len(f.want)) &&
			metricValue(t, ctl, `vmdns_vms{state="not_owned"}`) == 1
	}, waitFor, tick)

	before := f.endpoints(t)
	writes := len(ctl.Requests.Writes("dnsendpoints"))
	require.Equal(t, len(f.want), writes, "one create per VM and nothing else: %v", ctl.Requests.Writes("dnsendpoints"))
	require.Equal(t, float64(writes), metricValue(t, ctl, `vmdns_writes_total{verb="create"}`))

	touchVMs(t, f, "static0", "static5", "vmi", "dhcp", "ovn", "optout", "foreign")
	require.Never(t, func() bool { return len(ctl.Requests.Writes("dnsendpoints")) != writes }, 3*time.Second, tick,
		"the controller wrote to a converged object: %v", ctl.Requests.Writes("dnsendpoints"))

	assert.Equal(t, before, f.endpoints(t), "no object was replaced")
	assert.Equal(t, float64(writes), metricValue(t, ctl, `vmdns_writes_total{verb="create"}`))
	assert.Zero(t, metricValue(t, ctl, `vmdns_writes_total{verb="update"}`))
	assert.Zero(t, metricValue(t, ctl, `vmdns_writes_total{verb="delete"}`))
	assert.Zero(t, metricValue(t, ctl, `vmdns_reconcile_errors_total`))

	after, err := f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns).Get(context.Background(), "vm-foreign", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, foreign.ResourceVersion, after.ResourceVersion, "the foreign object is untouched")
}

// The controller writes from a cache that can lag. When another writer changes the object first, the
// apiserver answers 409 and the controller must retry from the new state until the record is right, without
// counting the conflict as an error.
func TestConcurrentUpdateGets409AndConverges(t *testing.T) {
	f := newFleet(t)
	var once sync.Once
	ctl := shared.StartController(t, controllerOptions(), func(req *http.Request) {
		if req.Method != http.MethodPut || !strings.HasSuffix(req.URL.Path, "/dnsendpoints/vm-web") {
			return
		}
		once.Do(func() {
			_, err := f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns).Patch(context.Background(), "vm-web", types.MergePatchType,
				[]byte(`{"metadata":{"labels":{"other-writer":"true"}}}`), metav1.PatchOptions{})
			assert.NoError(t, err)
		})
	})

	f.addStatic(t, "web", "10.0.0.1")
	f.waitConverged(t)

	f.want["web"] = addrs{v4: "10.0.0.2"}
	_, err := f.cs.KubevirtV1().VirtualMachines(f.ns).Patch(context.Background(), "web", types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"static-ip.harvesterhci.io/nic1":"10.0.0.2"}}}`), metav1.PatchOptions{})
	require.NoError(t, err)
	f.waitConverged(t)

	var puts []int
	for _, w := range ctl.Requests.Writes("dnsendpoints") {
		if w.Method == http.MethodPut {
			puts = append(puts, w.Status)
		}
	}
	assert.Equal(t, []int{http.StatusConflict, http.StatusOK}, puts, "the first Update lost the race, the retry won")

	got, err := f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns).Get(context.Background(), "vm-web", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "true", got.Labels["other-writer"], "the retry kept what the other writer added")
	assert.Zero(t, metricValue(t, ctl, `vmdns_reconcile_errors_total`), "a 409 is optimistic concurrency, not an error")
	assert.Equal(t, 1.0, metricValue(t, ctl, `vmdns_vms{state="published"}`))
}

// The watch on DNSEndpoints requeues the VM whenever its record changes behind its back: a deleted vm-<name> comes
// back, a hand edit is reverted, and a VM whose name another object took is published as soon as that object
// goes, not at the next ConflictRecheck, 5 minutes later.
func TestDNSEndpointChangesRequeueTheVM(t *testing.T) {
	f := newFleet(t)
	ctl := shared.StartController(t, controllerOptions(), nil)
	eps := f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns)
	ctx := context.Background()
	f.addStatic(t, "web", "10.0.0.1")
	f.waitConverged(t)

	deleted := f.endpoints(t)["vm-web"]
	require.NoError(t, eps.Delete(ctx, "vm-web", metav1.DeleteOptions{}))
	f.waitConverged(t)
	assert.NotEqual(t, deleted, f.endpoints(t)["vm-web"], "vm-web was created again")

	_, err := eps.Patch(ctx, "vm-web", types.JSONPatchType,
		[]byte(`[{"op":"replace","path":"/spec/endpoints/0/targets","value":["192.0.2.9"]}]`), metav1.PatchOptions{})
	require.NoError(t, err)
	f.waitConverged(t)

	_, err = eps.Create(ctx, &dnsv1alpha1.DNSEndpoint{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "squatter", Labels: map[string]string{dns.ManagedLabel: dns.ManagedValue}},
		Spec: dnsv1alpha1.DNSEndpointSpec{Endpoints: []*dnsv1alpha1.Endpoint{
			{DNSName: "db." + f.ns + "." + zone, RecordType: "A", Targets: []string{"192.0.2.1"}},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	f.createVM(t, testenv.WithStaticIP(testenv.VM(f.ns, "db"), "10.0.0.2"))
	require.Eventually(t, func() bool { return metricValue(t, ctl, `vmdns_vms{state="name_conflict"}`) == 1 }, waitFor, tick)
	require.NoError(t, eps.Delete(ctx, "squatter", metav1.DeleteOptions{}))
	f.want["db"] = addrs{v4: "10.0.0.2"}
	f.waitConverged(t)
}
