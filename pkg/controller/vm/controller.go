// Package vm is the I/O shell around pkg/dns: it reads the caches, asks dns.Decide what to write and writes it.
package vm

import (
	"context"
	"time"

	"github.com/rancher/wrangler/v3/pkg/relatedresource"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/config"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	ctldnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/externaldns.k8s.io/v1alpha1"
	ctlkubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/kubeovn.io/v1"
	ctlkubevirtv1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/kubevirt.io/v1"
	ctlnetworkv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/network.harvesterhci.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/metrics"
)

const (
	controllerName = "vm-dns-controller"

	indexIPByVM         = "vmdns.kubeovn.ip.byVM"
	indexEndpointByFQDN = "vmdns.dnsendpoint.byFQDN"

	agentGrace      = 5 * time.Minute
	conflictRecheck = 5 * time.Minute
)

type Handler struct {
	cfg       dns.Config
	vms       ctlkubevirtv1.VirtualMachineController // only for EnqueueAfter
	vmis      ctlkubevirtv1.VirtualMachineInstanceCache
	netcfgs   ctlnetworkv1alpha1.VirtualMachineNetworkConfigCache // nil if the CRD is not served
	ovnIPs    ctlkubeovnv1.IPCache                                // nil if the CRD is not served
	endpoints ctldnsv1alpha1.DNSEndpointClient
	epCache   ctldnsv1alpha1.DNSEndpointCache
	recorder  record.EventRecorder
	metrics   *metrics.Metrics
	now       func() time.Time
}

func Register(ctx context.Context, m *config.Management) error {
	vms := m.KubeVirtFactory.Kubevirt().V1().VirtualMachine()
	vmis := m.KubeVirtFactory.Kubevirt().V1().VirtualMachineInstance()
	eps := m.DNSFactory.Externaldns().V1alpha1().DNSEndpoint()

	h := &Handler{
		cfg: dns.Config{
			Zone:            m.Options.Zone,
			TTL:             m.Options.RecordTTL,
			StaticIPSource:  m.Options.StaticIPSource,
			AgentGrace:      agentGrace,
			ConflictRecheck: conflictRecheck,
		},
		vms:       vms,
		vmis:      vmis.Cache(),
		endpoints: eps,
		epCache:   eps.Cache(),
		recorder:  m.NewRecorder(controllerName, "", ""), // empty namespace: events land in the VM's namespace
		metrics:   m.Metrics,
		now:       time.Now,
	}
	h.epCache.AddIndexer(indexEndpointByFQDN, endpointByFQDN)

	// One Watch per type: it hands the same resolver to every controller it watches, and a resolver called with
	// obj == nil cannot tell which type the key came from.
	relatedresource.Watch(ctx, "vm-dns-from-vmi", h.resolveByName, vms, vmis)
	if m.APIs.VMNetCfg {
		netcfgs := m.NetworkFactory.Network().V1alpha1().VirtualMachineNetworkConfig()
		h.netcfgs = netcfgs.Cache()
		relatedresource.Watch(ctx, "vm-dns-from-vmnetcfg", h.resolveByName, vms, netcfgs)
	}
	if m.APIs.KubeOVNIP {
		ips := m.KubeOVNFactory.Kubeovn().V1().IP()
		h.ovnIPs = ips.Cache()
		h.ovnIPs.AddIndexer(indexIPByVM, ipByVM)
		relatedresource.Watch(ctx, "vm-dns-from-ip", h.resolveIP, vms, ips)
	}
	relatedresource.Watch(ctx, "vm-dns-from-dnsendpoint", h.resolveEndpoint, vms, eps)

	vms.OnChange(ctx, controllerName, h.OnChange)
	return nil
}

func (h *Handler) OnChange(key string, vm *kubevirtv1.VirtualMachine) (*kubevirtv1.VirtualMachine, error) {
	if vm == nil {
		// The GC deletes vm-<name> through the ownerRef, and no other VM can want that FQDN.
		h.metrics.Forget(key)
		return nil, nil
	}
	// An invalid name has no FQDN, and Decide reports why.
	fqdn, _ := dns.FQDN(h.cfg, vm)
	in, err := h.inputs(vm, fqdn)
	if err != nil {
		return nil, err
	}
	res := dns.Decide(h.cfg, in)
	logger := logrus.WithFields(logrus.Fields{"vm": key, "fqdn": fqdn, "action": metrics.Verb(res.Action)})
	res, err = h.apply(logger, in.Current, res)
	if err != nil {
		return nil, err
	}

	emit := h.metrics.Report(key, res.State, res.Warning)
	logger = logger.WithField("state", res.State)
	switch {
	case emit && res.Detail != "":
		// The event must not name objects of other namespaces. The log, which only admins read, does, and at info
		// level only with the event, so a stable problem does not repeat on every pass.
		logger.Info(res.Detail)
	case res.Detail != "":
		logger.Debug(res.Detail)
	case res.Action == dns.None:
		logger.Debug("nothing to write")
	}
	if emit {
		h.recorder.Event(vm, corev1.EventTypeWarning, res.Warning.Reason, res.Warning.Message)
	}
	h.metrics.Success(h.now())
	if res.RequeueAfter > 0 {
		h.vms.EnqueueAfter(vm.Namespace, vm.Name, res.RequeueAfter)
	}
	return nil, nil
}

// inputs reads caches only. A cache error other than NotFound is transient. fqdn is the VM's, or "" if its
// name has none.
func (h *Handler) inputs(vm *kubevirtv1.VirtualMachine, fqdn string) (dns.Inputs, error) {
	in := dns.Inputs{VM: vm, Now: h.now()}
	var err error

	if in.Current, err = h.epCache.Get(vm.Namespace, dns.ObjectName(vm.Name)); err != nil {
		if !apierrors.IsNotFound(err) {
			return dns.Inputs{}, err
		}
		in.Current = nil
	}
	if in.VMI, err = h.vmis.Get(vm.Namespace, vm.Name); err != nil {
		if !apierrors.IsNotFound(err) {
			return dns.Inputs{}, err
		}
		in.VMI = nil
	}
	if h.netcfgs != nil {
		if in.NetCfg, err = h.netcfgs.Get(vm.Namespace, vm.Name); err != nil {
			if !apierrors.IsNotFound(err) {
				return dns.Inputs{}, err
			}
			in.NetCfg = nil
		}
	}
	if h.ovnIPs != nil {
		if in.OVNIPs, err = h.ovnIPs.GetByIndex(indexIPByVM, vm.Namespace+"/"+vm.Name); err != nil {
			return dns.Inputs{}, err
		}
	}
	if fqdn != "" {
		claimants, err := h.epCache.GetByIndex(indexEndpointByFQDN, fqdn)
		if err != nil {
			return dns.Inputs{}, err
		}
		for _, c := range claimants {
			if in.Current == nil || c.Namespace != in.Current.Namespace || c.Name != in.Current.Name {
				in.Claimants = append(in.Claimants, c)
			}
		}
	}
	return in, nil
}

// apply executes res.Action. It returns an error only if it is transient; on a terminal one it adjusts
// State and Warning. It counts an error only when it needs attention: stale-cache results (AlreadyExists on
// Create, 409 or NotFound on Update, 409 on Delete) are optimistic concurrency working and the retry fixes them.
func (h *Handler) apply(logger *logrus.Entry, cur *dnsv1alpha1.DNSEndpoint, res dns.Result) (dns.Result, error) {
	var err error
	switch res.Action {
	case dns.None:
		return res, nil
	case dns.Create:
		_, err = h.endpoints.Create(res.Desired)
	case dns.Update:
		upd := cur.DeepCopy()
		upd.Spec = res.Desired.Spec
		_, err = h.endpoints.Update(upd)
	case dns.Delete:
		uid, rv := cur.UID, cur.ResourceVersion
		err = h.endpoints.Delete(cur.Namespace, cur.Name, &metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv},
		})
	}

	switch {
	case err == nil:
		h.metrics.Write(res.Action)
		logger.WithField("state", res.State).Info("wrote DNSEndpoint")
	case res.Action == dns.Delete && apierrors.IsNotFound(err):
		return res, nil
	case staleCache(res.Action, err):
		return res, err
	case res.Action == dns.Create && apierrors.IsForbidden(err) && apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause):
		// One per VM of a namespace being deleted, and expected: debug, as client-go's own recorder does.
		res.State, res.Warning = dns.Waiting, nil
		logger.WithError(err).WithField("state", res.State).Debug("namespace is terminating, not creating DNSEndpoint")
	case res.Action != dns.Delete && apierrors.IsInvalid(err):
		// Our output and the installed CRD disagree, and retrying cannot fix that.
		h.metrics.Error()
		res.State = dns.Rejected
		res.Warning = &dns.Warning{Reason: dns.ReasonDNSEndpointRejected, Message: err.Error()}
		logger.WithError(err).WithField("state", res.State).Error("DNSEndpoint rejected by the apiserver")
	default:
		h.metrics.Error()
		return res, err
	}
	return res, nil
}

func staleCache(action dns.Action, err error) bool {
	switch action {
	case dns.Create:
		return apierrors.IsAlreadyExists(err)
	case dns.Update:
		return apierrors.IsConflict(err) || apierrors.IsNotFound(err)
	case dns.Delete:
		return apierrors.IsConflict(err)
	}
	return false
}
