// Package dns is the pure core of the VM DNS controller: it turns the objects the shell read from its caches
// into one decision. It has no clients, caches, clock, logs or randomness.
package dns

import (
	"time"

	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	networkv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/network.harvesterhci.io/v1alpha1"
)

const (
	OptInLabel               = "dns.harvesterhci.io/register"   // "true" on the VirtualMachine
	ManagedLabel             = "dns.harvesterhci.io/managed-by" // on every DNSEndpoint we write
	ManagedValue             = "vm-dns-controller"
	ObjectPrefix             = "vm-"
	MACAnnotation            = "harvesterhci.io/mac-address" // JSON nic->mac, written by core
	StaticIPAnnotationPrefix = "static-ip.harvesterhci.io/"
)

// Reasons of the Warning events. The shell uses ReasonDNSEndpointRejected, which only it can raise.
const (
	ReasonDNSNameInvalid      = "DNSNameInvalid"
	ReasonDNSEndpointNotOwned = "DNSEndpointNotOwned"
	ReasonDNSNameConflict     = "DNSNameConflict"
	ReasonNoIPSource          = "NoIPSource"
	ReasonDNSEndpointRejected = "DNSEndpointRejected"
)

type Config struct {
	Zone            string        // lowercase, no trailing dot; validated with NormalizeZone at startup
	TTL             int64         // seconds; always written
	StaticIPSource  bool          // enables source 4
	AgentGrace      time.Duration // N17: how long AgentConnected may be missing with the VMI in Running
	ConflictRecheck time.Duration // how often to look again at whether a foreign claim blocks or shares the name
}

type Inputs struct {
	VM        *kubevirtv1.VirtualMachine                   // never nil
	VMI       *kubevirtv1.VirtualMachineInstance           // nil if the VM is stopped
	NetCfg    *networkv1alpha1.VirtualMachineNetworkConfig // nil if it does not exist or if the CRD is not served
	OVNIPs    []*kubeovnv1.IP                              // IPs whose spec.namespace/spec.podName is this VM
	Current   *dnsv1alpha1.DNSEndpoint                     // the vm-<name> object in the namespace, whoever owns it
	Claimants []*dnsv1alpha1.DNSEndpoint                   // other DNSEndpoints with ManagedLabel that publish this FQDN
	Now       time.Time
}

type Action int

const (
	None   Action = iota
	Create        // label + ownerRef in the same call
	Update        // spec only, on a DeepCopy of Current
	Delete        // with UID and resourceVersion preconditions
)

type State string // feeds vmdns_vms{state}; "" = not counted

const (
	Published    State = "published"
	Waiting      State = "waiting"      // no IP and nothing to warn about (stopped, starting, Stale)
	NoIPSource   State = "no_ip_source" // N17, or no NIC on a VM network
	InvalidName  State = "invalid_name"
	NameConflict State = "name_conflict" // another DNSEndpoint with our label publishes the FQDN
	NotOwned     State = "not_owned"     // vm-<name> exists and is not ours
	Rejected     State = "rejected"      // the apiserver answered 422; only the shell sets it (docs/design.md §6.5)
)

type Warning struct{ Reason, Message string } // Message never names another namespace or another object

type Result struct {
	Action       Action
	Desired      *dnsv1alpha1.DNSEndpoint // for Create and Update
	State        State
	Warning      *Warning
	Detail       string        // log only; may name other claimants
	RequeueAfter time.Duration // 0 = rely on the watches
}
