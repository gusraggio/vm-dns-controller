package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestReadyzFollowsSetReadyAndHealthzNever(t *testing.T) {
	s := New(":0", prometheus.NewRegistry())

	assert.Equal(t, http.StatusOK, get(t, s.srv.Handler, "/healthz").Code)
	assert.Equal(t, http.StatusServiceUnavailable, get(t, s.srv.Handler, "/readyz").Code)

	s.SetReady()

	assert.Equal(t, http.StatusOK, get(t, s.srv.Handler, "/healthz").Code)
	assert.Equal(t, http.StatusOK, get(t, s.srv.Handler, "/readyz").Code)
}

func TestMetricsServesOnlyTheGivenRegistry(t *testing.T) {
	reg := prometheus.NewRegistry()
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: "vmdns_probe", Help: "x"})
	reg.MustRegister(g)
	g.Set(7)

	rec := get(t, New(":0", reg).srv.Handler, "/metrics")

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "vmdns_probe 7")
}

// serve runs a server of reg on a free port until the returned cancel, and returns its address and Run's result.
func serve(t *testing.T, reg *prometheus.Registry) (addr string, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr = l.Addr().String()
	require.NoError(t, l.Close())

	s := New(addr, reg)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch := make(chan error, 1)
	go func() { ch <- s.Run(ctx) }()

	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 10*time.Millisecond)
	return addr, cancel, ch
}

func returns(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after the context ended")
		return nil
	}
}

func TestRunStopsWhenTheContextEnds(t *testing.T) {
	_, cancel, done := serve(t, prometheus.NewRegistry())

	cancel()

	assert.NoError(t, returns(t, done))
}

// A scrape that is still running when the stop's deadline passes is cut off, and the stop is still clean.
// Shutdown alone would return at the deadline and leave the connection open until the process exits.
func TestRunStopsCleanlyWithARequestInFlight(t *testing.T) {
	old := shutdownTimeout
	shutdownTimeout = 50 * time.Millisecond
	t.Cleanup(func() { shutdownTimeout = old })
	entered, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	var once sync.Once
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "vmdns_slow", Help: "x"}, func() float64 {
		once.Do(func() { close(entered) })
		<-release
		return 0
	}))
	addr, cancel, done := serve(t, reg)
	scrape := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err == nil {
			_ = resp.Body.Close()
		}
		scrape <- err
	}()
	<-entered

	cancel()

	assert.NoError(t, returns(t, done))
	select {
	case err := <-scrape:
		assert.Error(t, err, "the scrape got an answer")
	case <-time.After(5 * time.Second):
		t.Fatal("the scrape's connection is still open after Run returned")
	}
}
