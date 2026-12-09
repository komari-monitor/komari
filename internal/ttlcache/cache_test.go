package ttlcache

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCacheGetSetDeleteAndExpiry(t *testing.T) {
	c := New[string, int](50 * time.Millisecond)
	c.Set("k1", 10, DefaultExpiration)
	c.Set("k2", 20, NoExpiration)
	c.Set("prefix:a", 1, DefaultExpiration)
	c.Set("prefix:b", 2, DefaultExpiration)

	if v, ok := c.Get("k1"); !ok || v != 10 {
		t.Fatalf("Get(k1) = (%d, %v), want (10, true)", v, ok)
	}
	c.DeleteFunc(func(k string) bool { return strings.HasPrefix(k, "prefix:") })
	if _, ok := c.Get("prefix:a"); ok {
		t.Fatal("DeleteFunc left prefix:a")
	}

	time.Sleep(70 * time.Millisecond)
	if _, ok := c.Get("k1"); ok {
		t.Fatal("expected k1 to expire")
	}
	if v, ok := c.Get("k2"); !ok || v != 20 {
		t.Fatalf("expected NoExpiration k2=20, got (%d, %v)", v, ok)
	}

	// Trigger opportunistic sweep by advancing nextSweep to the past.
	c.mu.Lock()
	c.nextSweep = time.Now().Add(-time.Second).UnixNano()
	c.mu.Unlock()
	c.Set("k3", 30, DefaultExpiration)
	if got := c.Len(); got != 2 {
		t.Fatalf("Len after sweep = %d, want 2 (k2, k3)", got)
	}

	c.Delete("k2")
	if _, ok := c.Get("k2"); ok {
		t.Fatal("expected k2 deleted")
	}
	c.Flush()
	if got := c.Len(); got != 0 {
		t.Fatalf("Len after Flush = %d, want 0", got)
	}
}

func TestCacheConcurrency(t *testing.T) {
	c := New[string, int](time.Minute)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				k := fmt.Sprintf("k-%d-%d", id, i%10)
				c.Set(k, i, DefaultExpiration)
				_, _ = c.Get(k)
				if i%15 == 0 {
					c.Delete(k)
				}
			}
		}(g)
	}
	wg.Wait()
}
