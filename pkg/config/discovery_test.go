package config

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/reference"
	kubevirtv1 "kubevirt.io/api/core/v1"
)

const (
	dnsGV     = "externaldns.k8s.io/v1alpha1"
	netcfgGV  = "network.harvesterhci.io/v1alpha1"
	kubeovnGV = "kubeovn.io/v1"
)

func apiList(gv string, resources ...string) *metav1.APIResourceList {
	l := &metav1.APIResourceList{GroupVersion: gv}
	for _, r := range resources {
		l.APIResources = append(l.APIResources, metav1.APIResource{Name: r})
	}
	return l
}

// fakeAPIServer answers GET /apis/<group-version> as the apiserver does: with the resource list of a group-version
// it serves, and 404 for any other. intercept, when set, sees each request first, numbered from 1, and answers it
// instead when it returns true. dc is a real discovery client of this server.
type fakeAPIServer struct {
	dc *discovery.DiscoveryClient

	mu        sync.Mutex
	lists     map[string]*metav1.APIResourceList
	requests  int
	intercept func(n int, w http.ResponseWriter, r *http.Request) bool
}

func newAPIServer(t *testing.T, lists ...*metav1.APIResourceList) *fakeAPIServer {
	t.Helper()
	f := &fakeAPIServer{}
	f.serve(lists...)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	dc, err := discovery.NewDiscoveryClientForConfig(&rest.Config{Host: srv.URL})
	require.NoError(t, err)
	f.dc = dc
	return f
}

// serve replaces the served group-versions.
func (f *fakeAPIServer) serve(lists ...*metav1.APIResourceList) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists = map[string]*metav1.APIResourceList{}
	for _, l := range lists {
		f.lists[l.GroupVersion] = l
	}
}

func (f *fakeAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests++
	n, intercept := f.requests, f.intercept
	f.mu.Unlock()
	if intercept != nil && intercept(n, w, r) {
		return
	}
	f.mu.Lock()
	list, ok := f.lists[strings.TrimPrefix(r.URL.Path, "/apis/")]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(list)
}

func (f *fakeAPIServer) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// fail answers as an apiserver that is restarting does.
func fail(w http.ResponseWriter) bool {
	http.Error(w, "etcdserver: request timed out", http.StatusInternalServerError)
	return true
}

func failFirst(n int) func(int, http.ResponseWriter, *http.Request) bool {
	return func(i int, w http.ResponseWriter, _ *http.Request) bool { return i <= n && fail(w) }
}

// captureLogs records what the test logs from here on.
func captureLogs(t *testing.T) *logtest.Hook {
	t.Helper()
	hooks := logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks))
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(hooks) })
	return logtest.NewGlobal()
}

// await returns what done receives, and fails the test when that takes more than 5 s.
func await(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("it did not return after the context ended")
		return nil
	}
}

func TestServed(t *testing.T) {
	tests := []struct {
		name  string
		lists []*metav1.APIResourceList
		want  bool
	}{
		{"group-version not found", nil, false},
		{"group-version served without the resource", []*metav1.APIResourceList{apiList(kubeovnGV, "configurations")}, false},
		{"only a subresource", []*metav1.APIResourceList{apiList(kubeovnGV, "ips/status")}, false},
		{"resource served", []*metav1.APIResourceList{apiList(kubeovnGV, "configurations", "ips")}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := served(context.Background(), newAPIServer(t, tt.lists...).dc, kubeovnGV, "ips")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("any other error is transient", func(t *testing.T) {
		api := newAPIServer(t, apiList(kubeovnGV, "ips"))
		api.intercept = failFirst(1)
		_, err := served(context.Background(), api.dc, kubeovnGV, "ips")
		assert.True(t, apierrors.IsInternalError(err), "%v", err)
	})
}

func TestDiscoverAPIs(t *testing.T) {
	t.Run("kubeovn.io/v1 served only with configurations", func(t *testing.T) {
		api := newAPIServer(t, apiList(dnsGV, "dnsendpoints"), apiList(kubeovnGV, "configurations"))

		apis, err := DiscoverAPIs(context.Background(), api.dc)

		require.NoError(t, err)
		assert.Equal(t, APIs{DNSEndpoint: true}, apis)
	})
	t.Run("everything served", func(t *testing.T) {
		api := newAPIServer(t, apiList(dnsGV, "dnsendpoints", "dnsendpoints/status"),
			apiList(netcfgGV, "virtualmachinenetworkconfigs"), apiList(kubeovnGV, "configurations", "ips"))

		apis, err := DiscoverAPIs(context.Background(), api.dc)

		require.NoError(t, err)
		assert.Equal(t, APIs{DNSEndpoint: true, VMNetCfg: true, KubeOVNIP: true}, apis)
	})
	t.Run("an error is returned, not a partial answer", func(t *testing.T) {
		api := newAPIServer(t, apiList(dnsGV, "dnsendpoints"))
		api.intercept = func(n int, w http.ResponseWriter, _ *http.Request) bool {
			return n == 2 && fail(w) // the DNSEndpoint API was found first
		}

		apis, err := DiscoverAPIs(context.Background(), api.dc)

		assert.True(t, apierrors.IsInternalError(err), "%v", err)
		assert.Equal(t, APIs{}, apis)
	})
}

// The gate rides out errors: each one ends an attempt, never the gate. The deadline turns a gate that never
// passes into a failure instead of a hang.
func TestWaitForDNSEndpoint_SurvivesDiscoveryErrors(t *testing.T) {
	api := newAPIServer(t, apiList(dnsGV, "dnsendpoints"))
	api.intercept = failFirst(3)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	apis, err := WaitForDNSEndpoint(ctx, api.dc, time.Millisecond, 5*time.Millisecond)

	require.NoError(t, err)
	assert.Equal(t, APIs{DNSEndpoint: true}, apis)
	assert.Equal(t, 3+3, api.requestCount(), "three failed attempts, then one that asks for the three resources")
}

// The delay doubles up to maxDelay and stays there, so a CRD installed late is found within maxDelay.
func TestWaitForDNSEndpoint_TheDelayStopsAtMaxDelay(t *testing.T) {
	api := newAPIServer(t, apiList(dnsGV, "dnsendpoints"))
	api.intercept = failFirst(5)
	logs := captureLogs(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := WaitForDNSEndpoint(ctx, api.dc, time.Millisecond, 4*time.Millisecond)

	require.NoError(t, err)
	var delays []string
	for _, e := range logs.AllEntries() {
		delays = append(delays, strings.TrimPrefix(e.Message, "API discovery failed, retrying in "))
	}
	assert.Equal(t, []string{"1ms", "2ms", "4ms", "4ms", "4ms"}, delays)
}

func TestWaitForDNSEndpoint_EndsOnlyWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	api := newAPIServer(t) // the DNSEndpoint API is never served
	done := make(chan error, 1)
	go func() {
		_, err := WaitForDNSEndpoint(ctx, api.dc, time.Millisecond, 2*time.Millisecond)
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("the gate returned without the API: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	assert.ErrorIs(t, await(t, done), context.Canceled)
}

// A context that has ended is a stop, not a discovery failure: the gate returns its error and warns about nothing.
func TestWaitForDNSEndpoint_AnEndedContextIsNotADiscoveryFailure(t *testing.T) {
	api := newAPIServer(t, apiList(dnsGV, "dnsendpoints"))
	logs := captureLogs(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	apis, err := WaitForDNSEndpoint(ctx, api.dc, time.Millisecond, time.Millisecond)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, APIs{}, apis)
	assert.Empty(t, logs.AllEntries())
}

// A SIGTERM must not wait for the request timeout of an apiserver that accepted the request and stopped answering.
func TestWaitForDNSEndpoint_TheContextEndsAHungRequest(t *testing.T) {
	api := newAPIServer(t, apiList(dnsGV, "dnsendpoints"))
	arrived, unblock := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(unblock) }) // runs before the server closes, which waits for this handler
	api.intercept = func(n int, _ http.ResponseWriter, r *http.Request) bool {
		if n == 1 {
			close(arrived)
		}
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
		return true
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := WaitForDNSEndpoint(ctx, api.dc, time.Millisecond, 2*time.Millisecond)
		done <- err
	}()

	<-arrived
	cancel()
	assert.ErrorIs(t, await(t, done), context.Canceled)
}

func TestWaitForAPIChange(t *testing.T) {
	t.Run("a failed poll is not a change and the task does not end", func(t *testing.T) {
		api := newAPIServer(t, apiList(dnsGV, "dnsendpoints"))
		api.intercept = func(_ int, w http.ResponseWriter, _ *http.Request) bool { return fail(w) }
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- WaitForAPIChange(ctx, api.dc, APIs{DNSEndpoint: true}, time.Millisecond) }()

		require.Eventually(t, func() bool { return api.requestCount() >= 5 }, 5*time.Second, time.Millisecond)
		select {
		case err := <-done:
			t.Fatalf("the task ended on a discovery error: %v", err)
		default:
		}
		cancel()
		assert.NoError(t, await(t, done))
	})

	t.Run("a stop during a poll is not a discovery failure", func(t *testing.T) {
		api := newAPIServer(t, apiList(dnsGV, "dnsendpoints"))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		api.intercept = func(_ int, _ http.ResponseWriter, r *http.Request) bool {
			cancel() // the stop arrives while the poll waits for the apiserver
			<-r.Context().Done()
			return true
		}
		logs := captureLogs(t)

		err := WaitForAPIChange(ctx, api.dc, APIs{DNSEndpoint: true}, time.Millisecond)

		assert.NoError(t, err)
		assert.Empty(t, logs.AllEntries())
	})

	t.Run("ips appears in a group-version that was already served", func(t *testing.T) {
		api := newAPIServer(t, apiList(dnsGV, "dnsendpoints"), apiList(kubeovnGV, "configurations"))
		initial, err := DiscoverAPIs(context.Background(), api.dc)
		require.NoError(t, err)
		assert.False(t, initial.KubeOVNIP)
		api.intercept = func(n int, _ http.ResponseWriter, _ *http.Request) bool {
			if n == 3+4 { // the second poll sees ips
				api.serve(apiList(dnsGV, "dnsendpoints"), apiList(kubeovnGV, "configurations", "ips"))
			}
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err = WaitForAPIChange(ctx, api.dc, initial, time.Millisecond)

		assert.ErrorContains(t, err, "served APIs changed")
	})

	t.Run("the DNSEndpoint API disappearing is a change", func(t *testing.T) {
		api := newAPIServer(t) // not served
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err := WaitForAPIChange(ctx, api.dc, APIs{DNSEndpoint: true}, time.Millisecond)

		assert.ErrorContains(t, err, "served APIs changed")
	})
}

// Without kubevirt.io/v1 in the scheme the recorder cannot build the VM reference and silently drops every event.
func TestSchemeKnowsVirtualMachine(t *testing.T) {
	ref, err := reference.GetReference(Scheme, &kubevirtv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "web01"}})

	require.NoError(t, err)
	assert.Equal(t, "VirtualMachine", ref.Kind)
	assert.Equal(t, "prod", ref.Namespace)
}
