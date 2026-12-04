package vm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/gusraggio/vm-dns-controller/pkg/config"
	"github.com/gusraggio/vm-dns-controller/pkg/metrics"
)

// listAPIServer answers /version and every list with an empty one and holds watches open, and records the resources asked for.
type listAPIServer struct {
	*httptest.Server
	mu        sync.Mutex
	resources []string
}

var listKinds = map[string]string{
	"virtualmachines":              "kubevirt.io/v1 VirtualMachineList",
	"virtualmachineinstances":      "kubevirt.io/v1 VirtualMachineInstanceList",
	"dnsendpoints":                 "externaldns.k8s.io/v1alpha1 DNSEndpointList",
	"virtualmachinenetworkconfigs": "network.harvesterhci.io/v1alpha1 VirtualMachineNetworkConfigList",
	"ips":                          "kubeovn.io/v1 IPList",
}

// discoveryDocs describes every resource of listKinds as served, so that the mapper finds all of them.
var discoveryDocs = map[string]string{
	"/api":    `{"kind":"APIVersions","versions":["v1"]}`,
	"/api/v1": `{"kind":"APIResourceList","groupVersion":"v1","resources":[]}`,
	"/apis": `{"kind":"APIGroupList","apiVersion":"v1","groups":[
		{"name":"kubevirt.io","versions":[{"groupVersion":"kubevirt.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"kubevirt.io/v1","version":"v1"}},
		{"name":"externaldns.k8s.io","versions":[{"groupVersion":"externaldns.k8s.io/v1alpha1","version":"v1alpha1"}],"preferredVersion":{"groupVersion":"externaldns.k8s.io/v1alpha1","version":"v1alpha1"}},
		{"name":"network.harvesterhci.io","versions":[{"groupVersion":"network.harvesterhci.io/v1alpha1","version":"v1alpha1"}],"preferredVersion":{"groupVersion":"network.harvesterhci.io/v1alpha1","version":"v1alpha1"}},
		{"name":"kubeovn.io","versions":[{"groupVersion":"kubeovn.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"kubeovn.io/v1","version":"v1"}}]}`,
	"/apis/kubevirt.io/v1": `{"kind":"APIResourceList","groupVersion":"kubevirt.io/v1","resources":[
		{"name":"virtualmachines","kind":"VirtualMachine","namespaced":true,"verbs":["get","list","watch"]},
		{"name":"virtualmachineinstances","kind":"VirtualMachineInstance","namespaced":true,"verbs":["get","list","watch"]}]}`,
	"/apis/externaldns.k8s.io/v1alpha1": `{"kind":"APIResourceList","groupVersion":"externaldns.k8s.io/v1alpha1","resources":[
		{"name":"dnsendpoints","kind":"DNSEndpoint","namespaced":true,"verbs":["get","list","watch"]}]}`,
	"/apis/network.harvesterhci.io/v1alpha1": `{"kind":"APIResourceList","groupVersion":"network.harvesterhci.io/v1alpha1","resources":[
		{"name":"virtualmachinenetworkconfigs","kind":"VirtualMachineNetworkConfig","namespaced":true,"verbs":["get","list","watch"]}]}`,
	"/apis/kubeovn.io/v1": `{"kind":"APIResourceList","groupVersion":"kubeovn.io/v1","resources":[
		{"name":"ips","kind":"IP","namespaced":false,"verbs":["get","list","watch"]}]}`,
}

func newListAPIServer(t *testing.T) *listAPIServer {
	s := &listAPIServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/version" { // lasso's health check before it starts any informer
			_, _ = w.Write([]byte("{}"))
			return
		}
		if doc, ok := discoveryDocs[r.URL.Path]; ok { // lasso maps kinds to resources through discovery
			_, _ = w.Write([]byte(doc))
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		resource := parts[len(parts)-1]
		gvk, ok := listKinds[resource]
		if !ok {
			http.NotFound(w, r)
			return
		}
		s.mu.Lock()
		if !slices.Contains(s.resources, resource) {
			s.resources = append(s.resources, resource)
		}
		s.mu.Unlock()
		if r.URL.Query().Get("watch") == "true" {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		apiVersion, kind, _ := strings.Cut(gvk, " ")
		_, _ = fmt.Fprintf(w, `{"apiVersion":%q,"kind":%q,"metadata":{"resourceVersion":"1"},"items":[]}`, apiVersion, kind)
	}))
	t.Cleanup(func() {
		s.CloseClientConnections()
		s.Close()
	})
	return s
}

func (s *listAPIServer) listed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.resources)
}

// A cache of an API that is not served makes Start wait forever, so Register must not create one.
func TestRegister_OnlyTouchesTheServedAPIs(t *testing.T) {
	tests := []struct {
		name string
		apis config.APIs
		want []string
	}{
		{"only DNSEndpoint", config.APIs{DNSEndpoint: true}, []string{"virtualmachines", "virtualmachineinstances", "dnsendpoints"}},
		{"vmnetcfg", config.APIs{DNSEndpoint: true, VMNetCfg: true}, []string{"virtualmachines", "virtualmachineinstances", "dnsendpoints", "virtualmachinenetworkconfigs"}},
		{"Kube-OVN IPs", config.APIs{DNSEndpoint: true, KubeOVNIP: true}, []string{"virtualmachines", "virtualmachineinstances", "dnsendpoints", "ips"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			api := newListAPIServer(t)
			opts := config.Options{Zone: "vms.example.com", RecordTTL: 300}
			m, err := config.SetupManagement(ctx, &rest.Config{Host: api.URL}, tt.apis, opts, metrics.New(prometheus.NewRegistry()))
			require.NoError(t, err)

			require.NoError(t, m.Register(ctx, []config.RegisterFunc{Register}))
			require.NoError(t, m.Start(1), "Start returns once every requested cache has synced")

			assert.ElementsMatch(t, tt.want, api.listed())
		})
	}
}
