// Package metrics holds the vmdns_* series. They are derived state: OnChange is the only writer of the per-key map.
package metrics

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	lassometrics "github.com/rancher/lasso/pkg/metrics"

	"github.com/gusraggio/vm-dns-controller/pkg/dns"
)

var states = []dns.State{
	dns.Published, dns.Waiting, dns.NoIPSource, dns.InvalidName, dns.NameConflict, dns.NotOwned, dns.Rejected,
}

// verbs are the labels of vmdns_writes_total, one per action that writes.
var verbs = map[dns.Action]string{dns.Create: "create", dns.Update: "update", dns.Delete: "delete"}

// Verb names an action in vmdns_writes_total and in the log. None, which writes nothing, is "none".
func Verb(a dns.Action) string {
	if v, ok := verbs[a]; ok {
		return v
	}
	return "none"
}

// NewRegistry returns the registry /metrics serves. It must run before any controller factory exists:
// workqueue.SetProvider, which MustRegisterWithWorkqueue calls, only applies to queues created afterwards.
func NewRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	lassometrics.MustRegisterWithWorkqueue(reg)
	return reg
}

type reported struct {
	state   dns.State
	warning dns.Warning
}

type Metrics struct {
	reg prometheus.Registerer

	mu     sync.Mutex
	last   map[string]reported
	counts map[dns.State]int

	vms           *prometheus.GaugeVec
	writes        *prometheus.CounterVec
	errors        prometheus.Counter
	lastSuccess   prometheus.Gauge
	sourceEnabled *prometheus.GaugeVec
}

// New registers the series that describe only this process, all at 0.
func New(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		reg:    reg,
		last:   map[string]reported{},
		counts: map[dns.State]int{},
		vms: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "vmdns_vms",
			Help: "Opted-in VMs this process has reconciled, by state.",
		}, []string{"state"}),
		writes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "vmdns_writes_total",
			Help: "Successful DNSEndpoint writes, by verb.",
		}, []string{"verb"}),
		errors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "vmdns_reconcile_errors_total",
			Help: "API errors that need attention: 422, RBAC, 5xx, 429 and timeouts. Stale-cache results do not count.",
		}),
		lastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "vmdns_last_successful_reconcile_timestamp_seconds",
			Help: "Unix time of the last complete reconcile pass; 0 means never.",
		}),
	}
	for _, s := range states {
		m.vms.WithLabelValues(string(s))
	}
	for _, v := range verbs {
		m.writes.WithLabelValues(v)
	}
	reg.MustRegister(m.vms, m.writes, m.errors, m.lastSuccess)
	return m
}

// SetSourceEnabled runs once, when the discovery gate passes. It takes a map and not config.APIs because
// pkg/config imports this package.
func (m *Metrics) SetSourceEnabled(enabled map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sourceEnabled == nil {
		m.sourceEnabled = prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "vmdns_source_enabled",
			Help: "Whether an IP source is available: vmnetcfg and kubeovn (resource served), static (flag).",
		}, []string{"source"})
		m.reg.MustRegister(m.sourceEnabled)
	}
	for source, on := range enabled {
		v := 0.0
		if on {
			v = 1
		}
		m.sourceEnabled.WithLabelValues(source).Set(v)
	}
}

// Report stores the (state, warning) pair of a complete pass and returns true when the caller should emit the
// warning: there is one and the pair differs from the last one reported for the key. State "" forgets the key.
func (m *Metrics) Report(key string, s dns.State, w *dns.Warning) (emit bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s == "" {
		m.forget(key)
		return false
	}
	next := reported{state: s}
	if w != nil {
		next.warning = *w
	}
	prev, seen := m.last[key]
	if seen && prev == next {
		return false
	}
	if seen {
		m.counts[prev.state]--
		m.vms.WithLabelValues(string(prev.state)).Set(float64(m.counts[prev.state]))
	}
	m.last[key] = next
	m.counts[s]++
	m.vms.WithLabelValues(string(s)).Set(float64(m.counts[s]))
	return w != nil
}

func (m *Metrics) Forget(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forget(key)
}

func (m *Metrics) forget(key string) {
	prev, seen := m.last[key]
	if !seen {
		return
	}
	delete(m.last, key)
	m.counts[prev.state]--
	m.vms.WithLabelValues(string(prev.state)).Set(float64(m.counts[prev.state]))
}

func (m *Metrics) Write(a dns.Action) { m.writes.WithLabelValues(Verb(a)).Inc() }

func (m *Metrics) Error() { m.errors.Inc() }

func (m *Metrics) Success(t time.Time) { m.lastSuccess.Set(float64(t.UnixNano()) / 1e9) }
