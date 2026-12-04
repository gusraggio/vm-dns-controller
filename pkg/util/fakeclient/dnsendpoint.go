package fakeclient

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/pkg/generated/clientset/versioned/fake"
	ctldnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/externaldns.k8s.io/v1alpha1"
)

// DNSEndpointClient implements the calls the handler makes; the embedded interface is nil and panics on the rest.
type DNSEndpointClient struct {
	ctldnsv1alpha1.DNSEndpointClient
	cs *fake.Clientset
}

func NewDNSEndpointClient(cs *fake.Clientset) *DNSEndpointClient { return &DNSEndpointClient{cs: cs} }

func (c *DNSEndpointClient) Create(ep *dnsv1alpha1.DNSEndpoint) (*dnsv1alpha1.DNSEndpoint, error) {
	return c.cs.ExternaldnsV1alpha1().DNSEndpoints(ep.Namespace).Create(context.TODO(), ep, metav1.CreateOptions{})
}

func (c *DNSEndpointClient) Update(ep *dnsv1alpha1.DNSEndpoint) (*dnsv1alpha1.DNSEndpoint, error) {
	return c.cs.ExternaldnsV1alpha1().DNSEndpoints(ep.Namespace).Update(context.TODO(), ep, metav1.UpdateOptions{})
}

func (c *DNSEndpointClient) Delete(namespace, name string, options *metav1.DeleteOptions) error {
	opts := metav1.DeleteOptions{}
	if options != nil {
		opts = *options
	}
	return c.cs.ExternaldnsV1alpha1().DNSEndpoints(namespace).Delete(context.TODO(), name, opts)
}
