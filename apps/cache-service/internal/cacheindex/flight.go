package cacheindex

import (
	"context"
	"sync"
)

type flightCall[V any] struct {
	done     chan struct{}
	val      V
	err      error
	panicked bool
	panicVal any
	waiters  int
	cancel   context.CancelFunc
}

// flightGroup coalesces concurrent in-flight calls sharing key K.
//
// Each waiter honors its own ctx.Done() without cancelling other waiters. The
// shared upstream context passed to fn is cancelled only after every waiter
// has cancelled.
type flightGroup[K comparable, V any] struct {
	mu    sync.Mutex
	calls map[K]*flightCall[V]
}

// Do runs fn once for concurrent callers with the same key and returns its
// result to every waiter whose context remains active.
func (g *flightGroup[K, V]) Do(ctx context.Context, key K, fn func(context.Context) (V, error)) (V, error) {
	if err := ctx.Err(); err != nil {
		var zero V
		return zero, err
	}

	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[K]*flightCall[V])
	}
	call, ok := g.calls[key]
	if ok {
		call.waiters++
		g.mu.Unlock()
	} else {
		callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &flightCall[V]{
			done:    make(chan struct{}),
			waiters: 1,
			cancel:  cancel,
		}
		g.calls[key] = call
		g.mu.Unlock()

		go func() {
			defer func() {
				if r := recover(); r != nil {
					call.panicked = true
					call.panicVal = r
				}
				g.mu.Lock()
				if g.calls[key] == call {
					delete(g.calls, key)
				}
				g.mu.Unlock()
				call.cancel()
				close(call.done)
			}()
			call.val, call.err = fn(callCtx)
		}()
	}

	select {
	case <-call.done:
		if call.panicked {
			panic(call.panicVal)
		}
		return call.val, call.err
	case <-ctx.Done():
		g.mu.Lock()
		call.waiters--
		if call.waiters == 0 {
			if g.calls[key] == call {
				delete(g.calls, key)
			}
			call.cancel()
		}
		g.mu.Unlock()
		var zero V
		return zero, ctx.Err()
	}
}
