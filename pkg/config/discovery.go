package config

import (
	"context"
	"fmt"
	"time"

	"github.com/sirupsen/logrus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
)

// APIs says which resources the apiserver serves. One field per resource and not per group-version: every
// Harvester serves kubeovn.io/v1 (for configurations.kubeovn.io) with or without Kube-OVN, and a cache for the
// absent ips resource would make Start wait forever.
type APIs struct{ DNSEndpoint, VMNetCfg, KubeOVNIP bool }

// DiscoverAPIs reports what is served. An error is transient.
func DiscoverAPIs(ctx context.Context, dc *discovery.DiscoveryClient) (APIs, error) {
	var apis APIs
	for _, r := range []struct {
		gv, resource string
		served       *bool
	}{
		{"externaldns.k8s.io/v1alpha1", "dnsendpoints", &apis.DNSEndpoint},
		{"network.harvesterhci.io/v1alpha1", "virtualmachinenetworkconfigs", &apis.VMNetCfg},
		{"kubeovn.io/v1", "ips", &apis.KubeOVNIP},
	} {
		ok, err := served(ctx, dc, r.gv, r.resource)
		if err != nil {
			return APIs{}, fmt.Errorf("discover %s %s: %w", r.gv, r.resource, err)
		}
		*r.served = ok
	}
	return apis, nil
}

// served looks up resource by exact name, so a subresource such as dnsendpoints/status does not count.
// A group-version that does not exist and one served without the resource are both "not served".
// It sends the GET of ServerResourcesForGroupVersion, which takes no context: with one, a SIGTERM does not wait
// for the request timeout of an apiserver that stopped answering. The request goes through the client's REST
// client, which a fake DiscoveryInterface does not have, hence the concrete type.
func served(ctx context.Context, dc *discovery.DiscoveryClient, gv, resource string) (bool, error) {
	var list metav1.APIResourceList
	err := dc.RESTClient().Get().AbsPath("/apis", gv).Do(ctx).Into(&list)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, r := range list.APIResources {
		if r.Name == resource {
			return true, nil
		}
	}
	return false, nil
}

// WaitForDNSEndpoint is the startup gate: it repeats DiscoverAPIs, backing off from minDelay to maxDelay, until
// the DNSEndpoint API is served. A discovery error never ends it; only the context does, and once it has ended
// the gate never passes, so nothing starts on a dead context.
func WaitForDNSEndpoint(ctx context.Context, dc *discovery.DiscoveryClient, minDelay, maxDelay time.Duration) (APIs, error) {
	delay := minDelay
	for {
		apis, err := DiscoverAPIs(ctx, dc)
		switch {
		case ctx.Err() != nil:
			return APIs{}, ctx.Err()
		case err != nil:
			logrus.WithError(err).Warnf("API discovery failed, retrying in %s", delay)
		case !apis.DNSEndpoint:
			logrus.Warnf("waiting for the externaldns.k8s.io/v1alpha1 dnsendpoints API, retrying in %s", delay)
		default:
			return apis, nil
		}
		select {
		case <-ctx.Done():
			return APIs{}, ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, maxDelay)
	}
}

// WaitForAPIChange polls until the served set differs from initial and then returns an error, so the process
// restarts with the right caches. A failed poll is logged and does not count as a change. It returns nil when
// the context ends.
func WaitForAPIChange(ctx context.Context, dc *discovery.DiscoveryClient, initial APIs, every time.Duration) error {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		apis, err := DiscoverAPIs(ctx, dc)
		if ctx.Err() != nil {
			return nil // a stop cut the poll short: not a discovery failure
		}
		if err != nil {
			logrus.WithError(err).Warn("API discovery failed, keeping the current set")
			continue
		}
		if apis != initial {
			logrus.Warnf("served APIs changed from %+v to %+v, restarting", initial, apis)
			return fmt.Errorf("served APIs changed from %+v to %+v", initial, apis)
		}
	}
}
