package cacheindex

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
)

// assertSieveInvariants checks internal doubly-linked list and map consistency.
func assertSieveInvariants[K comparable, V any](t *testing.T, c *sieveCache[K, V]) {
	t.Helper()
	c.mu.RLock()
	defer c.mu.RUnlock()

	if len(c.items) > c.cap && c.cap >= 0 {
		t.Fatalf("len(items) = %d exceeds cap %d", len(c.items), c.cap)
	}
	if len(c.items) == 0 {
		if c.head != nil || c.tail != nil || c.hand != nil {
			t.Fatalf("empty cache has non-nil pointers: head=%v tail=%v hand=%v", c.head, c.tail, c.hand)
		}
		return
	}
	if c.head == nil || c.tail == nil {
		t.Fatalf("non-empty cache missing head/tail: head=%v tail=%v", c.head, c.tail)
	}
	if c.head.prev != nil {
		t.Fatalf("head.prev is non-nil")
	}
	if c.tail.next != nil {
		t.Fatalf("tail.next is non-nil")
	}

	count := 0
	handSeen := c.hand == nil
	seen := make(map[K]bool, len(c.items))
	for n := c.head; n != nil; n = n.next {
		count++
		if count > len(c.items) {
			t.Fatalf("cycle detected in doubly-linked list")
		}
		if n.next != nil && n.next.prev != n {
			t.Fatalf("broken next.prev link at key %v", n.key)
		}
		if n.next == nil && n != c.tail {
			t.Fatalf("last node does not match tail")
		}
		if c.items[n.key] != n {
			t.Fatalf("map mismatch for key %v", n.key)
		}
		if n == c.hand {
			handSeen = true
		}
		seen[n.key] = true
	}
	if count != len(c.items) {
		t.Fatalf("list length %d != map length %d", count, len(c.items))
	}
	if !handSeen {
		t.Fatalf("hand pointer does not reference a live node")
	}
}

func TestSieveEvictionOrderAndVisitedPromotion(t *testing.T) {
	c := newSieveCache[string, int](3)
	c.Put("a", 1)
	c.Put("b", 2)
	c.Put("c", 3)
	// List head->tail: [c(0), b(0), a(0)], hand=nil.
	// Touch "a": sets a.visited=true without moving it.
	if v, ok := c.Get("a"); !ok || v != 1 {
		t.Fatalf("Get(a) = %d, %v; want 1, true", v, ok)
	}
	// Inserting "d" starts hand at tail ("a"), clears a.visited, moves to "b",
	// evicts "b", sets hand to "c", and inserts "d" at head.
	c.Put("d", 4)
	assertSieveInvariants(t, c)
	if _, ok := c.Get("b"); ok {
		t.Fatal("expected unvisited b to be evicted")
	}
	// Notice we did not re-touch "a" or "c"; list is [d(0), c(0), a(0)], hand="c".
	// Inserting "e" scans from hand ("c"), evicts "c" (not "a"!).
	c.Put("e", 5)
	assertSieveInvariants(t, c)
	if _, ok := c.Get("c"); ok {
		t.Fatal("expected c at hand pointer to be evicted next")
	}
	for _, want := range []string{"a", "d", "e"} {
		if _, ok := c.Get(want); !ok {
			t.Fatalf("expected %q to survive", want)
		}
	}
}

func TestSieveAllVisitedAndCapacityOne(t *testing.T) {
	c := newSieveCache[string, int](1)
	c.Put("only", 1)
	if v, ok := c.Get("only"); !ok || v != 1 {
		t.Fatalf("Get(only) = %d, %v", v, ok)
	}
	c.Put("next", 2)
	assertSieveInvariants(t, c)
	if _, ok := c.Get("only"); ok {
		t.Fatal("only should have been evicted")
	}
	if v, ok := c.Get("next"); !ok || v != 2 {
		t.Fatalf("Get(next) = %d, %v", v, ok)
	}

	// Capacity 3 where every entry is visited: hand wraps cleanly without looping.
	c3 := newSieveCache[int, int](3)
	for i := range 3 {
		c3.Put(i, i)
		c3.Get(i)
	}
	c3.Put(99, 99)
	assertSieveInvariants(t, c3)
	if c3.Len() != 3 {
		t.Fatalf("Len = %d, want 3", c3.Len())
	}

	// Zero capacity is a safe no-op.
	disabled := newSieveCache[string, int](0)
	disabled.Put("x", 1)
	if disabled.Len() != 0 {
		t.Fatalf("disabled cache Len = %d, want 0", disabled.Len())
	}
	if _, ok := disabled.Get("x"); ok {
		t.Fatal("disabled cache returned hit")
	}
}

func TestSieveDeleteAndKeepOnlyBounds(t *testing.T) {
	c := newSieveCache[string, int](4)
	c.Put("p/1", 1)
	c.Put("p/2", 2)
	c.Put("q/1", 3)
	c.Put("p/3", 4)
	// Trigger eviction once so hand points into the middle of the list.
	c.Get("p/1")
	c.Put("p/4", 5)
	assertSieveInvariants(t, c)

	// Delete the node hand currently points to, head, and tail.
	if c.hand != nil {
		handKey := c.hand.key
		if !c.Delete(handKey) {
			t.Fatalf("Delete(%q) returned false", handKey)
		}
		assertSieveInvariants(t, c)
	}
	if c.Delete("missing") {
		t.Fatal("Delete(missing) returned true")
	}

	c.Put("p/keep", 10)
	c.Put("p/drop", 11)
	c.Put("q/other", 12)
	c.KeepOnly(func(k string) bool { return strings.HasPrefix(k, "p/") }, map[string]bool{"p/keep": true})
	assertSieveInvariants(t, c)
	if _, ok := c.Get("p/keep"); !ok {
		t.Fatal("p/keep was dropped by KeepOnly")
	}
	if _, ok := c.Get("p/drop"); ok {
		t.Fatal("p/drop survived KeepOnly")
	}
	if _, ok := c.Get("q/other"); !ok {
		t.Fatal("q/other outside scope was dropped by KeepOnly")
	}

	c.Clear()
	assertSieveInvariants(t, c)
	if c.Len() != 0 {
		t.Fatalf("Len after Clear = %d", c.Len())
	}
}

func TestSieveUpsert(t *testing.T) {
	c := newSieveCache[string, []int](4)
	c.Upsert("k", func(cur []int, exists bool) ([]int, bool) {
		if exists {
			t.Fatal("expected absent")
		}
		return []int{1}, true
	})
	c.Upsert("k", func(cur []int, exists bool) ([]int, bool) {
		if !exists || len(cur) != 1 || cur[0] != 1 {
			t.Fatalf("unexpected cur=%v exists=%v", cur, exists)
		}
		return []int{1, 2}, true
	})
	if got, ok := c.Get("k"); !ok || len(got) != 2 || got[1] != 2 {
		t.Fatalf("Get(k) = %v, %v", got, ok)
	}
	c.Upsert("k", func(_ []int, _ bool) ([]int, bool) { return nil, false })
	if _, ok := c.Get("k"); ok {
		t.Fatal("Upsert with keep=false did not delete key")
	}
	assertSieveInvariants(t, c)
}

func TestSieveConcurrentAccess(t *testing.T) {
	c := newSieveCache[string, int](64)
	const workers = 16
	const ops = 2000
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(id+1), 42))
			for i := range ops {
				// Skewed key space: 80% hot (0..15), 20% cold (16..255).
				var k int
				if rng.IntN(10) < 8 {
					k = rng.IntN(16)
				} else {
					k = 16 + rng.IntN(240)
				}
				key := fmt.Sprintf("k/%d", k)
				switch i % 10 {
				case 0:
					c.Put(key, i)
				case 1:
					c.Upsert(key, func(cur int, exists bool) (int, bool) {
						return cur + 1, true
					})
				case 2:
					if k >= 32 {
						c.Delete(key)
					}
				default:
					c.Get(key)
				}
			}
		}(w)
	}
	wg.Wait()
	assertSieveInvariants(t, c)
}

func BenchmarkSieveGetParallel(b *testing.B) {
	c := newSieveCache[string, Entry](maxMetadataMemoEntries)
	keys := make([]string, 1024)
	for i := range keys {
		keys[i] = fmt.Sprintf("entries/acme/app/main/v1/k%d.0000000000000001", i)
		c.Put(keys[i], Entry{Key: keys[i], Object: keys[i]})
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			c.Get(keys[i&1023])
			i++
		}
	})
}
