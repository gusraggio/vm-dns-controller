// Package fakeclient adapts the generated fake clientset to the wrangler client and cache interfaces, so that
// handlers run against a tracker and tests inject API errors with clientset reactors.
package fakeclient

import (
	"context"

	"github.com/rancher/wrangler/v3/pkg/generic"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	networkv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/network.harvesterhci.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/generated/clientset/versioned/fake"
	ctldnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/externaldns.k8s.io/v1alpha1"
	ctlkubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/kubeovn.io/v1"
	ctlkubevirtv1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/kubevirt.io/v1"
	ctlnetworkv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/network.harvesterhci.io/v1alpha1"
)

// Cache reads through the clientset on every call, like the Harvester fake caches, and keeps the indexers
// the handler registers so that GetByIndex runs the real index functions.
type Cache[T runtime.Object] struct {
	get      func(namespace, name string) (T, error)
	list     func(namespace string, selector labels.Selector) ([]T, error)
	indexers map[string]generic.Indexer[T]
}

func (c *Cache[T]) Get(namespace, name string) (T, error) { return c.get(namespace, name) }

func (c *Cache[T]) List(namespace string, selector labels.Selector) ([]T, error) {
	return c.list(namespace, selector)
}

func (c *Cache[T]) AddIndexer(name string, indexer generic.Indexer[T]) {
	if c.indexers == nil {
		c.indexers = map[string]generic.Indexer[T]{}
	}
	c.indexers[name] = indexer
}

func (c *Cache[T]) GetByIndex(name, key string) ([]T, error) {
	all, err := c.list(metav1.NamespaceAll, labels.Everything())
	if err != nil {
		return nil, err
	}
	var out []T
	for _, obj := range all {
		keys, err := c.indexers[name](obj)
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			if k == key {
				out = append(out, obj)
				break
			}
		}
	}
	return out, nil
}

func listOptions(selector labels.Selector) metav1.ListOptions {
	return metav1.ListOptions{LabelSelector: selector.String()}
}

func DNSEndpointCache(cs *fake.Clientset) ctldnsv1alpha1.DNSEndpointCache {
	return &Cache[*dnsv1alpha1.DNSEndpoint]{
		get: func(ns, name string) (*dnsv1alpha1.DNSEndpoint, error) {
			return cs.ExternaldnsV1alpha1().DNSEndpoints(ns).Get(context.TODO(), name, metav1.GetOptions{})
		},
		list: func(ns string, sel labels.Selector) ([]*dnsv1alpha1.DNSEndpoint, error) {
			l, err := cs.ExternaldnsV1alpha1().DNSEndpoints(ns).List(context.TODO(), listOptions(sel))
			if err != nil {
				return nil, err
			}
			return pointers(l.Items), nil
		},
	}
}

func VirtualMachineCache(cs *fake.Clientset) ctlkubevirtv1.VirtualMachineCache {
	return &Cache[*kubevirtv1.VirtualMachine]{
		get: func(ns, name string) (*kubevirtv1.VirtualMachine, error) {
			return cs.KubevirtV1().VirtualMachines(ns).Get(context.TODO(), name, metav1.GetOptions{})
		},
		list: func(ns string, sel labels.Selector) ([]*kubevirtv1.VirtualMachine, error) {
			l, err := cs.KubevirtV1().VirtualMachines(ns).List(context.TODO(), listOptions(sel))
			if err != nil {
				return nil, err
			}
			return pointers(l.Items), nil
		},
	}
}

func VirtualMachineInstanceCache(cs *fake.Clientset) ctlkubevirtv1.VirtualMachineInstanceCache {
	return &Cache[*kubevirtv1.VirtualMachineInstance]{
		get: func(ns, name string) (*kubevirtv1.VirtualMachineInstance, error) {
			return cs.KubevirtV1().VirtualMachineInstances(ns).Get(context.TODO(), name, metav1.GetOptions{})
		},
		list: func(ns string, sel labels.Selector) ([]*kubevirtv1.VirtualMachineInstance, error) {
			l, err := cs.KubevirtV1().VirtualMachineInstances(ns).List(context.TODO(), listOptions(sel))
			if err != nil {
				return nil, err
			}
			return pointers(l.Items), nil
		},
	}
}

func VirtualMachineNetworkConfigCache(cs *fake.Clientset) ctlnetworkv1alpha1.VirtualMachineNetworkConfigCache {
	return &Cache[*networkv1alpha1.VirtualMachineNetworkConfig]{
		get: func(ns, name string) (*networkv1alpha1.VirtualMachineNetworkConfig, error) {
			return cs.NetworkV1alpha1().VirtualMachineNetworkConfigs(ns).Get(context.TODO(), name, metav1.GetOptions{})
		},
		list: func(ns string, sel labels.Selector) ([]*networkv1alpha1.VirtualMachineNetworkConfig, error) {
			l, err := cs.NetworkV1alpha1().VirtualMachineNetworkConfigs(ns).List(context.TODO(), listOptions(sel))
			if err != nil {
				return nil, err
			}
			return pointers(l.Items), nil
		},
	}
}

// IPCache is the cluster-scoped view of Cache.
type IPCache struct{ c Cache[*kubeovnv1.IP] }

func NewIPCache(cs *fake.Clientset) ctlkubeovnv1.IPCache {
	return &IPCache{c: Cache[*kubeovnv1.IP]{
		get: func(_, name string) (*kubeovnv1.IP, error) {
			return cs.KubeovnV1().IPs().Get(context.TODO(), name, metav1.GetOptions{})
		},
		list: func(_ string, sel labels.Selector) ([]*kubeovnv1.IP, error) {
			l, err := cs.KubeovnV1().IPs().List(context.TODO(), listOptions(sel))
			if err != nil {
				return nil, err
			}
			return pointers(l.Items), nil
		},
	}}
}

func (c *IPCache) Get(name string) (*kubeovnv1.IP, error) { return c.c.Get(metav1.NamespaceAll, name) }
func (c *IPCache) List(sel labels.Selector) ([]*kubeovnv1.IP, error) {
	return c.c.List(metav1.NamespaceAll, sel)
}
func (c *IPCache) AddIndexer(name string, indexer generic.Indexer[*kubeovnv1.IP]) {
	c.c.AddIndexer(name, indexer)
}
func (c *IPCache) GetByIndex(name, key string) ([]*kubeovnv1.IP, error) {
	return c.c.GetByIndex(name, key)
}

func pointers[T any](items []T) []*T {
	out := make([]*T, len(items))
	for i := range items {
		out[i] = &items[i]
	}
	return out
}
