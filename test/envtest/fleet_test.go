package envtest

import (
	"context"
	"net/netip"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/config"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	"github.com/gusraggio/vm-dns-controller/pkg/generated/clientset/versioned"
	"github.com/gusraggio/vm-dns-controller/test/envtest/testenv"
)

const zone = "vms.example.com"

func controllerOptions() config.Options {
	return config.Options{Zone: zone, RecordTTL: 300, StaticIPSource: true}
}

// addrs is what a VM is expected to publish.
type addrs struct{ v4, v6 string }

// fleet creates opted-in VMs through each of the IP sources and says what the controller must publish for them.
type fleet struct {
	cs   *versioned.Clientset
	ns   string
	want map[string]addrs
}

// newFleet makes a namespace and removes its objects when the test ends. The controller of the next test reads
// the whole cluster, and envtest has no namespace controller to do it.
func newFleet(t *testing.T) *fleet {
	f := &fleet{cs: clients(t), ns: newNamespace(t, ""), want: map[string]addrs{}}
	t.Cleanup(func() {
		ctx := context.Background()
		_ = f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{})
		_ = f.cs.KubevirtV1().VirtualMachineInstances(f.ns).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{})
		_ = f.cs.KubevirtV1().VirtualMachines(f.ns).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{})
		_ = f.cs.NetworkV1alpha1().VirtualMachineNetworkConfigs(f.ns).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{})
		if ips, err := f.cs.KubeovnV1().IPs().List(ctx, metav1.ListOptions{}); err == nil {
			for _, ip := range ips.Items {
				if ip.Spec.Namespace == f.ns {
					_ = f.cs.KubeovnV1().IPs().Delete(ctx, ip.Name, metav1.DeleteOptions{})
				}
			}
		}
	})
	return f
}

func (f *fleet) createVM(t *testing.T, vm *kubevirtv1.VirtualMachine) *kubevirtv1.VirtualMachine {
	t.Helper()
	got, err := f.cs.KubevirtV1().VirtualMachines(f.ns).Create(context.Background(), vm, metav1.CreateOptions{})
	require.NoError(t, err)
	return got
}

// addStatic adds a VM whose address is its static-ip annotation.
func (f *fleet) addStatic(t *testing.T, name, ip string) {
	t.Helper()
	f.createVM(t, testenv.WithStaticIP(testenv.VM(f.ns, name), ip))
	f.want[name] = addrs{v4: ip}
}

// addVMI adds a VM whose address is the one its running VMI reports.
func (f *fleet) addVMI(t *testing.T, name, ip string) {
	t.Helper()
	f.createVM(t, testenv.VM(f.ns, name))
	_, err := f.cs.KubevirtV1().VirtualMachineInstances(f.ns).Create(context.Background(), testenv.RunningVMI(testenv.VM(f.ns, name), ip), metav1.CreateOptions{})
	require.NoError(t, err)
	f.want[name] = addrs{v4: ip}
}

// addNetCfg adds a VM whose address is the one Managed DHCP allocated.
func (f *fleet) addNetCfg(t *testing.T, name, ip string) {
	t.Helper()
	vm := f.createVM(t, testenv.VM(f.ns, name))
	testenv.CreateNetCfg(t, shared.Cfg, vm, ip)
	f.want[name] = addrs{v4: ip}
}

// addKubeOVN adds a VM whose addresses are the ones Kube-OVN allocated.
func (f *fleet) addKubeOVN(t *testing.T, name, v4, v6 string) {
	t.Helper()
	f.createVM(t, testenv.VM(f.ns, name))
	_, err := f.cs.KubeovnV1().IPs().Create(context.Background(), testenv.KubeOVNIP(f.ns, name, v4, v6), metav1.CreateOptions{})
	require.NoError(t, err)
	f.want[name] = addrs{v4: v4, v6: v6}
}

// spec is what the controller must write for the VM.
func (f *fleet) spec(name string) []*dnsv1alpha1.Endpoint {
	var v4, v6 []netip.Addr
	if a := f.want[name]; a.v4 != "" {
		v4 = append(v4, netip.MustParseAddr(a.v4))
	}
	if a := f.want[name]; a.v6 != "" {
		v6 = append(v6, netip.MustParseAddr(a.v6))
	}
	return dns.Endpoints(name+"."+f.ns+"."+zone, 300, v4, v6)
}

// converged reports whether every wanted VM has its DNSEndpoint with the right spec, the label, and the VM as
// its only controller owner. It is read from the apiserver, not from the controller's cache.
func (f *fleet) converged() (bool, string) {
	list, err := f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return false, err.Error()
	}
	byName := map[string]*dnsv1alpha1.DNSEndpoint{}
	for i := range list.Items {
		byName[list.Items[i].Name] = &list.Items[i]
	}
	for name := range f.want {
		ep, ok := byName[dns.ObjectName(name)]
		if !ok {
			return false, "no DNSEndpoint for " + name
		}
		if !reflect.DeepEqual(ep.Spec.Endpoints, f.spec(name)) {
			return false, "stale spec for " + name
		}
		if ep.Labels[dns.ManagedLabel] != dns.ManagedValue || len(ep.OwnerReferences) != 1 {
			return false, "no label or ownerRef on " + name
		}
	}
	return true, ""
}

func (f *fleet) waitConverged(t *testing.T) {
	t.Helper()
	var why string
	if !assert.Eventually(t, func() bool {
		ok, w := f.converged()
		why = w
		return ok
	}, waitFor, tick) {
		t.Fatalf("the fleet did not converge: %s", why)
	}
}

func (f *fleet) endpoints(t *testing.T) map[string]types.UID {
	t.Helper()
	list, err := f.cs.ExternaldnsV1alpha1().DNSEndpoints(f.ns).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	out := map[string]types.UID{}
	for _, ep := range list.Items {
		out[ep.Name] = ep.UID
	}
	return out
}
