package dns

import (
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
)

// Decide is the single decision point: the same input always gives the same result. It follows the evaluation
// order of docs/design.md §6.2.
func Decide(cfg Config, in Inputs) Result {
	vm := in.VM
	own := Classify(in.Current, vm.Name, vm.UID)

	// A VM that is deleted or did not opt in wants no record.
	if vm.DeletionTimestamp != nil || !OptedIn(vm) {
		// With --cascade=orphan the GC strips our ownerRef right after, as the deleter asked. Deleting first would
		// race it and defeat the orphaning.
		if vm.DeletionTimestamp != nil && slices.Contains(vm.Finalizers, metav1.FinalizerOrphanDependents) {
			return Result{Detail: "VM is being deleted with orphan dependents"}
		}
		return release(own, "", nil, "VM is deleted or not opted in")
	}

	// A name FQDN rejects is never sanitized: not a DNS label, too long for the TXT registry, or read as other text.
	fqdn, err := FQDN(cfg, vm)
	if err != nil {
		return release(own, InvalidName, &Warning{Reason: ReasonDNSNameInvalid, Message: err.Error()}, err.Error())
	}

	// Never touch what is not ours, and leave a stale object to the GC.
	switch own {
	case Foreign:
		return Result{
			State: NotOwned,
			Warning: &Warning{
				Reason:  ReasonDNSEndpointNotOwned,
				Message: fmt.Sprintf("DNSEndpoint %s exists and is not managed by %s", ObjectName(vm.Name), ManagedValue),
			},
			Detail: "object exists and is not ours",
		}
	case Stale:
		return Result{State: Waiting, Detail: "object belongs to an earlier VM, waiting for the GC"}
	}

	v4, v6, unsourced := Addresses(cfg, in)
	if len(v4)+len(v6) == 0 {
		return noAddress(cfg, in, own, unsourced)
	}
	if len(in.Claimants) == 0 {
		return publish(in, own, Endpoints(fqdn, cfg.TTL, v4, v6))
	}

	// Another DNSEndpoint publishes the name too: never take it and never release it (docs/design.md §7.3).
	detail := "also published by " + claimantList(in.Claimants)
	if own != Ours || !slices.Contains(FQDNsOf(in.Current), fqdn) {
		res := release(own, NameConflict, conflictWarning(fqdn, "not published"), detail)
		res.RequeueAfter = cfg.ConflictRecheck
		return res
	}
	res := publish(in, own, Endpoints(fqdn, cfg.TTL, v4, v6))
	res.State = NameConflict
	res.Warning = conflictWarning(fqdn, "kept")
	res.Detail = detail
	res.RequeueAfter = cfg.ConflictRecheck
	return res
}

// release is the result when nothing should be published: delete what is ours, leave anything else alone.
func release(own Ownership, state State, w *Warning, detail string) Result {
	action := None
	if own == Ours {
		action = Delete
	}
	return Result{Action: action, State: state, Warning: w, Detail: detail}
}

// publish writes eps. The desired object always carries label and ownerRef, so Create needs no second call.
func publish(in Inputs, own Ownership, eps []*dnsv1alpha1.Endpoint) Result {
	vm := in.VM
	res := Result{
		State: Published,
		Desired: &dnsv1alpha1.DNSEndpoint{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ObjectName(vm.Name),
				Namespace: vm.Namespace,
				Labels:    map[string]string{ManagedLabel: ManagedValue},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: kubevirtv1.GroupVersion.String(),
					Kind:       kubevirtv1.VirtualMachineGroupVersionKind.Kind,
					Name:       vm.Name,
					UID:        vm.UID,
					Controller: ptr.To(true),
				}},
			},
			Spec: dnsv1alpha1.DNSEndpointSpec{Endpoints: eps},
		},
	}
	switch {
	case own == Absent:
		res.Action = Create
	case !equality.Semantic.DeepEqual(res.Desired.Spec, in.Current.Spec):
		res.Action = Update
	default:
		res.Desired = nil // Desired is only for Create and Update
	}
	return res
}

func conflictWarning(fqdn, outcome string) *Warning {
	return &Warning{
		Reason:  ReasonDNSNameConflict,
		Message: fmt.Sprintf("%s is also published by another DNSEndpoint; %s", fqdn, outcome),
	}
}

// claimantList names the other claimants for the log. It is the only place that may name another namespace.
func claimantList(claimants []*dnsv1alpha1.DNSEndpoint) string {
	names := make([]string, 0, len(claimants))
	for _, c := range claimants {
		if c != nil {
			names = append(names, fmt.Sprintf("%s/%s (uid %s)", c.Namespace, c.Name, c.UID))
		}
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// noAddress decides what to say about a VM without addresses, by the table of docs/design.md §10.3: the first row
// that matches wins. unsourced lists every eligible NIC that Addresses found no address for.
func noAddress(cfg Config, in Inputs, own Ownership, unsourced []string) Result {
	vmi := in.VMI
	switch {
	case len(unsourced) == 0:
		w := &Warning{Reason: ReasonNoIPSource, Message: "no interface on a VM network"}
		return release(own, NoIPSource, w, "no Multus interface")
	case vmi == nil || vmi.DeletionTimestamp != nil || vmi.Status.Phase != kubevirtv1.Running:
		return release(own, Waiting, nil, "VMI is not running")
	case agentConnected(vmi):
		return release(own, Waiting, nil, "guest agent connected, no address yet")
	case vmi.Status.GuestOSInfo.Name != "":
		// Only an agent fills guestOSInfo and nothing empties it, so this VMI has seen one: a reboot in the guest.
		return release(own, Waiting, nil, "guest agent seen before, reconnecting")
	}
	elapsed := max(in.Now.Sub(runningSince(vmi)), 0)
	if elapsed < cfg.AgentGrace {
		res := release(own, Waiting, nil, "waiting for the guest agent")
		res.RequeueAfter = cfg.AgentGrace - elapsed
		return res
	}
	w := &Warning{
		Reason: ReasonNoIPSource,
		Message: fmt.Sprintf("interfaces %s have no IP source: no Managed DHCP, no Kube-OVN IP, no guest agent",
			strings.Join(unsourced, ", ")),
	}
	return release(own, NoIPSource, w, "guest agent never connected")
}

func agentConnected(vmi *kubevirtv1.VirtualMachineInstance) bool {
	return slices.ContainsFunc(vmi.Status.Conditions, func(c kubevirtv1.VirtualMachineInstanceCondition) bool {
		return c.Type == kubevirtv1.VirtualMachineInstanceAgentConnected && c.Status == corev1.ConditionTrue
	})
}

// runningSince is when the VMI entered Running, or its creation if the status has no such entry. Without the
// fallback the elapsed time would be infinite.
func runningSince(vmi *kubevirtv1.VirtualMachineInstance) time.Time {
	var since time.Time
	for _, t := range vmi.Status.PhaseTransitionTimestamps {
		if t.Phase == kubevirtv1.Running && t.PhaseTransitionTimestamp.After(since) {
			since = t.PhaseTransitionTimestamp.Time
		}
	}
	if since.IsZero() {
		return vmi.CreationTimestamp.Time
	}
	return since
}
