package cacheindex

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFlightGroupCoalescesConcurrentCallers(t *testing.T) {
	var group flightGroup[string, int]
	const callers = 32

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	results := make([]int, callers)
	errs := make([]error, callers)

	// Start leader first so we know fn is running, then launch 31 followers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[0], errs[0] = group.Do(context.Background(), "same-key", func(ctx context.Context) (int, error) {
			calls.Add(1)
			close(started)
			<-release
			return 42, nil
		})
	}()
	<-started

	for idx := 1; idx < callers; idx++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = group.Do(context.Background(), "same-key", func(ctx context.Context) (int, error) {
				calls.Add(1)
				return 99, nil
			})
		}(idx)
	}

	// Wait until all 32 waiters have attached to the single in-flight call.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		group.mu.Lock()
		call := group.calls["same-key"]
		w := 0
		if call != nil {
			w = call.waiters
		}
		group.mu.Unlock()
		if w == callers {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
	for i := range callers {
		if errs[i] != nil || results[i] != 42 {
			t.Fatalf("caller %d got (%d, %v), want (42, nil)", i, results[i], errs[i])
		}
	}
}

func TestFlightGroupPerWaiterContextCancellation(t *testing.T) {
	var group flightGroup[string, string]
	started := make(chan struct{})
	release := make(chan struct{})
	var upstreamCanceled atomic.Bool

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	followerCtx, cancelFollower := context.WithCancel(context.Background())
	defer cancelFollower()

	leaderDone := make(chan error, 1)
	go func() {
		_, err := group.Do(leaderCtx, "k", func(ctx context.Context) (string, error) {
			close(started)
			select {
			case <-ctx.Done():
				upstreamCanceled.Store(true)
				return "", ctx.Err()
			case <-release:
				return "ok", nil
			}
		})
		leaderDone <- err
	}()
	<-started

	followerResult := make(chan struct {
		val string
		err error
	}, 1)
	go func() {
		v, err := group.Do(followerCtx, "k", func(ctx context.Context) (string, error) {
			t.Error("follower unexpectedly started a second upstream call")
			return "", nil
		})
		followerResult <- struct {
			val string
			err error
		}{v, err}
	}()

	// Wait until follower has joined.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		group.mu.Lock()
		call := group.calls["k"]
		w := 0
		if call != nil {
			w = call.waiters
		}
		group.mu.Unlock()
		if w == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Cancel leader: leader returns promptly, upstream stays alive for follower.
	cancelLeader()
	select {
	case err := <-leaderDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("leader err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("leader did not return after its context was cancelled")
	}
	if upstreamCanceled.Load() {
		t.Fatal("upstream call was cancelled while follower was still waiting")
	}

	close(release)
	res := <-followerResult
	if res.err != nil || res.val != "ok" {
		t.Fatalf("follower got (%q, %v), want (\"ok\", nil)", res.val, res.err)
	}
}

func TestFlightGroupCancelsUpstreamWhenAllWaitersLeave(t *testing.T) {
	var group flightGroup[string, string]
	started := make(chan struct{})
	upstreamDone := make(chan error, 1)

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := group.Do(ctx1, "k", func(ctx context.Context) (string, error) {
			close(started)
			<-ctx.Done()
			upstreamDone <- ctx.Err()
			return "", ctx.Err()
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("waiter1 err = %v, want context.Canceled", err)
		}
	}()
	<-started

	go func() {
		defer wg.Done()
		_, err := group.Do(ctx2, "k", func(ctx context.Context) (string, error) {
			return "unexpected", nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("waiter2 err = %v, want context.Canceled", err)
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		group.mu.Lock()
		call := group.calls["k"]
		w := 0
		if call != nil {
			w = call.waiters
		}
		group.mu.Unlock()
		if w == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	cancel1()
	select {
	case err := <-upstreamDone:
		t.Fatalf("upstream cancelled early with waiter2 still active: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	cancel2()
	select {
	case err := <-upstreamDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("upstream err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("upstream was not cancelled after all waiters left")
	}
	wg.Wait()

	// A fresh caller after full cancellation starts a clean new flight.
	val, err := group.Do(context.Background(), "k", func(ctx context.Context) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "fresh", nil
	})
	if err != nil || val != "fresh" {
		t.Fatalf("fresh caller got (%q, %v), want (\"fresh\", nil)", val, err)
	}
}

func TestFlightGroupPreCanceledAndPanicRecovery(t *testing.T) {
	var group flightGroup[string, int]

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	_, err := group.Do(canceledCtx, "pre", func(ctx context.Context) (int, error) {
		called = true
		return 1, nil
	})
	if !errors.Is(err, context.Canceled) || called {
		t.Fatalf("pre-canceled Do = (%v, called=%v), want context.Canceled without running fn", err, called)
	}

	// Panic cleans up in-flight map and propagates to caller instead of deadlocking.
	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Fatalf("recovered = %v, want boom", r)
			}
		}()
		_, _ = group.Do(context.Background(), "panic-key", func(ctx context.Context) (int, error) {
			panic("boom")
		})
	}()

	v, err := group.Do(context.Background(), "panic-key", func(ctx context.Context) (int, error) {
		return 7, nil
	})
	if err != nil || v != 7 {
		t.Fatalf("subsequent call after panic = (%d, %v), want (7, nil)", v, err)
	}
}
