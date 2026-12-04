package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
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

func TestRunStopsWhenTheContextEnds(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())

	s := New(addr, prometheus.NewRegistry())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 10*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after the context ended")
	}
}
