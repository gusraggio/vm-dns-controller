/*
Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Types copied from sigs.k8s.io/external-dns v0.24.0 (endpoint/endpoint.go and
// endpoint/labels.go), without their methods and the unexported refObjects field.

package v1alpha1

const (
	// RecordTypeA is a RecordType enum value
	RecordTypeA = "A"
	// RecordTypeAAAA is a RecordType enum value
	RecordTypeAAAA = "AAAA"
	// RecordTypeCNAME is a RecordType enum value
	RecordTypeCNAME = "CNAME"
	// RecordTypeTXT is a RecordType enum value
	RecordTypeTXT = "TXT"
	// RecordTypeSRV is a RecordType enum value
	RecordTypeSRV = "SRV"
	// RecordTypeNS is a RecordType enum value
	RecordTypeNS = "NS"
	// RecordTypePTR is a RecordType enum value
	RecordTypePTR = "PTR"
	// RecordTypeMX is a RecordType enum value
	RecordTypeMX = "MX"
	// RecordTypeNAPTR is a RecordType enum value
	RecordTypeNAPTR = "NAPTR"
	// RecordTypeDNAME is a RecordType enum value
	RecordTypeDNAME = "DNAME"
	// RecordTypeTLSA is a RecordType enum value
	RecordTypeTLSA = "TLSA"

	// ProviderSpecificAlias indicates whether a CNAME endpoint maps to a
	// provider-native alias record (e.g. AWS ALIAS).
	ProviderSpecificAlias = "alias"

	// ProviderSpecificRecordType is the provider-specific property name used to
	// request a particular DNS record type (e.g. "ptr") on an endpoint.
	ProviderSpecificRecordType = "record-type"
)

// TTL is a structure defining the TTL of a DNS record
type TTL int64

// Targets is a representation of a list of targets for an endpoint.
//
// The bounds must stay wide enough for every endpoint external-dns can build: a
// headless Service produces one target per backend, and a TXT target routinely
// exceeds one DNS character-string (DKIM, long SPF), which external-dns hands to
// the provider unsplit.
//
// MaxItems also caps the admission cost of the all() rules on Endpoint, which the
// API server estimates as DNSEndpointSpec.Endpoints MaxItems x this one. At 1000
// endpoints per object the CRD stops installing somewhere under 2000 targets, so
// raising either bound needs both re-checked together. MaxLength barely moves the
// estimate.
// +kubebuilder:validation:MaxItems=1000
// +kubebuilder:validation:items:MinLength=1
// +kubebuilder:validation:items:MaxLength=4096
type Targets []string

// Labels store metadata related to the endpoint
// it is then stored in a persistent storage via serialization
type Labels map[string]string

// ProviderSpecificProperty holds the name and value of a configuration which is specific to individual DNS providers
type ProviderSpecificProperty struct {
	// Name of the provider-specific property. Accepted names are provider
	// dependent; see the tutorial for the provider in use.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name,omitempty"`
	// Value of the provider-specific property.
	// +optional
	// +kubebuilder:validation:MaxLength=4096
	Value string `json:"value,omitempty"`
}

// ProviderSpecific holds configuration which is specific to individual DNS providers
// +kubebuilder:validation:MaxItems=100
type ProviderSpecific []ProviderSpecificProperty

// This schema also validates the DNSRecord objects the crd registry writes, where
// external-dns is the author: a rejected write is not user feedback, it aborts
// ApplyChanges before the provider is called.
//
// So a rule may only reject what external-dns cannot legitimately build. That rules
// out counting targets — a Service whose load balancer publishes several hostnames
// yields a multi-target CNAME — and constraining A/AAAA targets, which are hostnames
// on providers with native alias records.
//
// The rules avoid matches(): the API server estimates a regex rule's admission
// cost as maxItems x maxLength x regex size, which blows the per-schema budget.
// The SRV and MX field grammar is therefore left to Targets.ValidateSRVRecord /
// ValidateMXRecord, which the sources run when they read the object.
//
// DNSName is bounded at 254, one over the RFC 1035 §2.3.4 limit of 253, because the
// pattern accepts the trailing dot of an absolute name; its rule enforces the real
// limit. The bound cannot be dropped: an unbounded string prices the PTR rule below
// at the maximum request size.

// Endpoint is a high-level way of a connection between a service and an IP
// +kubebuilder:object:generate=true
// +kubebuilder:validation:XValidation:rule="self.recordType != 'SRV' || !has(self.targets) || self.targets.all(t, t.endsWith('.'))",message="SRV targets must be '<priority> <weight> <port> <host>' with an absolute host, e.g. '10 5 5060 sip.example.com.'"
// +kubebuilder:validation:XValidation:rule="self.recordType != 'NAPTR' || !has(self.targets) || self.targets.all(t, t.endsWith('.'))",message="NAPTR targets must be absolute and end with a dot"
// +kubebuilder:validation:XValidation:rule="self.recordType != 'PTR' || self.dnsName.lowerAscii().endsWith('.in-addr.arpa') || self.dnsName.lowerAscii().endsWith('.ip6.arpa')",message="PTR dnsName must be a reverse DNS name under .in-addr.arpa or .ip6.arpa, written without a trailing dot, e.g. '1.0.0.10.in-addr.arpa'"
type Endpoint struct {
	// DNSName is the hostname of the DNS record. It is at most 253 characters, or 254
	// written as an absolute name with a trailing dot.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=254
	// +kubebuilder:validation:XValidation:rule="self.size() <= (self.endsWith('.') ? 254 : 253)",message="dnsName must be at most 253 characters, or 254 including the trailing dot"
	// +kubebuilder:validation:Pattern=`^(\*\.)?([a-zA-Z0-9_]([-a-zA-Z0-9_]{0,61}[a-zA-Z0-9_])?\.)*[a-zA-Z0-9_]([-a-zA-Z0-9_]{0,61}[a-zA-Z0-9_])?\.?$`
	DNSName string `json:"dnsName,omitempty"`
	// Targets are the values the DNS record points to. Leaving it empty is only
	// meaningful when --default-targets is configured.
	// +optional
	Targets Targets `json:"targets,omitempty"`
	// RecordType is the DNS record type.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=A;AAAA;CNAME;DNAME;MX;NAPTR;NS;PTR;SRV;TLSA;TXT
	RecordType string `json:"recordType,omitempty"`
	// SetIdentifier distinguishes multiple records with the same name and type
	// (e.g. Route53 records with routing policies other than 'simple').
	// +optional
	// +kubebuilder:validation:MaxLength=255
	SetIdentifier string `json:"setIdentifier,omitempty"`
	// RecordTTL is the TTL of the record in seconds. 0 means "not set" and lets
	// the provider apply its own default. The upper bound is the RFC 2181 §8 maximum.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=2147483647
	RecordTTL TTL `json:"recordTTL,omitempty"`
	// Labels stores labels defined for the Endpoint
	// +optional
	Labels Labels `json:"labels,omitempty"`
	// ProviderSpecific stores provider specific config
	// +optional
	ProviderSpecific ProviderSpecific `json:"providerSpecific,omitempty"`
}
