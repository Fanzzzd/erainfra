//go:build !windows

package meshclient

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Anyone who can write the socket's directory can swap the socket for one of their own.
func TestClientRefusesAGroupWritableSocketDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, err := New(filepath.Join(dir, "m.sock")).Status(t.Context()); err == nil || !strings.Contains(err.Error(), "writable by group or others") {
		t.Fatalf("group-writable socket directory accepted: %v", err)
	}
}

// The Hub connection and the Convex transport take the same controller lock, so whichever starts
// second fails instead of reconciling the sidecar toward a different desired view.
func TestOnlyOneControllerHoldsTheLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control", "controller.lock")
	first, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := Acquire(path); err == nil {
		_ = second.Close()
		t.Fatal("a second controller acquired the lock")
	} else if !strings.Contains(err.Error(), "already has a controller") {
		t.Fatalf("unexpected error: %v", err)
	}
	if st, err := os.Stat(filepath.Dir(path)); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("control directory must be private: %v %v", st, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Acquire(path)
	if err != nil {
		t.Fatalf("lock not released on close: %v", err)
	}
	_ = again.Close()
}

// The socket lock is per sidecar: two controllers of one socket conflict, whatever control
// directory they use, and controllers of different sidecars do not.
func TestOnlyOneControllerPerSidecarSocket(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	first, err := AcquireSocket(filepath.Join(dir, "mesh.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if second, err := AcquireSocket(filepath.Join(dir, "mesh.sock")); err == nil {
		_ = second.Close()
		t.Fatal("a second controller locked the same sidecar")
	} else if !strings.Contains(err.Error(), "already has a controller") {
		t.Fatalf("unexpected error: %v", err)
	}
	elsewhere, err := AcquireSocket(filepath.Join(other, "mesh.sock"))
	if err != nil {
		t.Fatalf("another sidecar's controller refused: %v", err)
	}
	_ = elsewhere.Close()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := AcquireSocket(filepath.Join(dir, "mesh.sock"))
	if err != nil {
		t.Fatalf("lock not released on close: %v", err)
	}
	_ = again.Close()
	if _, err := AcquireSocket(filepath.Join(dir, "missing", "mesh.sock")); err == nil {
		t.Fatal("locked a socket directory that does not exist")
	}
}
