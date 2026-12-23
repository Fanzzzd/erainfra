package cacheindex

import (
	"sync"
	"sync/atomic"
)

type sieveNode[K comparable, V any] struct {
	key     K
	value   V
	visited atomic.Bool
	prev    *sieveNode[K, V]
	next    *sieveNode[K, V]
}

// sieveCache is a bounded, concurrency-safe cache implementing the NSDI '24
// SIEVE eviction algorithm.
//
// Lookups take only a read lock and perform no list mutation; a hit sets only
// the node's atomic visited bit. Insertions and evictions take the write lock
// and scan from a single hand pointer in O(1) amortized time. Deletions unlink
// nodes directly from the doubly-linked list so tombstones never accumulate.
type sieveCache[K comparable, V any] struct {
	mu    sync.RWMutex
	cap   int
	items map[K]*sieveNode[K, V]
	head  *sieveNode[K, V]
	tail  *sieveNode[K, V]
	hand  *sieveNode[K, V]
}

func newSieveCache[K comparable, V any](capacity int) *sieveCache[K, V] {
	if capacity < 0 {
		capacity = 0
	}
	return &sieveCache[K, V]{cap: capacity}
}

// Get returns the cached value for key and marks the node visited.
func (c *sieveCache[K, V]) Get(key K) (V, bool) {
	c.mu.RLock()
	node, ok := c.items[key]
	if !ok {
		c.mu.RUnlock()
		var zero V
		return zero, false
	}
	if !node.visited.Load() {
		node.visited.Store(true)
	}
	val := node.value
	c.mu.RUnlock()
	return val, true
}

// Put inserts or updates key. New entries start unvisited at the head of the
// list; updating an existing entry preserves its position and marks it visited.
func (c *sieveCache[K, V]) Put(key K, value V) {
	if c.cap <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[K]*sieveNode[K, V])
	}
	if node, exists := c.items[key]; exists {
		node.value = value
		node.visited.Store(true)
		return
	}
	if len(c.items) >= c.cap {
		c.evictLocked()
	}
	node := &sieveNode[K, V]{key: key, value: value}
	c.pushHeadLocked(node)
	c.items[key] = node
}

// Upsert atomically reads and updates key under the write lock. Returning
// keep=false deletes the entry when present or skips insertion when absent.
func (c *sieveCache[K, V]) Upsert(key K, fn func(current V, exists bool) (next V, keep bool)) {
	if c.cap <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if node, exists := c.items[key]; exists {
		next, keep := fn(node.value, true)
		if !keep {
			c.removeNodeLocked(node)
			delete(c.items, key)
			return
		}
		node.value = next
		node.visited.Store(true)
		return
	}
	var zero V
	next, keep := fn(zero, false)
	if !keep {
		return
	}
	if c.items == nil {
		c.items = make(map[K]*sieveNode[K, V])
	}
	if len(c.items) >= c.cap {
		c.evictLocked()
	}
	node := &sieveNode[K, V]{key: key, value: next}
	c.pushHeadLocked(node)
	c.items[key] = node
}

// Delete removes key in O(1) time and reports whether it was present.
func (c *sieveCache[K, V]) Delete(key K) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	node, ok := c.items[key]
	if !ok {
		return false
	}
	c.removeNodeLocked(node)
	delete(c.items, key)
	return true
}

// DeleteFunc removes every entry for which pred returns true and returns the
// number of removed entries.
func (c *sieveCache[K, V]) DeleteFunc(pred func(K, V) bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	removed := 0
	for node := c.head; node != nil; {
		next := node.next
		if pred(node.key, node.value) {
			c.removeNodeLocked(node)
			delete(c.items, node.key)
			removed++
		}
		node = next
	}
	return removed
}

// KeepOnly deletes every entry matching inScope whose key is not in keep.
func (c *sieveCache[K, V]) KeepOnly(inScope func(K) bool, keep map[K]bool) int {
	return c.DeleteFunc(func(key K, _ V) bool {
		return inScope(key) && !keep[key]
	})
}

// Len returns the number of live entries.
func (c *sieveCache[K, V]) Len() int {
	c.mu.RLock()
	n := len(c.items)
	c.mu.RUnlock()
	return n
}

// Cap returns the configured maximum number of entries.
func (c *sieveCache[K, V]) Cap() int {
	return c.cap
}

// Clear removes every entry and resets internal pointers.
func (c *sieveCache[K, V]) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for node := c.head; node != nil; {
		next := node.next
		node.prev = nil
		node.next = nil
		var zero V
		node.value = zero
		node = next
	}
	clear(c.items)
	c.head = nil
	c.tail = nil
	c.hand = nil
}

func (c *sieveCache[K, V]) pushHeadLocked(node *sieveNode[K, V]) {
	node.prev = nil
	node.next = c.head
	if c.head != nil {
		c.head.prev = node
	} else {
		c.tail = node
	}
	c.head = node
}

func (c *sieveCache[K, V]) removeNodeLocked(node *sieveNode[K, V]) {
	if c.hand == node {
		c.hand = node.prev
	}
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		c.head = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		c.tail = node.prev
	}
	node.prev = nil
	node.next = nil
	var zero V
	node.value = zero
}

func (c *sieveCache[K, V]) evictLocked() {
	o := c.hand
	if o == nil {
		o = c.tail
	}
	for o != nil && o.visited.Load() {
		o.visited.Store(false)
		o = o.prev
		if o == nil {
			o = c.tail
		}
	}
	if o == nil {
		return
	}
	c.hand = o.prev
	c.removeNodeLocked(o)
	delete(c.items, o.key)
}
