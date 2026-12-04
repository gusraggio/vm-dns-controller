package testenv

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/discovery"

	"github.com/gusraggio/vm-dns-controller/pkg/config"
	"github.com/gusraggio/vm-dns-controller/pkg/controller"
	"github.com/gusraggio/vm-dns-controller/pkg/metrics"
)

const threadiness = 2

// Controller is the real controller composed as cmd/controller does, minus the HTTP server, the discovery gate
// and leader election.
type Controller struct {
	Management *config.Management
	Registry   *prometheus.Registry
	Requests   *Requests
	stop       context.CancelFunc
}

// StartController runs the controller against the apiserver until Stop or the end of the test. The served APIs
// are discovered at this moment, as the gate does. A non-nil before runs ahead of every request the controller sends.
func (e *Env) StartController(t testing.TB, opts config.Options, before func(*http.Request)) *Controller {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	reqs := &Requests{before: before}
	cfg := reqs.Config(e.Cfg)
	cfg.QPS, cfg.Burst = 100, 200
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	require.NoError(t, err)
	apis, err := config.DiscoverAPIs(ctx, dc)
	require.NoError(t, err)

	reg := prometheus.NewRegistry()
	m, err := config.SetupManagement(ctx, cfg, apis, opts, metrics.New(reg))
	require.NoError(t, err)
	require.NoError(t, m.Register(ctx, controller.RegisterFuncList))
	require.NoError(t, m.Start(threadiness))
	reg.MustRegister(metrics.NewEndpointCollector(
		m.DNSFactory.Externaldns().V1alpha1().DNSEndpoint().Cache(),
		m.KubeVirtFactory.Kubevirt().V1().VirtualMachine().Cache()))
	return &Controller{Management: m, Registry: reg, Requests: reqs, stop: cancel}
}

// Stop ends the informers and the workers. A request already in flight may still complete.
func (c *Controller) Stop() { c.stop() }

// Metrics returns the text exposition of the controller's registry.
func (c *Controller) Metrics(t testing.TB) string {
	t.Helper()
	families, err := c.Registry.Gather()
	require.NoError(t, err)
	var buf bytes.Buffer
	for _, f := range families {
		_, err := expfmt.MetricFamilyToText(&buf, f)
		require.NoError(t, err)
	}
	return buf.String()
}

// Series returns the value of one exposition line, given as `name{label="v"}` exactly as it is printed.
func Series(exposition, series string) (string, bool) {
	for _, line := range strings.Split(exposition, "\n") {
		if v, ok := strings.CutPrefix(line, series+" "); ok {
			return v, true
		}
	}
	return "", false
}
