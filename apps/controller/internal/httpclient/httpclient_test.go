package httpclient

import (
	"net/http"
	"testing"
	"time"
)

func TestNewConfiguresPooledTransport(t *testing.T) {
	defaultTr := http.DefaultTransport.(*http.Transport)
	defaultPerHost := defaultTr.MaxIdleConnsPerHost

	client := New(15 * time.Second)
	if client.Timeout != 15*time.Second {
		t.Fatalf("Timeout = %s, want 15s", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport = %T, want *http.Transport", client.Transport)
	}
	if tr == defaultTr {
		t.Fatal("New reused http.DefaultTransport instead of cloning it")
	}
	if tr.MaxIdleConnsPerHost != MaxIdleConnsPerHost {
		t.Fatalf("MaxIdleConnsPerHost = %d, want %d", tr.MaxIdleConnsPerHost, MaxIdleConnsPerHost)
	}
	if tr.MaxIdleConns != MaxIdleConns {
		t.Fatalf("MaxIdleConns = %d, want %d", tr.MaxIdleConns, MaxIdleConns)
	}
	if tr.IdleConnTimeout != IdleConnTimeout {
		t.Fatalf("IdleConnTimeout = %s, want %s", tr.IdleConnTimeout, IdleConnTimeout)
	}
	if defaultTr.MaxIdleConnsPerHost != defaultPerHost {
		t.Fatalf("http.DefaultTransport.MaxIdleConnsPerHost mutated to %d", defaultTr.MaxIdleConnsPerHost)
	}
}
