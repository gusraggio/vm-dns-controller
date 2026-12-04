package testenv

import (
	"net/http"
	"strings"
	"sync"

	"k8s.io/client-go/rest"
)

// Request is one call a client made, with the status code of the answer.
type Request struct {
	Method, Path string
	Status       int
}

// Requests records the traffic of the clients built from Config, and can run a hook before a request leaves.
// Counting at the transport sees what the apiserver sees, so it catches loops that no unit test reaches.
type Requests struct {
	mu     sync.Mutex
	log    []Request
	before func(*http.Request)
}

// Before sets a hook that runs, on the caller's goroutine, before each request is sent.
func (r *Requests) Before(fn func(*http.Request)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.before = fn
}

// Config returns a copy of cfg whose clients report to r.
func (r *Requests) Config(cfg *rest.Config) *rest.Config {
	c := rest.CopyConfig(cfg)
	c.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			r.mu.Lock()
			before := r.before
			r.mu.Unlock()
			if before != nil {
				before(req)
			}
			resp, err := rt.RoundTrip(req)
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			r.mu.Lock()
			r.log = append(r.log, Request{Method: req.Method, Path: req.URL.Path, Status: status})
			r.mu.Unlock()
			return resp, err
		})
	})
	return c
}

// Writes returns the POST, PUT, PATCH and DELETE calls on a resource, such as "dnsendpoints", in order.
func (r *Requests) Writes(resource string) []Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Request
	for _, q := range r.log {
		if q.Method == http.MethodGet {
			continue
		}
		if parts := strings.Split(q.Path, "/"); containsSegment(parts, resource) {
			out = append(out, q)
		}
	}
	return out
}

func containsSegment(parts []string, s string) bool {
	for _, p := range parts {
		if p == s {
			return true
		}
	}
	return false
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
