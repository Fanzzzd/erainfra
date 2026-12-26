package firecracker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
)

// rootSnapshotTimeout is how long containerd may take to make one root snapshot.
//
// It is longer than nearly every whole start, of which the snapshot is one step: on ubuntu0 from
// 2026-12-12 to 2026-12-26, 369 randomly drawn Attempts took a median of 8.3 s and a 99th percentile
// of 114.5 s from the claim to the job's first step, start budget holds included. It is shorter than
// the 300 s boot timeout, so a hang is reported as a snapshot that did not finish.
const rootSnapshotTimeout = 2 * time.Minute

// rootSnapshotCleanupTimeout bounds the removal of a snapshot that finished after its boot gave up.
const rootSnapshotCleanupTimeout = 30 * time.Second

// rootSnapshotter is the part of containerd's snapshotter a root snapshot needs.
type rootSnapshotter interface {
	Prepare(ctx context.Context, key, parent string, opts ...snapshots.Opt) ([]mount.Mount, error)
	Mounts(ctx context.Context, key string) ([]mount.Mount, error)
	Remove(ctx context.Context, key string) error
}

// rootSnapshots makes root snapshots and tracks the calls containerd has not answered.
//
// containerd does not stop a device-mapper command when its caller gives up, and it holds the
// snapshotter's write lock while the command runs, so one hung command blocks every later snapshot.
// A cancelled call would hide that. create therefore stops waiting but leaves the call open, and the
// Worker counts as stalled until containerd answers it, which it also does by restarting.
type rootSnapshots struct {
	timeout time.Duration

	mu       sync.Mutex
	open     map[*openSnapshot]struct{}
	answered chan struct{}
}

type openSnapshot struct{ started time.Time }

func newRootSnapshots(timeout time.Duration) *rootSnapshots {
	return &rootSnapshots{
		timeout:  timeout,
		open:     make(map[*openSnapshot]struct{}),
		answered: make(chan struct{}),
	}
}

// create makes the writable root snapshot key on top of parent and returns its mounts. It returns
// when containerd answers, when ctx ends, or after the timeout. callContext carries the containerd
// namespace and lease and must outlive ctx; a snapshot that finishes after create gave up is removed.
func (s *rootSnapshots) create(
	ctx, callContext context.Context, snapshotter rootSnapshotter, key, parent string,
) ([]mount.Mount, error) {
	type answer struct {
		mounts []mount.Mount
		err    error
	}
	answers := make(chan answer)
	abandoned := make(chan struct{})
	call := s.begin()
	go func() {
		var result answer
		if _, err := snapshotter.Prepare(callContext, key, parent); err != nil {
			result.err = fmt.Errorf("prepare writable root snapshot: %w", err)
		} else if result.mounts, err = snapshotter.Mounts(callContext, key); err != nil {
			result.err = fmt.Errorf("resolve root snapshot: %w", err)
		}
		s.finish(call)
		select {
		case answers <- result:
		case <-abandoned:
			cleanupContext, cancel := context.WithTimeout(callContext, rootSnapshotCleanupTimeout)
			defer cancel()
			// Best effort: the boot released the lease, so containerd also collects it.
			_ = snapshotter.Remove(cleanupContext, key)
		}
	}()

	timer := time.NewTimer(s.timeout)
	defer timer.Stop()
	select {
	case result := <-answers:
		return result.mounts, result.err
	case <-ctx.Done():
		close(abandoned)
		return nil, fmt.Errorf("prepare writable root snapshot: %w", ctx.Err())
	case <-timer.C:
		close(abandoned)
		return nil, fmt.Errorf("prepare writable root snapshot: containerd did not finish within %s", s.timeout)
	}
}

func (s *rootSnapshots) begin() *openSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	call := &openSnapshot{started: time.Now()}
	s.open[call] = struct{}{}
	return call
}

func (s *rootSnapshots) finish(call *openSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.open, call)
	close(s.answered)
	s.answered = make(chan struct{})
}

// stalled returns an error while containerd has left a root snapshot unanswered past the timeout.
func (s *rootSnapshots) stalled() error {
	_, err := s.state()
	return err
}

// state returns stalled's error and a channel that closes when containerd answers any open call.
func (s *rootSnapshots) state() (answered <-chan struct{}, stall error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldest time.Duration
	for call := range s.open {
		oldest = max(oldest, time.Since(call.started))
	}
	if oldest < s.timeout {
		return s.answered, nil
	}
	return s.answered, fmt.Errorf("containerd has not finished a root snapshot for %s", oldest.Round(time.Second))
}

// wait blocks while root snapshots are stalled. A start waits instead of failing: a failed Attempt
// is replaced at once, and its replacement would come back to this Worker until the Agent's next
// readiness report takes the Worker out.
func (s *rootSnapshots) wait(ctx context.Context) error {
	for {
		answered, stall := s.state()
		if stall == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(stall, ctx.Err())
		case <-answered:
		}
	}
}
