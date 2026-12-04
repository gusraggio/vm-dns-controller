package envtest

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
)

// event is what a watcher saw happen to a DNSEndpoint.
type event struct {
	typ watch.EventType
	obj *dnsv1alpha1.DNSEndpoint
}

// recordEvents watches the DNSEndpoints of the fleet's namespace from now on.
func recordEvents(t *testing.T, f *fleet) func() []event {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w, err := f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns).Watch(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	var mu sync.Mutex
	var seen []event
	done := make(chan struct{})
	go func() {
		defer close(done)
		for e := range w.ResultChan() {
			if ep, ok := e.Object.(*dnsv1alpha1.DNSEndpoint); ok {
				mu.Lock()
				seen = append(seen, event{e.Type, ep})
				mu.Unlock()
			}
		}
	}()
	t.Cleanup(cancel)
	return func() []event {
		cancel()
		<-done
		mu.Lock()
		defer mu.Unlock()
		return seen
	}
}

// A controller that dies while it loads the fleet leaves part of it published. Its successor must finish the
// load without deleting or replacing what is already right, and no object may ever exist without its label and
// ownerRef, because ExternalDNS would publish it with nothing to garbage-collect it.
func TestRestartMidLoadKeepsTheRecordsOfUnchangedVMs(t *testing.T) {
	const n = 60
	f := newFleet(t)
	for i := range n {
		f.addStatic(t, fmt.Sprintf("vm%02d", i), fmt.Sprintf("10.1.%d.%d", i/200, i%200+1))
	}
	seen := recordEvents(t, f)

	slowCreates := func(req *http.Request) {
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/dnsendpoints") {
			time.Sleep(50 * time.Millisecond)
		}
	}
	first := shared.StartController(t, controllerOptions(), slowCreates)
	require.Eventually(t, func() bool { return len(f.endpoints(t)) >= 5 }, waitFor, 10*time.Millisecond)
	first.Stop()
	time.Sleep(300 * time.Millisecond) // a request that was already on the wire may still land
	partial := f.endpoints(t)
	require.Less(t, len(partial), n, "the first controller must die before it finishes loading")

	// While nobody runs, one VM that already has a record opts out. That is the only deletion the successor owes.
	var optedOut string
	for name := range partial {
		optedOut = strings.TrimPrefix(name, dns.ObjectName(""))
		break
	}
	_, err := f.cs.KubevirtV1().VirtualMachines(f.ns).Patch(context.Background(), optedOut, types.MergePatchType,
		[]byte(`{"metadata":{"labels":{"dns.harvesterhci.io/register":"false"}}}`), metav1.PatchOptions{})
	require.NoError(t, err)
	delete(f.want, optedOut)

	shared.StartController(t, controllerOptions(), nil)
	f.waitConverged(t)
	require.Eventually(t, func() bool { _, ok := f.endpoints(t)[dns.ObjectName(optedOut)]; return !ok }, waitFor, tick)

	created := map[string]int{}
	for _, e := range seen() {
		assert.NotEqual(t, watch.Modified, e.typ, "%s was rewritten", e.obj.Name)
		if e.typ == watch.Deleted {
			assert.Equal(t, dns.ObjectName(optedOut), e.obj.Name, "only the opted-out VM loses its record")
			continue
		}
		created[e.obj.Name]++
		assert.Equal(t, dns.ManagedValue, e.obj.Labels[dns.ManagedLabel], "%s was created without the label", e.obj.Name)
		assert.Len(t, e.obj.OwnerReferences, 1, "%s was created without its ownerRef", e.obj.Name)
	}
	for name, count := range created {
		assert.Equal(t, 1, count, "%s was created more than once", name)
	}
}
