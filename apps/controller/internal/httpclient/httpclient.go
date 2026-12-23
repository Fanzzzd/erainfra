// Package httpclient owns the controller's pooled HTTP transport settings.
package httpclient

import (
	"net/http"
	"time"
)

const (
	// MaxIdleConnsPerHost keeps a burst of concurrent controller requests warm
	// on one host instead of falling back to net/http's default of 2.
	MaxIdleConnsPerHost = 32
	// MaxIdleConns bounds total idle keep-alive sockets across hosts.
	MaxIdleConns = 64
	// IdleConnTimeout closes idle sockets after this period of inactivity.
	IdleConnTimeout = 90 * time.Second
)

// NewTransport clones http.DefaultTransport with connection-pool limits sized
// for concurrent scale-set dispatch against one Convex, GitHub, or cache host.
func NewTransport() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = MaxIdleConns
	tr.MaxIdleConnsPerHost = MaxIdleConnsPerHost
	tr.IdleConnTimeout = IdleConnTimeout
	return tr
}

// New returns an http.Client backed by NewTransport and the given timeout.
func New(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: NewTransport(),
	}
}
