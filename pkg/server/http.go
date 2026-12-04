// Package server serves the probes and /metrics. It runs outside leader election.
package server

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/sirupsen/logrus"
)

// shutdownTimeout is how long a stop waits for the requests in flight. The tests shorten it.
var shutdownTimeout = 5 * time.Second

type Server struct {
	srv   *http.Server
	ready atomic.Bool
}

func New(addr string, reg *prometheus.Registry) *Server {
	s := &Server{}
	mux := http.NewServeMux()
	// Liveness only says the process is alive: it must answer while the discovery gate waits.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	// Readiness is "the DNSEndpoint API is served". It never depends on the leader Lease.
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.ready.Load() {
			http.Error(w, "the DNSEndpoint API is not served yet", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg}))
	s.srv = &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	return s
}

// SetReady makes /readyz answer 200. The discovery gate calls it once the DNSEndpoint API is served.
func (s *Server) SetReady() { s.ready.Store(true) }

// Run serves until ctx ends, then shuts down. A connection still open at the deadline, such as a scrape in
// flight or one that has not sent a request yet (Shutdown leaves those open until they are 5 s old), is
// closed: the stop was asked for, so it is not an error.
func (s *Server) Run(ctx context.Context) error {
	logrus.Infof("Starting HTTP server on %s", s.srv.Addr)
	errCh := make(chan error, 1)
	go func() { errCh <- s.srv.ListenAndServe() }()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := s.srv.Shutdown(shutdownCtx); err != nil {
		logrus.WithError(err).Warn("HTTP server did not drain, closing the remaining connections")
		_ = s.srv.Close()
	}
	if err := <-errCh; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
