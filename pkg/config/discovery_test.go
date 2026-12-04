package config

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/reference"
	kubevirtv1 "kubevirt.io/api/core/v1"

	"github.com/gusraggio/vm-dns-controller/pkg/server"
)

const (
	dnsGV     = "externaldns.k8s.io/v1alpha1"
	netcfgGV  = "network.harvesterhci.io/v1alpha1"
	kubeovnGV = "kubeovn.io/v1"
)

var errConnection = errors.New("dial tcp 10.43.0.1:443: connect: connection refused")

func apiList(gv string, resources ...string) *metav1.APIResourceList {
	l := &metav1.APIResourceList{GroupVersion: gv}
	for _, r := range resources {
		l.APIResources = append(l.APIResources, metav1.APIResource{Name: r})
	}
	return l
}

func newDiscovery(lists ...*metav1.APIResourceList) *fakediscovery.FakeDiscovery {
	return &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{Resources: lists}}
}

func TestServed(t *testing.T) {
	tests := []struct {
		name    string
		dc      *fakediscovery.FakeDiscovery
		want    bool
		wantErr bool
	}{
		{"group-version not found", newDiscovery(), false, false},
		{"group-version served without the resource", newDiscovery(apiList(kubeovnGV, "configurations")), false, false},
		{"only a subresource", newDiscovery(apiList(kubeovnGV, "ips/status")), false, false},
		{"resource served", newDiscovery(apiList(kubeovnGV, "configurations", "ips")), true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := served(tt.dc, kubeovnGV, "ips")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("any other error is transient", func(t *testing.T) {
		dc := newDiscovery()
		dc.PrependReactor("get", "resource", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errConnection
		})
		_, err := served(dc, kubeovnGV, "ips")
		assert.ErrorIs(t, err, errConnection)
	})
}

func TestDiscoverAPIs(t *testing.T) {
	t.Run("kubeovn.io/v1 served only with configurations", func(t *testing.T) {
		dc := newDiscovery(apiList(dnsGV, "dnsendpoints"), apiList(kubeovnGV, "configurations"))

		apis, err := DiscoverAPIs(dc)

		require.NoError(t, err)
		assert.Equal(t, APIs{DNSEndpoint: true}, apis)
	})
	t.Run("everything served", func(t *testing.T) {
		dc := newDiscovery(apiList(dnsGV, "dnsendpoints", "dnsendpoints/status"),
			apiList(netcfgGV, "virtualmachinenetworkconfigs"), apiList(kubeovnGV, "configurations", "ips"))

		apis, err := DiscoverAPIs(dc)

		require.NoError(t, err)
		assert.Equal(t, APIs{DNSEndpoint: true, VMNetCfg: true, KubeOVNIP: true}, apis)
	})
	t.Run("an error is returned, not a partial answer", func(t *testing.T) {
		dc := newDiscovery(apiList(dnsGV, "dnsendpoints"))
		dc.PrependReactor("get", "resource", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errConnection
		})

		apis, err := DiscoverAPIs(dc)

		assert.ErrorIs(t, err, errConnection)
		assert.Equal(t, APIs{}, apis)
	})
}

// The gate rides out connection errors: the process stays up, /healthz answers and /readyz stays 503 until the
// DNSEndpoint API is served.
func TestWaitForDNSEndpoint_SurvivesDiscoveryErrors(t *testing.T) {
	srv := server.New(":0", prometheus.NewRegistry())
	status := func(path string) int {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}

	dc := newDiscovery()
	var calls int32
	atThirdFailure, release := make(chan struct{}), make(chan struct{})
	dc.PrependReactor("get", "resource", func(clienttesting.Action) (bool, runtime.Object, error) {
		switch n := atomic.AddInt32(&calls, 1); {
		case n < 3:
			return true, nil, errConnection
		case n == 3:
			close(atThirdFailure)
			<-release
			return true, nil, errConnection
		case n == 4: // the API appears; only this goroutine touches Resources from here on
			dc.Resources = []*metav1.APIResourceList{apiList(dnsGV, "dnsendpoints")}
		}
		return false, nil, nil
	})

	type result struct {
		apis APIs
		err  error
	}
	done := make(chan result, 1)
	go func() {
		apis, err := WaitForDNSEndpoint(context.Background(), dc, time.Millisecond, 5*time.Millisecond)
		done <- result{apis, err}
	}()

	<-atThirdFailure
	assert.Equal(t, http.StatusOK, status("/healthz"))
	assert.Equal(t, http.StatusServiceUnavailable, status("/readyz"))
	select {
	case r := <-done:
		t.Fatalf("the gate returned while discovery was failing: %+v", r)
	default:
	}

	close(release)
	r := <-done
	require.NoError(t, r.err)
	assert.Equal(t, APIs{DNSEndpoint: true}, r.apis)
	srv.SetReady() // what run does once the gate returns
	assert.Equal(t, http.StatusOK, status("/readyz"))
}

func TestWaitForDNSEndpoint_EndsOnlyWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	dc := newDiscovery() // the DNSEndpoint API is never served
	done := make(chan error, 1)
	go func() {
		_, err := WaitForDNSEndpoint(ctx, dc, time.Millisecond, 2*time.Millisecond)
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("the gate returned without the API: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

func TestWaitForAPIChange(t *testing.T) {
	t.Run("a failed poll is not a change and the task does not end", func(t *testing.T) {
		dc := newDiscovery(apiList(dnsGV, "dnsendpoints"))
		var polls int32
		dc.PrependReactor("get", "resource", func(clienttesting.Action) (bool, runtime.Object, error) {
			atomic.AddInt32(&polls, 1)
			return true, nil, errConnection
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- WaitForAPIChange(ctx, dc, APIs{DNSEndpoint: true}, time.Millisecond) }()

		require.Eventually(t, func() bool { return atomic.LoadInt32(&polls) >= 5 }, 5*time.Second, time.Millisecond)
		select {
		case err := <-done:
			t.Fatalf("the task ended on a discovery error: %v", err)
		default:
		}
		cancel()
		assert.NoError(t, <-done)
	})

	t.Run("ips appears in a group-version that was already served", func(t *testing.T) {
		dc := newDiscovery(apiList(dnsGV, "dnsendpoints"), apiList(kubeovnGV, "configurations"))
		initial, err := DiscoverAPIs(dc)
		require.NoError(t, err)
		assert.False(t, initial.KubeOVNIP)

		var polls int32
		dc.PrependReactor("get", "resource", func(clienttesting.Action) (bool, runtime.Object, error) {
			if atomic.AddInt32(&polls, 1) == 4 { // the second poll sees ips
				dc.Resources = []*metav1.APIResourceList{apiList(dnsGV, "dnsendpoints"), apiList(kubeovnGV, "configurations", "ips")}
			}
			return false, nil, nil
		})

		err = WaitForAPIChange(context.Background(), dc, initial, time.Millisecond)

		assert.Error(t, err)
	})

	t.Run("the DNSEndpoint API disappearing is a change", func(t *testing.T) {
		dc := newDiscovery() // not served
		err := WaitForAPIChange(context.Background(), dc, APIs{DNSEndpoint: true}, time.Millisecond)
		assert.Error(t, err)
	})
}

// Without kubevirt.io/v1 in the scheme the recorder cannot build the VM reference and silently drops every event.
func TestSchemeKnowsVirtualMachine(t *testing.T) {
	ref, err := reference.GetReference(Scheme, &kubevirtv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "web01"}})

	require.NoError(t, err)
	assert.Equal(t, "VirtualMachine", ref.Kind)
	assert.Equal(t, "prod", ref.Namespace)
}
