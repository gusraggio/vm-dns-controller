package envtest

import (
	"context"
	"fmt"
	"io"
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
	"k8s.io/utils/ptr"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	"github.com/gusraggio/vm-dns-controller/test/envtest/testenv"
)

// rendezvous holds the first matching request of each of two controllers until both have one, then lets them go
// together, so that the two writers collide on the same object.
type rendezvous struct {
	method, suffix, object string

	mu      sync.Mutex
	arrived int
	both    chan struct{}
}

func newRendezvous(method, suffix, object string) *rendezvous {
	return &rendezvous{method: method, suffix: suffix, object: object, both: make(chan struct{})}
}

func (r *rendezvous) matches(req *http.Request) bool {
	if req.Method != r.method || !strings.HasSuffix(req.URL.Path, r.suffix) {
		return false
	}
	if req.GetBody == nil {
		return true
	}
	body, err := req.GetBody()
	if err != nil {
		return false
	}
	defer func() { _ = body.Close() }()
	raw, _ := io.ReadAll(body)
	return strings.Contains(string(raw), `"name":"`+r.object+`"`)
}

// hook returns the Before hook of one controller. The wait ends after ten seconds so that a controller that never
// comes cannot hang the suite; the test then fails on its own assertions.
func (r *rendezvous) hook() func(*http.Request) {
	var once sync.Once
	return func(req *http.Request) {
		if !r.matches(req) {
			return
		}
		once.Do(func() {
			r.mu.Lock()
			r.arrived++
			if r.arrived == 2 {
				close(r.both)
			}
			r.mu.Unlock()
			select {
			case <-r.both:
			case <-time.After(10 * time.Second):
			}
		})
	}
}

func chain(hooks ...func(*http.Request)) func(*http.Request) {
	return func(req *http.Request) {
		for _, h := range hooks {
			h(req)
		}
	}
}

// lost counts the writes of method that the apiserver answered with 409.
func lost(method string, ctls ...*testenv.Controller) (n int) {
	for _, c := range ctls {
		for _, w := range c.Requests.Writes("dnsendpoints") {
			if w.Method == method && w.Status == http.StatusConflict {
				n++
			}
		}
	}
	return n
}

// Two replicas that both write, as when the leader Lease is lost for a moment: the loser of each race gets a 409,
// retries from the new state, and the result is the one a single writer gives. Foreign objects stay as they were.
func TestTwoWritersWithoutLeaderElectionConverge(t *testing.T) {
	f := newFleet(t)
	createRace := newRendezvous(http.MethodPost, "/namespaces/"+f.ns+"/dnsendpoints", "vm-vm00")
	updateRace := newRendezvous(http.MethodPut, "/dnsendpoints/vm-vm00", "vm-vm00")
	a := shared.StartController(t, controllerOptions(), chain(createRace.hook(), updateRace.hook()))
	b := shared.StartController(t, controllerOptions(), chain(createRace.hook(), updateRace.hook()))

	// An object that is not ours claims the name of vm01, and another sits where vm-vm02 should be.
	objects := []*dnsv1alpha1.DNSEndpoint{{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "squatter", Labels: map[string]string{dns.ManagedLabel: dns.ManagedValue}},
		Spec: dnsv1alpha1.DNSEndpointSpec{Endpoints: []*dnsv1alpha1.Endpoint{
			{DNSName: "vm01." + f.ns + "." + zone, RecordType: "A", Targets: []string{"192.0.2.1"}},
		}},
	}, {
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "vm-vm02", OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "uid-x", Controller: ptr.To(true),
		}}},
		Spec: dnsv1alpha1.DNSEndpointSpec{Endpoints: []*dnsv1alpha1.Endpoint{
			{DNSName: "vm02." + f.ns + "." + zone, RecordType: "A", Targets: []string{"192.0.2.2"}},
		}},
	}}
	stored := map[string]string{}
	for _, o := range objects {
		got, err := f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns).Create(context.Background(), o, metav1.CreateOptions{})
		require.NoError(t, err)
		stored[o.Name] = got.ResourceVersion
	}
	f.createVM(t, testenv.WithStaticIP(testenv.VM(f.ns, "vm01"), "10.0.0.2")) // loses its name to the squatter
	f.createVM(t, testenv.WithStaticIP(testenv.VM(f.ns, "vm02"), "10.0.0.3")) // finds a foreign vm-vm02
	for i := range 40 {
		if i != 1 && i != 2 {
			f.addStatic(t, fmt.Sprintf("vm%02d", i), fmt.Sprintf("10.0.1.%d", i+1))
		}
	}
	f.waitConverged(t)

	// Every VM changes address. Both writers want the same Update of vm-vm00 at the same instant.
	for name := range f.want {
		n, err := strconv.Atoi(name[2:])
		require.NoError(t, err)
		ip := fmt.Sprintf("10.9.0.%d", n+1)
		f.want[name] = addrs{v4: ip}
		_, err = f.cs.KubevirtV1().VirtualMachines(f.ns).Patch(context.Background(), name, types.MergePatchType,
			[]byte(fmt.Sprintf(`{"metadata":{"annotations":{"static-ip.harvesterhci.io/nic1":"%s"}}}`, ip)), metav1.PatchOptions{})
		require.NoError(t, err)
	}
	f.waitConverged(t)

	assert.GreaterOrEqual(t, lost(http.MethodPost, a, b), 1, "the loser of a Create race got AlreadyExists")
	assert.GreaterOrEqual(t, lost(http.MethodPut, a, b), 1, "the loser of an Update race got a conflict")
	for name, rv := range stored {
		got, err := f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns).Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, rv, got.ResourceVersion, "%s was modified", name)
	}
	_, err := f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns).Get(context.Background(), "vm-vm01", metav1.GetOptions{})
	assert.Error(t, err, "vm01 must not be published while the squatter holds its name")

	writes := func() int { return len(a.Requests.Writes("dnsendpoints")) + len(b.Requests.Writes("dnsendpoints")) }
	before := writes()
	require.Never(t, func() bool { return writes() != before }, 3*time.Second, tick, "the writers keep writing to a converged fleet")
	for _, c := range []*testenv.Controller{a, b} {
		assert.Zero(t, metricValue(t, c, `vmdns_reconcile_errors_total`), "a lost race is not an error")
	}
}
