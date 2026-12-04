package dns_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubevirtv1 "kubevirt.io/api/core/v1"

	"github.com/gusraggio/vm-dns-controller/pkg/dns"
)

func label(n int) string { return strings.Repeat("a", n) }

// zoneOfLength builds a valid zone of exactly n characters (n >= 3) out of labels of at most 63.
func zoneOfLength(n int) string {
	var labels []string
	for n > 0 {
		l := min(n, 63)
		if n-l == 1 { // never leave a lone dot
			l--
		}
		labels = append(labels, label(l))
		n -= l + 1
	}
	return strings.Join(labels, ".")
}

func TestNormalizeZone(t *testing.T) {
	tests := []struct {
		name    string
		zone    string
		want    string
		wantErr string
	}{
		{name: "valid", zone: "vms.dc1.example.com", want: "vms.dc1.example.com"},
		{name: "single label", zone: "local", want: "local"},
		{name: "trailing dot", zone: "vms.example.com.", want: "vms.example.com"},
		{name: "uppercase", zone: "VMs.Example.COM", want: "vms.example.com"},
		{name: "numeric first character", zone: "1.example.com", want: "1.example.com"},
		{name: "hyphen inside a label", zone: "my-vms.example.com", want: "my-vms.example.com"},
		{name: "label of 63", zone: label(63) + ".com", want: label(63) + ".com"},
		{name: "244 characters", zone: zoneOfLength(244), want: zoneOfLength(244)},
		{name: "empty", zone: "", wantErr: "must not be empty"},
		{name: "only a dot", zone: ".", wantErr: "must not be empty"},
		{name: "label of 64", zone: label(64) + ".com", wantErr: "invalid label"},
		{name: "245 characters", zone: zoneOfLength(245), wantErr: "longer than 244"},
		{name: "two trailing dots", zone: "example.com..", wantErr: "invalid label"},
		{name: "empty label", zone: "vms..example.com", wantErr: "invalid label"},
		{name: "leading dot", zone: ".example.com", wantErr: "invalid label"},
		{name: "underscore", zone: "_vms.example.com", wantErr: "invalid label"},
		{name: "wildcard", zone: "*.example.com", wantErr: "invalid label"},
		{name: "leading hyphen", zone: "-vms.example.com", wantErr: "invalid label"},
		{name: "trailing hyphen", zone: "vms-.example.com", wantErr: "invalid label"},
		{name: "space", zone: "vms .example.com", wantErr: "invalid label"},
		{name: "non-ASCII", zone: "vmé.example.com", wantErr: "must be ASCII"},
		// strings.ToLower("K") is "k": a lowercase pass first would turn this into a valid zone.
		{name: "Kelvin sign", zone: "vmsK.example.com", wantErr: "must be ASCII"},
		// A DNS-1123 label, but not valid IDNA: FQDN would reject every name in the zone.
		{name: "xn-- label that is not valid IDNA", zone: "xn--h09b.example.com", wantErr: "not a valid IDNA name"},
		{name: "xn-- label that is valid IDNA", zone: "xn--mnchen-3ya.example.com", want: "xn--mnchen-3ya.example.com"},
		// ToASCII reports "--" in positions 3 and 4 as an error, but returns the name unchanged.
		{name: "double hyphen", zone: "vm--01.example.com", want: "vm--01.example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := dns.NormalizeZone(tt.zone)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFQDN(t *testing.T) {
	zone := "vms.example.com"
	tests := []struct {
		name    string
		vmName  string
		ns      string
		zone    string
		want    string
		wantErr string
	}{
		{name: "valid", vmName: "web01", ns: "prod", zone: zone, want: "web01.prod.vms.example.com"},
		{name: "numeric first character", vmName: "1web", ns: "prod", zone: zone, want: "1web.prod.vms.example.com"},
		{name: "hyphen inside", vmName: "web-01", ns: "prod", zone: zone, want: "web-01.prod.vms.example.com"},
		// The TXT registry record of a name of 59 would be "aaaa-" plus 59 characters, over the 63 of a label.
		{name: "name of 58", vmName: label(58), ns: "prod", zone: zone, want: label(58) + ".prod.vms.example.com"},
		{name: "name of 59", vmName: label(59), ns: "prod", zone: zone, wantErr: "limit is 58"},
		{name: "FQDN of 248", vmName: "a", ns: "b", zone: zoneOfLength(244), want: "a.b." + zoneOfLength(244)},
		{name: "label of 64", vmName: label(64), ns: "prod", zone: zone, wantErr: "not a DNS-1123 label"},
		{name: "FQDN of 249", vmName: "a", ns: "b", zone: zoneOfLength(245), wantErr: "limit is 248"},
		{name: "name with a dot", vmName: "web.01", ns: "prod", zone: zone, wantErr: "not a DNS-1123 label"},
		{name: "underscore", vmName: "web_01", ns: "prod", zone: zone, wantErr: "not a DNS-1123 label"},
		{name: "wildcard", vmName: "*", ns: "prod", zone: zone, wantErr: "not a DNS-1123 label"},
		{name: "non-ASCII", vmName: "wéb", ns: "prod", zone: zone, wantErr: "not a DNS-1123 label"},
		{name: "uppercase", vmName: "Web01", ns: "prod", zone: zone, wantErr: "not a DNS-1123 label"},
		{name: "leading hyphen", vmName: "-web", ns: "prod", zone: zone, wantErr: "not a DNS-1123 label"},
		{name: "empty", vmName: "", ns: "prod", zone: zone, wantErr: "not a DNS-1123 label"},
		// A DNS-1123 label, but not valid IDNA: the planner would compare it as U+FFFD, not as our name.
		{name: "xn-- label that is not valid IDNA", vmName: "xn--h09b", ns: "prod", zone: zone, wantErr: "not a valid IDNA name"},
		{name: "xn-- label that is valid IDNA", vmName: "xn--mnchen-3ya", ns: "prod", zone: zone, want: "xn--mnchen-3ya.prod.vms.example.com"},
		// ToASCII reports "--" in positions 3 and 4 as an error, but returns the name unchanged.
		{name: "double hyphen", vmName: "vm--01", ns: "prod", zone: zone, want: "vm--01.prod.vms.example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vm := &kubevirtv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: tt.vmName, Namespace: tt.ns}}
			got, err := dns.FQDN(dns.Config{Zone: tt.zone}, vm)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestVMKeyForFQDN(t *testing.T) {
	zone := "vms.example.com"
	tests := []struct {
		name          string
		zone          string
		fqdn          string
		wantNamespace string
		wantName      string
		wantOK        bool
	}{
		{name: "valid", zone: zone, fqdn: "web01.prod.vms.example.com", wantNamespace: "prod", wantName: "web01", wantOK: true},
		{name: "another zone", zone: zone, fqdn: "web01.prod.other.example.com"},
		{name: "zone is a parent of ours", zone: zone, fqdn: "web01.prod.example.com"},
		{name: "zone suffix without a label boundary", zone: zone, fqdn: "web01.prod.xvms.example.com"},
		{name: "zone only", zone: zone, fqdn: "vms.example.com"},
		{name: "one label", zone: zone, fqdn: "web01.vms.example.com"},
		{name: "three labels", zone: zone, fqdn: "a.web01.prod.vms.example.com"},
		{name: "invalid name label", zone: zone, fqdn: "we_b.prod.vms.example.com"},
		{name: "invalid namespace label", zone: zone, fqdn: "web01.pr_od.vms.example.com"},
		{name: "empty name label", zone: zone, fqdn: ".prod.vms.example.com"},
		{name: "empty namespace label", zone: zone, fqdn: "web01..vms.example.com"},
		{name: "trailing dot", zone: zone, fqdn: "web01.prod.vms.example.com."},
		{name: "uppercase", zone: zone, fqdn: "Web01.prod.vms.example.com"},
		{name: "uppercase zone part", zone: zone, fqdn: "web01.prod.VMS.example.com"},
		{name: "longer than 248", zone: zoneOfLength(245), fqdn: "a.b." + zoneOfLength(245)},
		{name: "248 characters", zone: zoneOfLength(244), fqdn: "a.b." + zoneOfLength(244), wantNamespace: "b", wantName: "a", wantOK: true},
		{name: "name of 58", zone: zone, fqdn: label(58) + ".prod.vms.example.com", wantNamespace: "prod", wantName: label(58), wantOK: true},
		{name: "name of 59", zone: zone, fqdn: label(59) + ".prod.vms.example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns, name, ok := dns.VMKeyForFQDN(tt.zone, tt.fqdn)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantNamespace, ns)
			assert.Equal(t, tt.wantName, name)
		})
	}
}

func TestVMKeyForFQDNRoundTrip(t *testing.T) {
	cfg := dns.Config{Zone: "vms.dc1.example.com"}
	for _, key := range []struct{ ns, name string }{
		{"prod", "web01"}, {"a", "1"}, {"default", "my-vm-0"}, {label(63), label(58)}, {"prod", label(59)}, {"1", "vm"},
	} {
		t.Run(key.ns+"/"+key.name, func(t *testing.T) {
			vm := &kubevirtv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: key.ns, Name: key.name}}
			fqdn, err := dns.FQDN(cfg, vm)
			if err != nil { // a name of 59, or labels of 63 and 58 under this zone, are too long
				_, _, ok := dns.VMKeyForFQDN(cfg.Zone, key.name+"."+key.ns+"."+cfg.Zone)
				assert.False(t, ok)
				return
			}
			ns, name, ok := dns.VMKeyForFQDN(cfg.Zone, fqdn)
			require.True(t, ok)
			assert.Equal(t, key.ns, ns)
			assert.Equal(t, key.name, name)
		})
	}
}

func TestObjectName(t *testing.T) {
	for _, vmName := range []string{"web01", "vm-web", "a", label(63)} {
		t.Run(vmName, func(t *testing.T) {
			got, ok := dns.VMNameForObject(dns.ObjectName(vmName))
			assert.True(t, ok)
			assert.Equal(t, vmName, got)
		})
	}
	assert.Equal(t, "vm-web01", dns.ObjectName("web01"))
}

func TestVMNameForObject(t *testing.T) {
	tests := []struct {
		name     string
		object   string
		wantName string
		wantOK   bool
	}{
		{name: "prefixed", object: "vm-web01", wantName: "web01", wantOK: true},
		{name: "prefix twice", object: "vm-vm-web01", wantName: "vm-web01", wantOK: true},
		{name: "no prefix", object: "web01"},
		{name: "prefix without the dash", object: "vmweb01"},
		{name: "only the prefix", object: "vm-"},
		{name: "empty", object: ""},
		{name: "uppercase prefix", object: "VM-web01"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := dns.VMNameForObject(tt.object)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantName, got)
		})
	}
}

func TestOptedIn(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   bool
	}{
		{name: "true", labels: map[string]string{dns.OptInLabel: "true"}, want: true},
		{name: "false", labels: map[string]string{dns.OptInLabel: "false"}},
		{name: "other value", labels: map[string]string{dns.OptInLabel: "True"}},
		{name: "absent", labels: map[string]string{"other": "true"}},
		{name: "no labels"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vm := &kubevirtv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Labels: tt.labels}}
			assert.Equal(t, tt.want, dns.OptedIn(vm))
		})
	}
}
