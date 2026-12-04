package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	ctldnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/externaldns.k8s.io/v1alpha1"
	ctlkubevirtv1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/kubevirt.io/v1"
)

var (
	endpointsDesc = prometheus.NewDesc("vmdns_dnsendpoints",
		"DNSEndpoints that carry the managed-by label, by ownership: managed, stale, orphaned (no ownerReference) or foreign.",
		[]string{"state"}, nil)
	recordsDesc = prometheus.NewDesc("vmdns_records",
		"Published A and AAAA endpoints of the managed DNSEndpoints, by record type.",
		[]string{"type"}, nil)
)

// The states of vmdns_dnsendpoints.
const (
	endpointManaged  = "managed"
	endpointStale    = "stale"
	endpointOrphaned = "orphaned"
	endpointForeign  = "foreign"
)

var (
	endpointStates = []string{endpointManaged, endpointStale, endpointOrphaned, endpointForeign}
	recordTypes    = []string{dnsv1alpha1.RecordTypeA, dnsv1alpha1.RecordTypeAAAA}
)

type endpointCollector struct {
	eps ctldnsv1alpha1.DNSEndpointCache
	vms ctlkubevirtv1.VirtualMachineCache
}

// NewEndpointCollector counts, at scrape time, what the unfiltered DNSEndpoint cache holds that ExternalDNS will
// publish. It sees what no reconcile looks at: an object with our label whose VM is gone.
func NewEndpointCollector(eps ctldnsv1alpha1.DNSEndpointCache, vms ctlkubevirtv1.VirtualMachineCache) prometheus.Collector {
	return &endpointCollector{eps: eps, vms: vms}
}

func (c *endpointCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- endpointsDesc
	ch <- recordsDesc
}

func (c *endpointCollector) Collect(ch chan<- prometheus.Metric) {
	selector := labels.SelectorFromSet(labels.Set{dns.ManagedLabel: dns.ManagedValue})
	objs, err := c.eps.List(metav1.NamespaceAll, selector)
	if err != nil {
		ch <- prometheus.NewInvalidMetric(endpointsDesc, err)
		return
	}
	states := map[string]int{}
	records := map[string]int{}
	for _, obj := range objs {
		state, err := c.state(obj)
		if err != nil {
			ch <- prometheus.NewInvalidMetric(endpointsDesc, err)
			return
		}
		states[state]++
		if state != endpointManaged {
			continue
		}
		for _, ep := range obj.Spec.Endpoints {
			if ep != nil {
				records[ep.RecordType]++
			}
		}
	}
	for _, s := range endpointStates {
		ch <- prometheus.MustNewConstMetric(endpointsDesc, prometheus.GaugeValue, float64(states[s]), s)
	}
	for _, t := range recordTypes {
		ch <- prometheus.MustNewConstMetric(recordsDesc, prometheus.GaugeValue, float64(records[t]), t)
	}
}

func (c *endpointCollector) state(obj *dnsv1alpha1.DNSEndpoint) (string, error) {
	own := dns.Foreign
	if vmName, ok := dns.VMNameForObject(obj.Name); ok {
		var live types.UID
		vm, err := c.vms.Get(obj.Namespace, vmName)
		switch {
		case err == nil:
			live = vm.UID
		case !apierrors.IsNotFound(err):
			return "", err
		}
		own = dns.Classify(obj, vmName, live)
	}
	switch {
	case own == dns.Ours:
		return endpointManaged, nil
	case own == dns.Stale:
		return endpointStale, nil
	case len(obj.OwnerReferences) == 0:
		return endpointOrphaned, nil
	}
	return endpointForeign, nil
}
