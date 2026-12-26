//go:build linux

package firecracker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/pkg/namespaces"
)

func TestCleanupReleasesTheLeaseAfterTheCallersContextEnded(t *testing.T) {
	workDir := t.TempDir()
	console, err := os.Create(filepath.Join(workDir, "console.log"))
	if err != nil {
		t.Fatal(err)
	}
	released := false
	lease := &machineLease{
		namespace: "runner-center",
		cancelVMM: func() {},
		console:   console,
		workDir:   workDir,
		releaseLease: func(ctx context.Context) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, bounded := ctx.Deadline(); !bounded {
				t.Error("the lease release has no deadline of its own")
			}
			if namespace, _ := namespaces.Namespace(ctx); namespace != "runner-center" {
				t.Errorf("namespace = %q, want runner-center", namespace)
			}
			released = true
			return nil
		},
	}
	// The VMM exit and the egress cleanup can use up the caller's whole budget.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := lease.cleanup(ctx, false); err != nil || !released {
		t.Fatalf("cleanup = %v, lease released %v; want nil, true", err, released)
	}
}
