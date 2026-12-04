package dns

import (
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	kubevirtv1 "kubevirt.io/api/core/v1"
)

// The ExternalDNS TXT registry names the ownership record of a name "<type>-<name>", "aaaa-" at most. When that
// is not a valid DNS name the record has no owner, and ExternalDNS never updates or deletes it. So the VM name,
// which is the first label, and the FQDN leave that room below the DNS limits of 63 and 253.
const (
	maxNameLength = 63 - len("aaaa-")
	maxFQDNLength = 253 - len("aaaa-")
	maxZoneLength = maxFQDNLength - len("a.b.")
)

// OptedIn reports whether the VM asked for a record.
func OptedIn(vm *kubevirtv1.VirtualMachine) bool {
	return vm.Labels[OptInLabel] == "true"
}

// NormalizeZone lowercases the zone, drops one trailing dot and checks that every label is a DNS-1123 label and
// that the ExternalDNS planner keeps the zone as it is.
func NormalizeZone(zone string) (string, error) {
	// Check ASCII before lowercasing: strings.ToLower maps U+212A (Kelvin sign) to "k".
	if !isASCII(zone) {
		return "", fmt.Errorf("zone %q must be ASCII", zone)
	}
	z := strings.TrimSuffix(strings.ToLower(zone), ".")
	if z == "" {
		return "", errors.New("zone must not be empty")
	}
	// Leave room for the shortest record, "a.b.<zone>"; a longer zone would make every VM invalid_name.
	if len(z) > maxZoneLength {
		return "", fmt.Errorf("zone %q is longer than %d characters", zone, maxZoneLength)
	}
	for _, label := range strings.Split(z, ".") {
		if errs := validation.IsDNS1123Label(label); len(errs) > 0 {
			return "", fmt.Errorf("zone %q has an invalid label %q: %s", zone, label, strings.Join(errs, "; "))
		}
	}
	// FQDN would reject every name in a zone that the planner reads as other text.
	if n, _ := plannerIDNA.ToASCII(z); n != z {
		return "", fmt.Errorf("zone %q is not a valid IDNA name: ExternalDNS would read it as %q", zone, n)
	}
	return z, nil
}

// FQDN returns <name>.<namespace>.<zone>. cfg.Zone must already be normalized.
// The namespace is a DNS label by Kubernetes validation; only the VM name needs checking.
func FQDN(cfg Config, vm *kubevirtv1.VirtualMachine) (string, error) {
	if errs := validation.IsDNS1123Label(vm.Name); len(errs) > 0 {
		return "", fmt.Errorf("VM name %q is not a DNS-1123 label: %s", vm.Name, strings.Join(errs, "; "))
	}
	if len(vm.Name) > maxNameLength {
		return "", fmt.Errorf("VM name %q is %d characters long, the limit is %d", vm.Name, len(vm.Name), maxNameLength)
	}
	fqdn := vm.Name + "." + vm.Namespace + "." + cfg.Zone
	if len(fqdn) > maxFQDNLength {
		return "", fmt.Errorf("FQDN %q is %d characters long, the limit is %d", fqdn, len(fqdn), maxFQDNLength)
	}
	// The planner decodes an xn-- label that is not valid IDNA into other text, which FQDNsOf would not match.
	if n, _ := plannerIDNA.ToASCII(fqdn); n != fqdn {
		return "", fmt.Errorf("FQDN %q is not a valid IDNA name: ExternalDNS would read it as %q", fqdn, n)
	}
	return fqdn, nil
}

// VMKeyForFQDN returns the only VM that can own fqdn under zone. It is strict: uppercase, a trailing dot or any shape
// other than <name>.<namespace>.<zone> is not ok. It skips the IDNA check of FQDN because its input, FQDNsOf output,
// is already mapped the way the planner maps it.
func VMKeyForFQDN(zone, fqdn string) (namespace, name string, ok bool) {
	rest, found := strings.CutSuffix(fqdn, "."+zone)
	if !found || len(fqdn) > maxFQDNLength {
		return "", "", false
	}
	name, namespace, found = strings.Cut(rest, ".")
	if !found || len(name) > maxNameLength || len(validation.IsDNS1123Label(name)) > 0 ||
		len(validation.IsDNS1123Label(namespace)) > 0 {
		return "", "", false
	}
	return namespace, name, true
}

// ObjectName is the name of the DNSEndpoint written for a VM.
func ObjectName(vmName string) string {
	return ObjectPrefix + vmName
}

// VMNameForObject is the inverse of ObjectName.
func VMNameForObject(objectName string) (vmName string, ok bool) {
	vmName, ok = strings.CutPrefix(objectName, ObjectPrefix)
	if !ok || vmName == "" {
		return "", false
	}
	return vmName, true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
