//go:build linux

package firecracker

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func startFakeFirecrackerSocket(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	socketPath := filepath.Join(t.TempDir(), "firecracker.sock")
	var lc net.ListenConfig
	listener, err := lc.Listen(context.Background(), "unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return socketPath
}

func TestPatchMachineHugePages(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	socket := startFakeFirecrackerSocket(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.WriteHeader(http.StatusNoContent)
	})

	if err := patchMachineHugePages(context.Background(), socket); err != nil {
		t.Fatalf("patchMachineHugePages() error: %v", err)
	}
	if gotMethod != http.MethodPatch || gotPath != "/machine-config" || gotBody != `{"huge_pages":"2M"}` {
		t.Fatalf("request = %s %s %s; want PATCH /machine-config {\"huge_pages\":\"2M\"}", gotMethod, gotPath, gotBody)
	}

	rejectSocket := startFakeFirecrackerSocket(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"fault_message":"unknown field huge_pages"}`))
	})
	err := patchMachineHugePages(context.Background(), rejectSocket)
	if err == nil || !strings.Contains(err.Error(), "unknown field huge_pages") {
		t.Fatalf("patchMachineHugePages() on 400 = %v, want fault_message", err)
	}
}

func TestPutEntropyDevice(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	socket := startFakeFirecrackerSocket(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.WriteHeader(http.StatusNoContent)
	})

	if err := putEntropyDevice(context.Background(), socket); err != nil {
		t.Fatalf("putEntropyDevice() error: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/entropy" || gotBody != `{}` {
		t.Fatalf("request = %s %s %s; want PUT /entropy {}", gotMethod, gotPath, gotBody)
	}

	missingSocket := filepath.Join(t.TempDir(), "absent.sock")
	if err := putEntropyDevice(context.Background(), missingSocket); err == nil {
		t.Fatal("putEntropyDevice() succeeded against missing socket")
	}
}
