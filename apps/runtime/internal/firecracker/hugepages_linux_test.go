//go:build linux

package firecracker

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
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

func TestReadProcessHugePages2M(t *testing.T) {
	procRoot := t.TempDir()
	pidDir := filepath.Join(procRoot, "4242")
	if err := os.MkdirAll(pidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	status := "Name:\tfirecracker\nVmRSS:\t  12345 kB\nHugetlbPages:\t  204800 kB\n"
	if err := os.WriteFile(filepath.Join(pidDir, "status"), []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readProcessHugePages2M(procRoot, 4242); got != 100 {
		t.Fatalf("readProcessHugePages2M() = %d, want 100", got)
	}
	if got := readProcessHugePages2M(procRoot, 9999); got != 0 {
		t.Fatalf("missing pid readProcessHugePages2M() = %d, want 0", got)
	}
	if got := readProcessHugePages2M(procRoot, 0); got != 0 {
		t.Fatalf("pid 0 readProcessHugePages2M() = %d, want 0", got)
	}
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

func TestConfigureMachineHugePagesAmbiguousFailure(t *testing.T) {
	newPool := func(t *testing.T, mode string) (*hugePagePool, *hugePageReservation) {
		t.Helper()
		pool, err := newHugePagePool(mode, func() (hugePageStats, error) {
			return hugePageStats{TotalPages: 1024, FreePages: 1024}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := pool.Reserve(1024)
		if err != nil || res == nil {
			t.Fatalf("Reserve(1024) = %v, %v", res, err)
		}
		return pool, res
	}

	dropConnection := func(w http.ResponseWriter) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}

	t.Run("confirmed 400 in auto releases reservation and continues", func(t *testing.T) {
		pool, res := newPool(t, HugePagesAuto)
		socket := startFakeFirecrackerSocket(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"fault_message":"unsupported"}`))
		})
		if err := configureMachineHugePages(context.Background(), socket, HugePagesAuto, res, "vm-1"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pool.CommittedPages() != 0 {
			t.Fatalf("committed = %d, want 0 after confirmed 400", pool.CommittedPages())
		}
	})

	t.Run("ambiguous PATCH that applied 2M retains reservation in auto", func(t *testing.T) {
		pool, res := newPool(t, HugePagesAuto)
		socket := startFakeFirecrackerSocket(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				dropConnection(w)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"vcpu_count":2,"mem_size_mib":1024,"huge_pages":"2M"}`))
		})
		if err := configureMachineHugePages(context.Background(), socket, HugePagesAuto, res, "vm-2"); err != nil {
			t.Fatalf("unexpected error when GET confirms 2M: %v", err)
		}
		if pool.CommittedPages() != 512 {
			t.Fatalf("committed = %d, want 512 retained after ambiguous PATCH applied 2M", pool.CommittedPages())
		}
		res.Release()
	})

	t.Run("ambiguous PATCH that stayed None releases reservation in auto", func(t *testing.T) {
		pool, res := newPool(t, HugePagesAuto)
		socket := startFakeFirecrackerSocket(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				dropConnection(w)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"vcpu_count":2,"mem_size_mib":1024,"huge_pages":"None"}`))
		})
		if err := configureMachineHugePages(context.Background(), socket, HugePagesAuto, res, "vm-3"); err != nil {
			t.Fatalf("unexpected error when GET confirms None: %v", err)
		}
		if pool.CommittedPages() != 0 {
			t.Fatalf("committed = %d, want 0 after GET confirms None", pool.CommittedPages())
		}
	})

	t.Run("ambiguous PATCH with missing or empty huge_pages keeps reservation and aborts boot", func(t *testing.T) {
		for _, body := range []string{
			`{"vcpu_count":2,"mem_size_mib":1024}`,
			`{"vcpu_count":2,"mem_size_mib":1024,"huge_pages":null}`,
			`{"vcpu_count":2,"mem_size_mib":1024,"huge_pages":""}`,
		} {
			pool, res := newPool(t, HugePagesAuto)
			socket := startFakeFirecrackerSocket(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					dropConnection(w)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			})
			if err := configureMachineHugePages(context.Background(), socket, HugePagesAuto, res, "vm-unknown"); err == nil {
				t.Fatalf("expected error for unknown huge_pages response %s", body)
			}
			if pool.CommittedPages() != 512 {
				t.Fatalf("committed = %d for %s, want 512 kept held until VMM exit", pool.CommittedPages(), body)
			}
			res.Release()
		}
	})

	t.Run("ambiguous PATCH with failing GET keeps reservation and aborts boot", func(t *testing.T) {
		pool, res := newPool(t, HugePagesAuto)
		socket := startFakeFirecrackerSocket(t, func(w http.ResponseWriter, _ *http.Request) {
			dropConnection(w)
		})
		if err := configureMachineHugePages(context.Background(), socket, HugePagesAuto, res, "vm-4"); err == nil {
			t.Fatal("expected error when both PATCH and GET fail")
		}
		if pool.CommittedPages() != 512 {
			t.Fatalf("committed = %d, want 512 kept held until VMM exit", pool.CommittedPages())
		}
		res.Release()
	})

	t.Run("ambiguous PATCH in 2m mode keeps reservation held and fails", func(t *testing.T) {
		pool, res := newPool(t, HugePages2M)
		socket := startFakeFirecrackerSocket(t, func(w http.ResponseWriter, _ *http.Request) {
			dropConnection(w)
		})
		if err := configureMachineHugePages(context.Background(), socket, HugePages2M, res, "vm-5"); err == nil {
			t.Fatal("expected error in 2m mode")
		}
		if pool.CommittedPages() != 512 {
			t.Fatalf("committed = %d, want 512 kept held until VMM exit", pool.CommittedPages())
		}
		res.Release()
	})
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
