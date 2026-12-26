package firecracker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
)

// fakeSnapshotter answers Prepare once release is closed. Like containerd's devmapper snapshotter,
// it ignores the caller's cancellation. A nil release answers at once.
type fakeSnapshotter struct {
	release chan struct{}
	err     error

	mu      sync.Mutex
	removed []string
}

func (f *fakeSnapshotter) Prepare(context.Context, string, string, ...snapshots.Opt) ([]mount.Mount, error) {
	if f.release != nil {
		<-f.release
	}
	return nil, f.err
}

func (f *fakeSnapshotter) Mounts(_ context.Context, key string) ([]mount.Mount, error) {
	return []mount.Mount{{Source: "/dev/mapper/" + key}}, nil
}

func (f *fakeSnapshotter) Remove(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, key)
	return nil
}

func TestRootSnapshotReturnsItsMounts(t *testing.T) {
	roots := newRootSnapshots(time.Minute)
	mounts, err := roots.create(t.Context(), t.Context(), &fakeSnapshotter{}, "root-1", "image")
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 1 || mounts[0].Source != "/dev/mapper/root-1" {
		t.Fatalf("mounts = %v", mounts)
	}
	if err := roots.stalled(); err != nil {
		t.Fatalf("a finished snapshot left the Worker stalled: %v", err)
	}
}

func TestRootSnapshotReportsContainerdsError(t *testing.T) {
	refused := errors.New("pool is out of space")
	roots := newRootSnapshots(time.Minute)
	_, err := roots.create(t.Context(), t.Context(), &fakeSnapshotter{err: refused}, "root-1", "image")
	if !errors.Is(err, refused) {
		t.Fatalf("error = %v, want %v", err, refused)
	}
	if err := roots.stalled(); err != nil {
		t.Fatalf("a refused snapshot left the Worker stalled: %v", err)
	}
}

// On 2026-12-26 a `dmsetup create` that containerd ran never returned, and every boot waited for it
// without a limit.
func TestRootSnapshotThatNeverReturnsStallsTheWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hung := &fakeSnapshotter{release: make(chan struct{})}
		roots := newRootSnapshots(2 * time.Minute)

		began := time.Now()
		_, err := roots.create(t.Context(), context.Background(), hung, "root-1", "image")
		if err == nil || !strings.Contains(err.Error(), "did not finish within 2m0s") {
			t.Fatalf("error = %v, want the snapshot timeout", err)
		}
		if waited := time.Since(began); waited != 2*time.Minute {
			t.Fatalf("the boot waited %s, want 2m0s", waited)
		}
		if err := roots.stalled(); err == nil {
			t.Fatal("the Worker still passes its snapshot check while containerd hangs")
		}

		// The next Attempt waits for containerd inside its own boot timeout.
		boot, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		if err := roots.wait(boot); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("wait = %v, want the boot timeout", err)
		}

		// Once containerd answers, the Worker recovers by itself and the late snapshot is removed.
		waiting := make(chan error, 1)
		go func() { waiting <- roots.wait(t.Context()) }()
		synctest.Wait()
		close(hung.release)
		synctest.Wait()
		if err := <-waiting; err != nil {
			t.Fatalf("wait after containerd answered = %v", err)
		}
		if err := roots.stalled(); err != nil {
			t.Fatalf("still stalled after containerd answered: %v", err)
		}
		if !slices.Equal(hung.removed, []string{"root-1"}) {
			t.Fatalf("removed = %v, want the late snapshot", hung.removed)
		}
	})
}

func TestRootSnapshotStopsWithTheBoot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hung := &fakeSnapshotter{release: make(chan struct{})}
		roots := newRootSnapshots(2 * time.Minute)
		boot, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		if _, err := roots.create(boot, context.Background(), hung, "root-1", "image"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want the boot timeout", err)
		}
		// The call is still open, but it has not run past the snapshot timeout yet.
		if err := roots.stalled(); err != nil {
			t.Fatalf("stalled after 30s: %v", err)
		}
		time.Sleep(90 * time.Second)
		if err := roots.stalled(); err == nil {
			t.Fatal("not stalled 2 minutes after the call began")
		}
		close(hung.release)
	})
}
