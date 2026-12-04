package vm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	networkv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/network.harvesterhci.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	"github.com/gusraggio/vm-dns-controller/pkg/generated/clientset/versioned/fake"
	ctldnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/metrics"
	"github.com/gusraggio/vm-dns-controller/pkg/util/fakeclient"
	"github.com/gusraggio/vm-dns-controller/pkg/util/fakecontroller"
)

const (
	testNS   = "prod"
	testName = "web01"
	testKey  = testNS + "/" + testName
	testUID  = types.UID("uid-web01")
	testMAC  = "aa:bb:cc:dd:ee:01"
	testFQDN = "web01.prod.vms.example.com"

	grace   = 5 * time.Minute
	recheck = 7 * time.Minute // distinct from grace, so a pass cannot succeed with the wrong delay
)

var testNow = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func testVM() *kubevirtv1.VirtualMachine {
	vm := &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: testName, Namespace: testNS, UID: testUID, Labels: map[string]string{dns.OptInLabel: "true"}},
		Spec:       kubevirtv1.VirtualMachineSpec{Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{}},
	}
	spec := &vm.Spec.Template.Spec
	spec.Networks = []kubevirtv1.Network{{
		Name:          "net1",
		NetworkSource: kubevirtv1.NetworkSource{Multus: &kubevirtv1.MultusNetwork{NetworkName: "default/net1"}},
	}}
	spec.Domain.Devices.Interfaces = []kubevirtv1.Interface{{Name: "net1", MacAddress: testMAC}}
	return vm
}

// testVMI runs with an agent-reported address, so the VM publishes it.
func testVMI(ip string) *kubevirtv1.VirtualMachineInstance {
	return &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Name: testName, Namespace: testNS},
		Status: kubevirtv1.VirtualMachineInstanceStatus{
			Phase:      kubevirtv1.Running,
			Interfaces: []kubevirtv1.VirtualMachineInstanceNetworkInterface{{Name: "net1", IPs: []string{ip}}},
		},
	}
}

func vmRef(uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: "kubevirt.io/v1", Kind: "VirtualMachine", Name: testName, UID: uid, Controller: ptr.To(true)}
}

func endpoints(fqdn string, ips ...string) []*dnsv1alpha1.Endpoint {
	return []*dnsv1alpha1.Endpoint{{DNSName: fqdn, RecordType: "A", RecordTTL: 300, Targets: ips}}
}

// ours is the object this controller would have written, with the identity the apiserver adds.
func ours(ips ...string) *dnsv1alpha1.DNSEndpoint {
	return &dnsv1alpha1.DNSEndpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name: "vm-" + testName, Namespace: testNS, UID: "uid-ep", ResourceVersion: "7",
			Labels:          map[string]string{dns.ManagedLabel: dns.ManagedValue},
			OwnerReferences: []metav1.OwnerReference{vmRef(testUID)},
		},
		Spec: dnsv1alpha1.DNSEndpointSpec{Endpoints: endpoints(testFQDN, ips...)},
	}
}

// copyOf is a labeled DNSEndpoint of someone else that publishes our name.
func copyOf() *dnsv1alpha1.DNSEndpoint {
	return &dnsv1alpha1.DNSEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: "copy", Namespace: "other", UID: "uid-copy", Labels: map[string]string{dns.ManagedLabel: dns.ManagedValue}},
		Spec:       dnsv1alpha1.DNSEndpointSpec{Endpoints: endpoints(testFQDN, "10.9.9.9")},
	}
}

type harness struct {
	t    *testing.T
	cs   *fake.Clientset
	h    *Handler
	rec  *record.FakeRecorder
	vmc  *fakecontroller.VirtualMachineController
	reg  *prometheus.Registry
	mets *metrics.Metrics
}

func newHarness(t *testing.T, objs ...runtime.Object) *harness {
	t.Helper()
	cs := fake.NewSimpleClientset(objs...)
	reg := prometheus.NewRegistry()
	mets := metrics.New(reg)
	rec := record.NewFakeRecorder(100)
	vmc := &fakecontroller.VirtualMachineController{}
	h := &Handler{
		cfg:       dns.Config{Zone: "vms.example.com", TTL: 300, AgentGrace: grace, ConflictRecheck: recheck},
		vms:       vmc,
		vmis:      fakeclient.VirtualMachineInstanceCache(cs),
		netcfgs:   fakeclient.VirtualMachineNetworkConfigCache(cs),
		ovnIPs:    fakeclient.NewIPCache(cs),
		endpoints: fakeclient.NewDNSEndpointClient(cs),
		epCache:   fakeclient.DNSEndpointCache(cs),
		recorder:  rec,
		metrics:   mets,
		now:       func() time.Time { return testNow },
	}
	h.epCache.AddIndexer(indexEndpointByFQDN, endpointByFQDN)
	h.ovnIPs.AddIndexer(indexIPByVM, ipByVM)
	return &harness{t: t, cs: cs, h: h, rec: rec, vmc: vmc, reg: reg, mets: mets}
}

func (x *harness) reconcile(vm *kubevirtv1.VirtualMachine) error {
	x.t.Helper()
	_, err := x.h.OnChange(vm.Namespace+"/"+vm.Name, vm)
	return err
}

func (x *harness) endpoint() *dnsv1alpha1.DNSEndpoint {
	x.t.Helper()
	ep, err := x.h.epCache.Get(testNS, "vm-"+testName)
	require.NoError(x.t, err)
	return ep
}

// writes are the create, update and delete calls the handler made on DNSEndpoints.
func (x *harness) writes() []clienttesting.Action {
	var out []clienttesting.Action
	for _, a := range x.cs.Actions() {
		if a.GetResource().Resource == "dnsendpoints" && (a.Matches("create", "dnsendpoints") || a.Matches("update", "dnsendpoints") || a.Matches("delete", "dnsendpoints")) {
			out = append(out, a)
		}
	}
	return out
}

func (x *harness) events() []string {
	var out []string
	for {
		select {
		case e := <-x.rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func (x *harness) metric(name string, labels map[string]string) float64 {
	x.t.Helper()
	mfs, err := x.reg.Gather()
	require.NoError(x.t, err)
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	metric:
		for _, m := range mf.GetMetric() {
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			for k, v := range labels {
				if got[k] != v {
					continue metric
				}
			}
			if m.GetGauge() != nil {
				return m.GetGauge().GetValue()
			}
			return m.GetCounter().GetValue()
		}
	}
	x.t.Fatalf("series %s%v not found", name, labels)
	return 0
}

func (x *harness) vms(state dns.State) float64 {
	return x.metric("vmdns_vms", map[string]string{"state": string(state)})
}

func (x *harness) errorsTotal() float64 { return x.metric("vmdns_reconcile_errors_total", nil) }

func (x *harness) failOn(verb string, err error) {
	x.cs.PrependReactor(verb, "dnsendpoints", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, err
	})
}

var dnsEndpointGR = schema.GroupResource{Group: "externaldns.k8s.io", Resource: "dnsendpoints"}

func TestOnChange_CreateWritesLabelAndOwnerRefInOneCall(t *testing.T) {
	x := newHarness(t, testVMI("10.0.2.1"))
	vm := testVM()

	require.NoError(t, x.reconcile(vm))

	writes := x.writes()
	require.Len(t, writes, 1)
	create, ok := writes[0].(clienttesting.CreateAction)
	require.True(t, ok)
	got := create.GetObject().(*dnsv1alpha1.DNSEndpoint)
	assert.Equal(t, map[string]string{dns.ManagedLabel: dns.ManagedValue}, got.Labels)
	assert.Equal(t, []metav1.OwnerReference{vmRef(testUID)}, got.OwnerReferences)
	assert.Equal(t, "vm-web01", got.Name)
	assert.Equal(t, testNS, got.Namespace)
	assert.Equal(t, endpoints(testFQDN, "10.0.2.1"), got.Spec.Endpoints)
	assert.Equal(t, 1.0, x.metric("vmdns_writes_total", map[string]string{"verb": "create"}))
	assert.Equal(t, 1.0, x.vms(dns.Published))
	assert.Empty(t, x.events())
	assert.Equal(t, float64(testNow.Unix()), x.metric("vmdns_last_successful_reconcile_timestamp_seconds", nil))
}

func TestOnChange_SecondPassWritesNothing(t *testing.T) {
	x := newHarness(t, testVMI("10.0.2.1"))
	vm := testVM()
	require.NoError(t, x.reconcile(vm))
	require.Len(t, x.writes(), 1)

	require.NoError(t, x.reconcile(vm))

	assert.Len(t, x.writes(), 1, "steady state makes no API calls")
	assert.Equal(t, 1.0, x.vms(dns.Published))
}

func TestOnChange_UpdateRevertsManualEdit(t *testing.T) {
	x := newHarness(t, testVMI("10.0.2.1"), ours("10.6.6.6"))
	vm := testVM()

	require.NoError(t, x.reconcile(vm))

	writes := x.writes()
	require.Len(t, writes, 1)
	update, ok := writes[0].(clienttesting.UpdateAction)
	require.True(t, ok)
	assert.Equal(t, endpoints(testFQDN, "10.0.2.1"), update.GetObject().(*dnsv1alpha1.DNSEndpoint).Spec.Endpoints)
	assert.Equal(t, endpoints(testFQDN, "10.0.2.1"), x.endpoint().Spec.Endpoints)
	assert.Equal(t, 1.0, x.metric("vmdns_writes_total", map[string]string{"verb": "update"}))
}

// The cache hands out shared pointers: an Update must start from a copy.
type spyCache struct {
	ctldnsv1alpha1.DNSEndpointCache
	got      *dnsv1alpha1.DNSEndpoint
	snapshot *dnsv1alpha1.DNSEndpoint
}

func (c *spyCache) Get(namespace, name string) (*dnsv1alpha1.DNSEndpoint, error) {
	ep, err := c.DNSEndpointCache.Get(namespace, name)
	if err == nil {
		c.got, c.snapshot = ep, ep.DeepCopy()
	}
	return ep, err
}

func TestOnChange_UpdateDoesNotMutateTheCachedObject(t *testing.T) {
	x := newHarness(t, testVMI("10.0.2.1"), ours("10.6.6.6"))
	spy := &spyCache{DNSEndpointCache: x.h.epCache}
	x.h.epCache = spy

	require.NoError(t, x.reconcile(testVM()))

	require.Len(t, x.writes(), 1)
	assert.True(t, equality.Semantic.DeepEqual(spy.snapshot, spy.got), "the object read from the cache changed")
}

func TestOnChange_DeleteCarriesUIDAndResourceVersionPreconditions(t *testing.T) {
	x := newHarness(t, testVMI("10.0.2.1"), ours("10.0.2.1"))
	vm := testVM()
	delete(vm.Labels, dns.OptInLabel)

	require.NoError(t, x.reconcile(vm))

	writes := x.writes()
	require.Len(t, writes, 1)
	del, ok := writes[0].(clienttesting.DeleteActionImpl)
	require.True(t, ok)
	assert.Equal(t, "vm-web01", del.GetName())
	require.NotNil(t, del.GetDeleteOptions().Preconditions)
	assert.Equal(t, ptr.To(types.UID("uid-ep")), del.GetDeleteOptions().Preconditions.UID)
	assert.Equal(t, ptr.To("7"), del.GetDeleteOptions().Preconditions.ResourceVersion)
	assert.Equal(t, 1.0, x.metric("vmdns_writes_total", map[string]string{"verb": "delete"}))
}

func TestOnChange_NoWritesFor(t *testing.T) {
	foreign := ours("10.0.2.1")
	foreign.Labels = nil
	stale := ours("10.0.2.1")
	stale.OwnerReferences = []metav1.OwnerReference{vmRef("uid-of-an-earlier-vm")}

	orphaning := testVM()
	orphaning.DeletionTimestamp = ptr.To(metav1.NewTime(testNow))
	orphaning.Finalizers = []string{metav1.FinalizerOrphanDependents}

	tests := []struct {
		name  string
		vm    *kubevirtv1.VirtualMachine
		ep    *dnsv1alpha1.DNSEndpoint
		state dns.State
	}{
		{"a Foreign object", testVM(), foreign, dns.NotOwned},
		{"a Stale object", testVM(), stale, dns.Waiting},
		{"an Ours object of a VM deleted with --cascade=orphan", orphaning, ours("10.0.2.1"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x := newHarness(t, testVMI("10.0.2.1"), tt.ep)

			require.NoError(t, x.reconcile(tt.vm))

			assert.Empty(t, x.writes())
			if tt.state != "" {
				assert.Equal(t, 1.0, x.vms(tt.state))
			}
		})
	}
}

func TestOnChange_DeletedVMReleasesItsObject(t *testing.T) {
	x := newHarness(t, testVMI("10.0.2.1"), ours("10.0.2.1"))
	vm := testVM()
	vm.DeletionTimestamp = ptr.To(metav1.NewTime(testNow)) // retained by a core finalizer

	require.NoError(t, x.reconcile(vm))

	require.Len(t, x.writes(), 1)
	assert.Equal(t, 1.0, x.metric("vmdns_writes_total", map[string]string{"verb": "delete"}))
}

func TestOnChange_NilVMForgetsTheKeyAndWritesNothing(t *testing.T) {
	x := newHarness(t, testVMI("10.0.2.1"), ours("10.0.2.1"))
	require.NoError(t, x.reconcile(testVM()))
	require.Equal(t, 1.0, x.vms(dns.Published))

	_, err := x.h.OnChange(testKey, nil)

	require.NoError(t, err)
	assert.Equal(t, 0.0, x.vms(dns.Published))
	assert.Empty(t, x.writes())
}

// A row of §6.5: what apply does with one API error.
type errRow struct {
	name       string
	verb       string // the call that fails
	err        error
	wantErr    bool
	counts     bool // moves vmdns_reconcile_errors_total
	wantState  dns.State
	wantReason string // Warning event emitted by this pass
}

func invalid() error {
	return apierrors.NewInvalid(schema.GroupKind{Group: "externaldns.k8s.io", Kind: "DNSEndpoint"}, "vm-web01", nil)
}

func terminating() error {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status: metav1.StatusFailure, Code: 403, Reason: metav1.StatusReasonForbidden,
		Message: "namespace prod is being terminated",
		Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: corev1.NamespaceTerminatingCause}}},
	}}
}

func TestApply_ErrorClasses(t *testing.T) {
	rbac := apierrors.NewForbidden(dnsEndpointGR, "vm-web01", errors.New("no RBAC"))
	rows := []errRow{
		{name: "create: AlreadyExists is a stale cache", verb: "create", err: apierrors.NewAlreadyExists(dnsEndpointGR, "vm-web01"), wantErr: true},
		{name: "create: NamespaceTerminating is terminal", verb: "create", err: terminating(), wantState: dns.Waiting},
		{name: "create: 422 is rejected", verb: "create", err: invalid(), counts: true, wantState: dns.Rejected, wantReason: dns.ReasonDNSEndpointRejected},
		{name: "create: Forbidden by RBAC is transient", verb: "create", err: rbac, wantErr: true, counts: true},
		{name: "create: 5xx is transient", verb: "create", err: apierrors.NewInternalError(errors.New("boom")), wantErr: true, counts: true},
		{name: "create: 429 is transient", verb: "create", err: apierrors.NewTooManyRequests("slow down", 1), wantErr: true, counts: true},
		{name: "create: timeout is transient", verb: "create", err: apierrors.NewTimeoutError("timeout", 1), wantErr: true, counts: true},
		{name: "update: 422 is rejected", verb: "update", err: invalid(), counts: true, wantState: dns.Rejected, wantReason: dns.ReasonDNSEndpointRejected},
		{name: "update: 409 is a stale cache", verb: "update", err: apierrors.NewConflict(dnsEndpointGR, "vm-web01", errors.New("changed")), wantErr: true},
		{name: "update: NotFound is a stale cache", verb: "update", err: apierrors.NewNotFound(dnsEndpointGR, "vm-web01"), wantErr: true},
		{name: "update: Forbidden by RBAC is transient", verb: "update", err: rbac, wantErr: true, counts: true},
		{name: "delete: NotFound is done", verb: "delete", err: apierrors.NewNotFound(dnsEndpointGR, "vm-web01")},
		{name: "delete: precondition 409 is a stale cache", verb: "delete", err: apierrors.NewConflict(dnsEndpointGR, "vm-web01", errors.New("uid")), wantErr: true},
		{name: "delete: Forbidden by RBAC is transient", verb: "delete", err: rbac, wantErr: true, counts: true},
		{name: "delete: 5xx is transient", verb: "delete", err: apierrors.NewServiceUnavailable("down"), wantErr: true, counts: true},
	}
	// scenario returns what makes the handler attempt the verb, and the state the VM was in before.
	scenario := map[string]func() (*kubevirtv1.VirtualMachine, []runtime.Object){
		"create": func() (*kubevirtv1.VirtualMachine, []runtime.Object) {
			return testVM(), []runtime.Object{testVMI("10.0.2.1")}
		},
		"update": func() (*kubevirtv1.VirtualMachine, []runtime.Object) {
			return testVM(), []runtime.Object{testVMI("10.0.2.1"), ours("10.6.6.6")}
		},
		"delete": func() (*kubevirtv1.VirtualMachine, []runtime.Object) {
			vm := testVM()
			delete(vm.Labels, dns.OptInLabel)
			return vm, []runtime.Object{ours("10.0.2.1")}
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			vm, objs := scenario[row.verb]()
			x := newHarness(t, objs...)
			x.mets.Report(testKey, dns.Waiting, nil) // the state of the last complete pass
			x.failOn(row.verb, row.err)

			err := x.reconcile(vm)

			assert.Zero(t, x.metric("vmdns_writes_total", map[string]string{"verb": row.verb}), "no row's write succeeds")
			if row.wantErr {
				require.Error(t, err)
				assert.Empty(t, x.events(), "a transient error emits no event")
				assert.Equal(t, 1.0, x.vms(dns.Waiting), "a transient error leaves the per-key state alone")
				assert.Zero(t, x.metric("vmdns_last_successful_reconcile_timestamp_seconds", nil), "only a complete pass counts as a success")
			} else {
				require.NoError(t, err)
			}
			if row.counts {
				assert.Equal(t, 1.0, x.errorsTotal())
			} else {
				assert.Zero(t, x.errorsTotal())
			}
			if row.wantState != "" {
				assert.Equal(t, 1.0, x.vms(row.wantState))
			}
			events := x.events()
			if row.wantReason == "" {
				assert.Empty(t, events)
				return
			}
			require.Len(t, events, 1)
			assert.Contains(t, events[0], "Warning "+row.wantReason)
			assert.Contains(t, events[0], "is invalid", "the apiserver message travels in the event")
		})
	}
}

func TestApply_AfterATerminalErrorThePassIsReportedOnce(t *testing.T) {
	x := newHarness(t, testVMI("10.0.2.1"))
	x.failOn("create", invalid())
	vm := testVM()

	require.NoError(t, x.reconcile(vm))
	require.NoError(t, x.reconcile(vm))

	assert.Len(t, x.events(), 1, "the 422 is retried on every pass but warned once")
	assert.Equal(t, 2.0, x.errorsTotal(), "each retry is an error that needs attention")
}

func TestOnChange_CacheErrorIsTransientAndNotCounted(t *testing.T) {
	x := newHarness(t, testVMI("10.0.2.1"))
	x.cs.PrependReactor("get", "dnsendpoints", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("cache broke")
	})

	err := x.reconcile(testVM())

	require.Error(t, err)
	assert.Empty(t, x.writes())
	assert.Zero(t, x.errorsTotal())
}

func TestOnChange_EventsOnTransitionsOnly(t *testing.T) {
	foreign := ours("10.0.2.1")
	foreign.Labels = nil
	x := newHarness(t, testVMI("10.0.2.1"), foreign)
	vm := testVM()

	require.NoError(t, x.reconcile(vm))
	require.NoError(t, x.reconcile(vm))
	assert.Equal(t, []string{"Warning DNSEndpointNotOwned DNSEndpoint vm-web01 exists and is not managed by vm-dns-controller"}, x.events(),
		"one event for a stable problem")

	eps := x.cs.ExternaldnsV1alpha1().DNSEndpoints(testNS)
	require.NoError(t, eps.Delete(context.TODO(), "vm-web01", metav1.DeleteOptions{}))
	require.NoError(t, x.reconcile(vm))
	assert.Empty(t, x.events(), "Published carries no warning")

	relabeled := x.endpoint().DeepCopy()
	relabeled.Labels = nil
	_, err := eps.Update(context.TODO(), relabeled, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, x.reconcile(vm))
	assert.Len(t, x.events(), 1, "the problem came back: warn again")
}

// captureLogs records what the test logs from here on, debug included.
func captureLogs(t *testing.T) *logtest.Hook {
	t.Helper()
	level := logrus.GetLevel()
	logrus.SetLevel(logrus.DebugLevel)
	hooks := logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks))
	t.Cleanup(func() {
		logrus.SetLevel(level)
		logrus.StandardLogger().ReplaceHooks(hooks)
	})
	return logtest.NewGlobal()
}

// above returns the entries logged at info level or higher, and resets the hook.
func above(logs *logtest.Hook) []logrus.Entry {
	var out []logrus.Entry
	for _, e := range logs.AllEntries() {
		if e.Level <= logrus.InfoLevel {
			out = append(out, *e)
		}
	}
	logs.Reset()
	return out
}

// At info level there is one line per write, and the details of a warning when its event goes out. A pass that
// writes nothing and warns nothing new stays at debug level.
func TestOnChange_Logs(t *testing.T) {
	t.Run("a write, then a pass with nothing to write", func(t *testing.T) {
		x := newHarness(t, testVMI("10.0.2.1"))
		logs := captureLogs(t)

		require.NoError(t, x.reconcile(testVM()))
		info := above(logs)
		require.Len(t, info, 1)
		assert.Equal(t, "wrote DNSEndpoint", info[0].Message)
		assert.Equal(t, logrus.Fields{"vm": testKey, "fqdn": testFQDN, "state": dns.Published, "action": "create"}, info[0].Data)

		require.NoError(t, x.reconcile(testVM()))
		debug := logs.AllEntries()
		assert.Empty(t, above(logs))
		require.Len(t, debug, 1)
		assert.Equal(t, logrus.Fields{"vm": testKey, "fqdn": testFQDN, "state": dns.Published, "action": "none"}, debug[0].Data)
	})
	t.Run("the other claimants of the name go to info with the event", func(t *testing.T) {
		x := newHarness(t, testVMI("10.0.2.1"), copyOf())
		logs := captureLogs(t)

		require.NoError(t, x.reconcile(testVM()))
		require.Len(t, x.events(), 1)
		info := above(logs)
		require.Len(t, info, 1)
		assert.Contains(t, info[0].Message, "other/copy (uid uid-copy)")
		assert.Equal(t, dns.NameConflict, info[0].Data["state"])

		require.NoError(t, x.reconcile(testVM()))
		require.Empty(t, x.events())
		assert.Empty(t, above(logs), "a stable conflict is not repeated at info level")
	})
	t.Run("a namespace being deleted is not news", func(t *testing.T) {
		x := newHarness(t, testVMI("10.0.2.1"))
		x.failOn("create", terminating())
		logs := captureLogs(t)

		require.NoError(t, x.reconcile(testVM()))

		require.NotEmpty(t, logs.AllEntries())
		assert.Equal(t, dns.Waiting, logs.AllEntries()[0].Data["state"])
		assert.Empty(t, above(logs))
	})
}

func TestOnChange_InvalidNameWarns(t *testing.T) {
	x := newHarness(t)
	vm := testVM()
	vm.Name = "web.01"

	require.NoError(t, x.reconcile(vm))

	events := x.events()
	require.Len(t, events, 1)
	assert.Contains(t, events[0], "Warning "+dns.ReasonDNSNameInvalid)
	assert.Equal(t, 1.0, x.vms(dns.InvalidName))
}

func TestOnChange_RequeueDelays(t *testing.T) {
	t.Run("a foreign claim rechecks after ConflictRecheck", func(t *testing.T) {
		x := newHarness(t, testVMI("10.0.2.1"), copyOf())

		require.NoError(t, x.reconcile(testVM()))

		assert.Empty(t, x.writes(), "never take a name another object publishes")
		assert.Equal(t, []fakecontroller.Enqueue{{Namespace: testNS, Name: testName, After: recheck}}, x.vmc.Calls())
		assert.Equal(t, 1.0, x.vms(dns.NameConflict))
		events := x.events()
		require.Len(t, events, 1)
		assert.Contains(t, events[0], "not published")
	})
	t.Run("a held name is kept and rechecked", func(t *testing.T) {
		x := newHarness(t, testVMI("10.0.2.1"), ours("10.0.2.1"), copyOf())

		require.NoError(t, x.reconcile(testVM()))

		assert.Empty(t, x.writes(), "never release a name we publish")
		assert.Equal(t, []fakecontroller.Enqueue{{Namespace: testNS, Name: testName, After: recheck}}, x.vmc.Calls())
		events := x.events()
		require.Len(t, events, 1)
		assert.Contains(t, events[0], "kept")
	})
	t.Run("an agent that has not shown up yet waits out the grace period", func(t *testing.T) {
		vmi := testVMI("10.0.2.1")
		vmi.Status.Interfaces = nil
		vmi.Status.PhaseTransitionTimestamps = []kubevirtv1.VirtualMachineInstancePhaseTransitionTimestamp{
			{Phase: kubevirtv1.Running, PhaseTransitionTimestamp: metav1.NewTime(testNow.Add(-2 * time.Minute))},
		}
		x := newHarness(t, vmi)

		require.NoError(t, x.reconcile(testVM()))

		assert.Equal(t, []fakecontroller.Enqueue{{Namespace: testNS, Name: testName, After: grace - 2*time.Minute}}, x.vmc.Calls())
		assert.Empty(t, x.events())
	})
	t.Run("a published VM is not requeued", func(t *testing.T) {
		x := newHarness(t, testVMI("10.0.2.1"))

		require.NoError(t, x.reconcile(testVM()))

		assert.Empty(t, x.vmc.Calls())
	})
	t.Run("a transient error leaves the requeue to the backoff", func(t *testing.T) {
		x := newHarness(t, testVMI("10.0.2.1"), copyOf())
		x.cs.PrependReactor("list", "dnsendpoints", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("down")
		})

		require.Error(t, x.reconcile(testVM()))

		assert.Empty(t, x.vmc.Calls())
	})
}

func TestOnChange_ClaimantsExcludeTheCurrentObject(t *testing.T) {
	x := newHarness(t, testVMI("10.0.2.1"), ours("10.0.2.1"))

	in, err := x.h.inputs(testVM(), testFQDN)

	require.NoError(t, err)
	assert.NotNil(t, in.Current)
	assert.Empty(t, in.Claimants, "our own object publishes the name and is not a conflict")
}

// A labeled object in another namespace can have the name of ours, vm-web01. It still claims the FQDN: a filter
// on the name alone would let the VM take or keep the name without a conflict.
func TestOnChange_ASameNamedObjectInAnotherNamespaceIsAClaimant(t *testing.T) {
	sameName := func() *dnsv1alpha1.DNSEndpoint {
		c := copyOf()
		c.Name = "vm-" + testName
		return c
	}
	for _, tc := range []struct {
		name    string
		objs    []runtime.Object
		outcome string
	}{
		{"we publish the name", []runtime.Object{testVMI("10.0.2.1"), ours("10.0.2.1"), sameName()}, "kept"},
		{"we do not", []runtime.Object{testVMI("10.0.2.1"), sameName()}, "not published"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHarness(t, tc.objs...)

			require.NoError(t, x.reconcile(testVM()))

			assert.Empty(t, x.writes())
			assert.Equal(t, 1.0, x.vms(dns.NameConflict))
			assert.Equal(t, []fakecontroller.Enqueue{{Namespace: testNS, Name: testName, After: recheck}}, x.vmc.Calls())
			events := x.events()
			require.Len(t, events, 1)
			assert.Contains(t, events[0], tc.outcome)
		})
	}
}

func TestInputs_ReadFromTheCaches(t *testing.T) {
	ip := &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: "web01.prod.net1"},
		Spec:       kubeovnv1.IPSpec{PodName: testName, Namespace: testNS, PodType: "VirtualMachine", V4IPAddress: "10.1.1.1"},
	}
	otherVM := &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: "other.prod.net1"},
		Spec:       kubeovnv1.IPSpec{PodName: "other", Namespace: testNS, PodType: "VirtualMachine"},
	}
	netcfg := &networkv1alpha1.VirtualMachineNetworkConfig{ObjectMeta: metav1.ObjectMeta{Name: testName, Namespace: testNS}}
	x := newHarness(t, testVMI("10.0.2.1"), ip, otherVM, netcfg, copyOf())

	in, err := x.h.inputs(testVM(), testFQDN)

	require.NoError(t, err)
	assert.Equal(t, testNow, in.Now)
	assert.NotNil(t, in.VMI)
	assert.NotNil(t, in.NetCfg)
	assert.Nil(t, in.Current)
	require.Len(t, in.OVNIPs, 1)
	assert.Equal(t, "web01.prod.net1", in.OVNIPs[0].Name)
	require.Len(t, in.Claimants, 1)
	assert.Equal(t, "copy", in.Claimants[0].Name)
}

func TestInputs_AbsentOptionalCachesStayNil(t *testing.T) {
	x := newHarness(t)
	x.h.netcfgs, x.h.ovnIPs = nil, nil

	in, err := x.h.inputs(testVM(), testFQDN)

	require.NoError(t, err)
	assert.Nil(t, in.NetCfg)
	assert.Nil(t, in.OVNIPs)
	assert.Nil(t, in.VMI)
}

// Events arrive in any order. Whatever the order, the final record is the one the precedence picks.
func TestOnChange_EventOrderDoesNotChangeTheResult(t *testing.T) {
	vmi := testVMI("10.0.2.1")
	netcfg := &networkv1alpha1.VirtualMachineNetworkConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: testName, Namespace: testNS,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "kubevirt.io/v1", Kind: "VirtualMachine", Name: testName, UID: testUID}},
		},
		Status: networkv1alpha1.VirtualMachineNetworkConfigStatus{NetworkConfigs: []networkv1alpha1.NetworkConfigStatus{
			{MACAddress: testMAC, NetworkName: "default/net1", AllocatedIPAddress: "10.3.3.3", State: "Allocated"},
		}},
	}
	ovn := &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: "web01.prod.net1"},
		Spec:       kubeovnv1.IPSpec{PodName: testName, Namespace: testNS, PodType: "VirtualMachine", MacAddress: testMAC, V4IPAddress: "10.2.2.2"},
	}

	tests := []struct {
		name  string
		first []runtime.Object
		then  []runtime.Object
		want  string
	}{
		{"the VMI before the vmnetcfg", []runtime.Object{vmi}, []runtime.Object{netcfg}, "10.3.3.3"},
		{"the vmnetcfg before the VMI", []runtime.Object{netcfg}, []runtime.Object{vmi}, "10.3.3.3"},
		{"the Kube-OVN IP before the VMI", []runtime.Object{ovn}, []runtime.Object{vmi}, "10.2.2.2"},
		{"the VMI before the Kube-OVN IP", []runtime.Object{vmi}, []runtime.Object{ovn}, "10.2.2.2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x := newHarness(t, tt.first...)
			vm := testVM()
			require.NoError(t, x.reconcile(vm))
			for _, obj := range tt.then {
				require.NoError(t, x.cs.Tracker().Add(obj))
				require.NoError(t, x.reconcile(vm))
			}

			assert.Equal(t, endpoints(testFQDN, tt.want), x.endpoint().Spec.Endpoints)
			before := len(x.writes())
			require.NoError(t, x.reconcile(vm))
			assert.Len(t, x.writes(), before, "converged")
		})
	}
}
