package envtest

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	"github.com/gusraggio/vm-dns-controller/test/envtest/testenv"
)

// vmEvents lists the Events about VirtualMachines in the namespace.
func vmEvents(t *testing.T, ns string) []corev1.Event {
	t.Helper()
	kube, err := kubernetes.NewForConfig(shared.Cfg)
	require.NoError(t, err)
	list, err := kube.CoreV1().Events(ns).List(context.Background(), metav1.ListOptions{FieldSelector: "involvedObject.kind=VirtualMachine"})
	require.NoError(t, err)
	return list.Items
}

// NewRecorder must build a reference to a VirtualMachine, which only works if config.Scheme knows kubevirt.io/v1.
// record.NewFakeRecorder never builds one, so only a real apiserver can tell.
func TestRealRecorderEmitsAnEventOnTheVM(t *testing.T) {
	f := newFleet(t)
	ctl := shared.StartController(t, controllerOptions(), nil)
	vm := f.createVM(t, testenv.VM(f.ns, "web"))

	ctl.Management.NewRecorder("vm-dns-test", "", "").Event(vm, corev1.EventTypeWarning, dns.ReasonNoIPSource, "no interface on a VM network")

	require.Eventually(t, func() bool {
		for _, e := range vmEvents(t, f.ns) {
			if e.Reason == dns.ReasonNoIPSource && e.InvolvedObject.Name == "web" && e.InvolvedObject.UID == vm.UID {
				return e.Type == corev1.EventTypeWarning && e.Source.Component == "vm-dns-test" && e.InvolvedObject.APIVersion == "kubevirt.io/v1"
			}
		}
		return false
	}, waitFor, tick)
}

// The controller emits a Warning once per transition: touching the VM again repeats nothing.
func TestControllerEmitsOneWarningPerTransition(t *testing.T) {
	f := newFleet(t)
	shared.StartController(t, controllerOptions(), nil)
	// A dot is legal in a VM name and illegal in a DNS label, so the name can never be published.
	f.createVM(t, testenv.WithStaticIP(testenv.VM(f.ns, "web.01"), "10.0.0.1"))

	require.Eventually(t, func() bool { return len(vmEvents(t, f.ns)) == 1 }, waitFor, tick)
	touchVMs(t, f, "web.01", "web.01", "web.01")
	time.Sleep(time.Second)

	events := vmEvents(t, f.ns)
	require.Len(t, events, 1)
	assert.Equal(t, dns.ReasonDNSNameInvalid, events[0].Reason)
	assert.Equal(t, corev1.EventTypeWarning, events[0].Type)
	assert.EqualValues(t, 1, events[0].Count, "the event was emitted again")
}

// eventWatchers counts the goroutines of client-go event broadcasters in this process.
func eventWatchers() int {
	buf := make([]byte, 1<<20)
	for {
		if n := runtime.Stack(buf, true); n < len(buf) {
			return strings.Count(string(buf[:n]), "(*eventBroadcasterImpl).StartEventWatcher")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// A broadcaster ends with the controller that made it. This process starts many controllers, and one that
// outlived its controller would keep running and hold that controller's client.
func TestStoppingTheControllerStopsItsEventBroadcaster(t *testing.T) {
	testenv.SkipUnlessAvailable(t)
	require.Eventually(t, func() bool { return eventWatchers() == 0 }, waitFor, tick, "earlier controllers left their broadcasters running")
	ctl := shared.StartController(t, controllerOptions(), nil)
	require.NotZero(t, eventWatchers())

	ctl.Stop()

	require.Eventually(t, func() bool { return eventWatchers() == 0 }, waitFor, tick)
}
