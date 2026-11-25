package cache

import (
	"testing"
	"time"
)

func TestLRUGetMiss(t *testing.T) {
	c := New(10)
	if _, ok := c.Get(1); ok {
		t.Fatal("expected miss on empty cache")
	}
}

func TestLRUPutGet(t *testing.T) {
	c := New(10)
	c.Put(1, "hello", time.Minute)
	v, ok := c.Get(1)
	if !ok {
		t.Fatal("expected hit")
	}
	if v != "hello" {
		t.Fatalf("got %v, want hello", v)
	}
}

func TestLRUExpiry(t *testing.T) {
	c := New(10)
	c.Put(1, "x", 10*time.Millisecond)
	time.Sleep(25 * time.Millisecond)
	if _, ok := c.Get(1); ok {
		t.Fatal("expected expiry")
	}
}

func TestLRUOverwrite(t *testing.T) {
	c := New(10)
	c.Put(1, "old", time.Minute)
	c.Put(1, "new", time.Minute)
	v, ok := c.Get(1)
	if !ok {
		t.Fatal("expected hit")
	}
	if v != "new" {
		t.Fatalf("got %v, want new", v)
	}
}

func TestLRUEviction(t *testing.T) {
	c := New(2)
	c.Put(1, "a", time.Minute)
	c.Put(2, "b", time.Minute)
	c.Put(3, "c", time.Minute) // should evict 1 (least recently used)
	if _, ok := c.Get(1); ok {
		t.Fatal("expected 1 to be evicted")
	}
	if _, ok := c.Get(2); !ok {
		t.Fatal("expected 2 to survive")
	}
	if _, ok := c.Get(3); !ok {
		t.Fatal("expected 3 to survive")
	}
}

func TestLRULRUOrder(t *testing.T) {
	c := New(2)
	c.Put(1, "a", time.Minute)
	c.Put(2, "b", time.Minute)
	c.Get(1)                   // touch 1 → 2 becomes LRU
	c.Put(3, "c", time.Minute) // should evict 2
	if _, ok := c.Get(2); ok {
		t.Fatal("expected 2 to be evicted (LRU)")
	}
	if _, ok := c.Get(1); !ok {
		t.Fatal("expected 1 to survive (recently used)")
	}
}

func TestLRUZeroMaxDefaults(t *testing.T) {
	c := New(0) // defaults to 1000 internally; should not panic on Put
	c.Put(1, "x", time.Minute)
	if _, ok := c.Get(1); !ok {
		t.Fatal("expected hit on default-sized cache")
	}
}

func BenchmarkLRUGetHit(b *testing.B) {
	c := New(1024)
	c.Put(1, "value", time.Minute)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := c.Get(1); !ok {
			b.Fatal("miss")
		}
	}
}

func BenchmarkLRUGetMiss(b *testing.B) {
	c := New(1024)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, ok := c.Get(1); ok {
			b.Fatal("hit")
		}
	}
}

func BenchmarkLRUPutEvicting(b *testing.B) {
	c := New(64)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c.Put(uint64(i), "value", time.Minute)
	}
}

func TestLRUScopedLimitEvictsOwnScopeOnly(t *testing.T) {
	c := New(100)
	c.SetScopeLimit("app", 2)
	c.SetScopeLimit("media", 5)

	for i := uint64(0); i < 2; i++ {
		c.PutScoped(i, "app", i, time.Minute)
	}
	for i := uint64(10); i < 14; i++ {
		c.PutScoped(i, "media", i, time.Minute)
	}
	// Touching 0 makes it the most recently used app entry, so the third app
	// entry must evict 1 and nothing from media.
	if _, ok := c.Get(0); !ok {
		t.Fatal("app entry 0 must be cached before a third put")
	}
	c.PutScoped(2, "app", 2, time.Minute)
	if _, ok := c.Get(1); ok {
		t.Fatal("app exceeded its own budget: its least recently used entry must be evicted")
	}
	if _, ok := c.Get(0); !ok {
		t.Fatal("the more recently used app entry must survive")
	}
	for i := uint64(10); i < 14; i++ {
		if _, ok := c.Get(i); !ok {
			t.Fatalf("media entry %d was evicted by an app write", i)
		}
	}
}

func TestLRUScopedLimitZeroRemovesTheBound(t *testing.T) {
	c := New(100)
	c.SetScopeLimit("app", 1)
	c.PutScoped(1, "app", "one", time.Minute)
	c.PutScoped(2, "app", "two", time.Minute)
	if _, ok := c.Get(1); ok {
		t.Fatal("budget of 1 must have evicted the first entry")
	}

	c.SetScopeLimit("app", 0)
	c.PutScoped(3, "app", "three", time.Minute)
	c.PutScoped(4, "app", "four", time.Minute)
	if _, ok := c.Get(3); !ok {
		t.Fatal("without a scope limit only the global bound applies")
	}
}

func TestLRUScopeRefilesOnOverwrite(t *testing.T) {
	c := New(100)
	c.SetScopeLimit("app", 1)
	c.PutScoped(1, "media", "v", time.Minute)
	c.PutScoped(1, "app", "v2", time.Minute)
	c.PutScoped(2, "app", "v3", time.Minute)
	if _, ok := c.Get(1); ok {
		t.Fatal("the entry was re-filed under app and must count against its budget")
	}
}
