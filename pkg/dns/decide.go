package dns

import (
	"fmt"
	"net/netip"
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

// pass is what the steps of Decide learn about one VM, in order.
type pass struct {
	cfg Config
	in  Inputs
	own Ownership // step 1

	fqdn      string       // step 3
	v4, v6    []netip.Addr // step 5
	unsourced []string     // step 5

	claimDetail string // step 7: the other claimants, for the log
	keeping     bool   // step 7: we already publish the name and keep it
}

// step returns done == true when its Result is final.
type step func(p *pass) (res Result, done bool)

// steps is the evaluation order of docs/design.md §6.2, from step 2 to 7. Step 1 is the Classify in Decide and
// step 8, which nothing can cut short, is publish.
var steps = []step{
	stepInactive,  // 2
	stepName,      // 3
	stepOwnership, // 4
	stepAddresses, // 5 and 6
	stepConflict,  // 7
}

// Decide is the single decision point: the same input always gives the same result.
func Decide(cfg Config, in Inputs) Result {
	p := &pass{cfg: cfg, in: in, own: Classify(in.Current, in.VM.Name, in.VM.UID)}
	for _, s := range steps {
		if res, done := s(p); done {
			return res
		}
	}
	return p.publish()
}

// release is the result when nothing should be published: delete what is ours, leave anything else alone.
func (p *pass) release(state State, w *Warning, detail string) Result {
	action := None
	if p.own == Ours {
		action = Delete
	}
	return Result{Action: action, State: state, Warning: w, Detail: detail}
}

// stepInactive: a VM that is deleted or did not opt in wants no record.
func stepInactive(p *pass) (Result, bool) {
	vm := p.in.VM
	if vm.DeletionTimestamp == nil && OptedIn(vm) {
		return Result{}, false
	}
	// With --cascade=orphan the GC strips our ownerRef right after, as the deleter asked. Deleting first would
	// race it and defeat the orphaning.
	if vm.DeletionTimestamp != nil && slices.Contains(vm.Finalizers, metav1.FinalizerOrphanDependents) {
		return Result{Detail: "VM is being deleted with orphan dependents"}, true
	}
	return p.release("", nil, "VM is deleted or not opted in"), true
}

// stepName: a VM name that is not a DNS label cannot be published, and is never sanitized.
func stepName(p *pass) (Result, bool) {
	fqdn, err := FQDN(p.cfg, p.in.VM)
	if err != nil {
		return p.release(InvalidName, &Warning{Reason: ReasonDNSNameInvalid, Message: err.Error()}, err.Error()), true
	}
	p.fqdn = fqdn
	return Result{}, false
}

// stepOwnership: never touch what is not ours, and leave a stale object to the GC.
func stepOwnership(p *pass) (Result, bool) {
	switch p.own {
	case Foreign:
		return Result{
			State: NotOwned,
			Warning: &Warning{
				Reason:  ReasonDNSEndpointNotOwned,
				Message: fmt.Sprintf("DNSEndpoint %s exists and is not managed by %s", ObjectName(p.in.VM.Name), ManagedValue),
			},
			Detail: "object exists and is not ours",
		}, true
	case Stale:
		return Result{State: Waiting, Detail: "object belongs to an earlier VM, waiting for the GC"}, true
	}
	return Result{}, false
}

// stepAddresses: no address means no record, and the N17 rule decides what to say about it.
func stepAddresses(p *pass) (Result, bool) {
	p.v4, p.v6, p.unsourced = Addresses(p.cfg, p.in)
	if len(p.v4)+len(p.v6) > 0 {
		return Result{}, false
	}
	return p.noAddress(), true
}

// stepConflict implements C3, never take and never release (docs/design.md §7.3).
func stepConflict(p *pass) (Result, bool) {
	if len(p.in.Claimants) == 0 {
		return Result{}, false
	}
	p.claimDetail = "also published by " + claimantList(p.in.Claimants)
	if p.own == Ours && slices.Contains(FQDNsOf(p.in.Current), p.fqdn) {
		p.keeping = true
		return Result{}, false
	}
	res := p.release(NameConflict, conflictWarning(p.fqdn, "not published"), p.claimDetail)
	res.RequeueAfter = p.cfg.ConflictRecheck
	return res, true
}

// publish is step 8. The desired object always carries label and ownerRef, so Create needs no second call.
func (p *pass) publish() Result {
	vm := p.in.VM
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
			Spec: dnsv1alpha1.DNSEndpointSpec{Endpoints: Endpoints(p.fqdn, p.cfg.TTL, p.v4, p.v6)},
		},
	}
	switch {
	case p.own == Absent:
		res.Action = Create
	case !equality.Semantic.DeepEqual(res.Desired.Spec, p.in.Current.Spec):
		res.Action = Update
	default:
		res.Desired = nil // Desired is only for Create and Update
	}
	if p.keeping {
		res.State = NameConflict
		res.Warning = conflictWarning(p.fqdn, "kept")
		res.Detail = p.claimDetail
		res.RequeueAfter = p.cfg.ConflictRecheck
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

// noAddress is the N17 table of docs/design.md §10.3: the first row that matches wins.
func (p *pass) noAddress() Result {
	grace := p.cfg.AgentGrace
	vmi := p.in.VMI
	switch {
	case len(p.unsourced) == 0: // Addresses lists every eligible NIC it found no address for
		w := &Warning{Reason: ReasonNoIPSource, Message: "no interface on a VM network"}
		return p.release(NoIPSource, w, "no Multus interface")
	case vmi == nil || vmi.DeletionTimestamp != nil || vmi.Status.Phase != kubevirtv1.Running:
		return p.release(Waiting, nil, "VMI is not running")
	case agentConnected(vmi):
		return p.release(Waiting, nil, "guest agent connected, no address yet")
	case vmi.Status.GuestOSInfo.Name != "":
		// Only an agent fills guestOSInfo and nothing empties it, so this VMI has seen one: a reboot in the guest.
		return p.release(Waiting, nil, "guest agent seen before, reconnecting")
	}
	elapsed := max(p.in.Now.Sub(runningSince(vmi)), 0)
	if elapsed < grace {
		res := p.release(Waiting, nil, "waiting for the guest agent")
		res.RequeueAfter = grace - elapsed
		return res
	}
	w := &Warning{
		Reason: ReasonNoIPSource,
		Message: fmt.Sprintf("interfaces %s have no IP source: no Managed DHCP, no Kube-OVN IP, no guest agent",
			strings.Join(p.unsourced, ", ")),
	}
	return p.release(NoIPSource, w, "guest agent never connected")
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
