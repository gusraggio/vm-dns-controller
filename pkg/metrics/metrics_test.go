package metrics_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/util/workqueue"

	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	"github.com/gusraggio/vm-dns-controller/pkg/metrics"
)

// value returns the sample of name whose labels match, and whether the series exists.
func value(t *testing.T, reg prometheus.Gatherer, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	metric:
		for _, m := range mf.GetMetric() {
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			for k, v := range labels {
				if got[k] != v {
					continue metric
				}
			}
			switch {
			case m.GetGauge() != nil:
				return m.GetGauge().GetValue(), true
			case m.GetCounter() != nil:
				return m.GetCounter().GetValue(), true
			}
		}
	}
	return 0, false
}

func TestNew_ExportsAtZero(t *testing.T) {
	reg := prometheus.NewRegistry()
	metrics.New(reg)

	for _, s := range []string{"published", "waiting", "no_ip_source", "invalid_name", "name_conflict", "not_owned", "rejected"} {
		v, ok := value(t, reg, "vmdns_vms", map[string]string{"state": s})
		assert.True(t, ok, s)
		assert.Zero(t, v, s)
	}
	for _, verb := range []string{"create", "update", "delete"} {
		v, ok := value(t, reg, "vmdns_writes_total", map[string]string{"verb": verb})
		assert.True(t, ok, verb)
		assert.Zero(t, v, verb)
	}
	for _, name := range []string{"vmdns_reconcile_errors_total", "vmdns_last_successful_reconcile_timestamp_seconds"} {
		v, ok := value(t, reg, name, nil)
		assert.True(t, ok, name)
		assert.Zero(t, v, name)
	}
	// These assert facts about the cluster, so they wait for the data.
	for _, name := range []string{"vmdns_source_enabled", "vmdns_dnsendpoints", "vmdns_records"} {
		_, ok := value(t, reg, name, nil)
		assert.False(t, ok, name)
	}
}

func TestSetSourceEnabled(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	m.SetSourceEnabled(map[string]bool{"vmnetcfg": true, "kubeovn": false, "static": true})

	for source, want := range map[string]float64{"vmnetcfg": 1, "kubeovn": 0, "static": 1} {
		v, ok := value(t, reg, "vmdns_source_enabled", map[string]string{"source": source})
		assert.True(t, ok, source)
		assert.Equal(t, want, v, source)
	}
}

func TestCounters(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	m.Write(dns.Create)
	m.Write(dns.Create)
	m.Write(dns.Delete)
	m.Error()
	m.Success(time.Unix(1700000000, 0))

	v, _ := value(t, reg, "vmdns_writes_total", map[string]string{"verb": "create"})
	assert.Equal(t, 2.0, v)
	v, _ = value(t, reg, "vmdns_writes_total", map[string]string{"verb": "delete"})
	assert.Equal(t, 1.0, v)
	v, _ = value(t, reg, "vmdns_reconcile_errors_total", nil)
	assert.Equal(t, 1.0, v)
	v, _ = value(t, reg, "vmdns_last_successful_reconcile_timestamp_seconds", nil)
	assert.Equal(t, 1700000000.0, v)
}

func TestReport(t *testing.T) {
	kept := &dns.Warning{Reason: dns.ReasonDNSNameConflict, Message: "x is also published by another DNSEndpoint; kept"}
	notPublished := &dns.Warning{Reason: dns.ReasonDNSNameConflict, Message: "x is also published by another DNSEndpoint; not published"}

	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	vms := func(state dns.State) float64 {
		v, _ := value(t, reg, "vmdns_vms", map[string]string{"state": string(state)})
		return v
	}

	assert.True(t, m.Report("a/b", dns.NameConflict, kept), "first state with a Warning emits")
	assert.False(t, m.Report("a/b", dns.NameConflict, kept), "same pair does not emit")
	assert.Equal(t, 1.0, vms(dns.NameConflict))

	assert.True(t, m.Report("a/b", dns.NameConflict, notPublished), "the message changes: emits")
	assert.False(t, m.Report("a/b", dns.NameConflict, notPublished))

	assert.False(t, m.Report("a/b", dns.Published, nil), "a state without a Warning never emits")
	assert.Equal(t, 0.0, vms(dns.NameConflict))
	assert.Equal(t, 1.0, vms(dns.Published))
	assert.True(t, m.Report("a/b", dns.NameConflict, notPublished), "back to the same Warning after a clean state: emits")

	m.Forget("a/b")
	assert.Equal(t, 0.0, vms(dns.NameConflict))
	assert.True(t, m.Report("a/b", dns.NameConflict, notPublished), "Forget deleted the entry: emits again")

	assert.False(t, m.Report("a/b", "", nil), "State \"\" is not counted")
	assert.Equal(t, 0.0, vms(dns.NameConflict))
}

func TestReport_CountsPerKey(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	m.Report("a/one", dns.Published, nil)
	m.Report("a/two", dns.Published, nil)
	m.Report("a/three", dns.Waiting, nil)
	m.Forget("a/two")

	v, _ := value(t, reg, "vmdns_vms", map[string]string{"state": "published"})
	assert.Equal(t, 1.0, v)
	v, _ = value(t, reg, "vmdns_vms", map[string]string{"state": "waiting"})
	assert.Equal(t, 1.0, v)
}

// A workqueue created after NewRegistry reports through lasso, into this registry and not the default one.
func TestNewRegistry_ServesWorkqueueMetrics(t *testing.T) {
	reg := metrics.NewRegistry()
	name := fmt.Sprintf("vmdns-test-%d", time.Now().UnixNano()) // lasso's series are process-wide: a fresh name per run
	q := workqueue.NewTypedWithConfig(workqueue.TypedQueueConfig[string]{Name: name})
	defer q.ShutDown()
	q.Add("a/b")

	v, ok := value(t, reg, "workqueue_depth", map[string]string{"name": name})
	assert.True(t, ok)
	assert.Equal(t, 1.0, v)
	_, ok = value(t, reg, "go_goroutines", nil)
	assert.True(t, ok, "the Go collector is registered")
}
