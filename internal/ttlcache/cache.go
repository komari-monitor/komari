package ttlcache

import (
	"sync"
	"time"
)

const (
	// DefaultExpiration uses the cache's configured default TTL.
	DefaultExpiration time.Duration = 0
	// NoExpiration disables expiration for an entry.
	NoExpiration time.Duration = -1
)

type entry[V any] struct {
	value     V
	expiresAt int64
}

// Cache is a lightweight concurrency-safe in-memory TTL map with lazy
// expiration and zero background goroutines.
type Cache[K comparable, V any] struct {
	mu                sync.RWMutex
	defaultExpiration time.Duration
	sweepInterval     time.Duration
	nextSweep         int64
	items             map[K]entry[V]
}

// New creates a Cache whose DefaultExpiration entries expire after defaultExpiration.
func New[K comparable, V any](defaultExpiration time.Duration) *Cache[K, V] {
	sweep := defaultExpiration
	if sweep <= 0 || sweep > 10*time.Minute {
		sweep = 10 * time.Minute
	} else if sweep < time.Minute {
		sweep = time.Minute
	}
	return &Cache[K, V]{
		defaultExpiration: defaultExpiration,
		sweepInterval:     sweep,
		items:             make(map[K]entry[V]),
	}
}

// Get returns the cached value when present and unexpired.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	now := time.Now().UnixNano()
	c.mu.RLock()
	it, ok := c.items[key]
	if !ok || (it.expiresAt > 0 && now >= it.expiresAt) {
		c.mu.RUnlock()
		var zero V
		return zero, false
	}
	val := it.value
	c.mu.RUnlock()
	return val, true
}

// Set stores key with value and optional TTL override (DefaultExpiration or NoExpiration).
func (c *Cache[K, V]) Set(key K, value V, ttl time.Duration) {
	if ttl == DefaultExpiration {
		ttl = c.defaultExpiration
	}
	var expiresAt int64
	now := time.Now().UnixNano()
	if ttl > 0 {
		expiresAt = now + int64(ttl)
	}
	c.mu.Lock()
	if c.nextSweep == 0 {
		c.nextSweep = now + int64(c.sweepInterval)
	} else if now >= c.nextSweep {
		c.sweepLocked(now)
		c.nextSweep = now + int64(c.sweepInterval)
	}
	c.items[key] = entry[V]{value: value, expiresAt: expiresAt}
	c.mu.Unlock()
}

// Delete removes key from the cache.
func (c *Cache[K, V]) Delete(key K) {
	c.mu.Lock()
	delete(c.items, key)
	c.mu.Unlock()
}

// DeleteFunc deletes every entry matching fn while holding the cache lock.
func (c *Cache[K, V]) DeleteFunc(fn func(key K) bool) {
	c.mu.Lock()
	for k := range c.items {
		if fn(k) {
			delete(c.items, k)
		}
	}
	c.mu.Unlock()
}

// Flush removes all entries from the cache.
func (c *Cache[K, V]) Flush() {
	c.mu.Lock()
	clear(c.items)
	c.nextSweep = 0
	c.mu.Unlock()
}

// Len returns the number of stored entries currently in the map.
func (c *Cache[K, V]) Len() int {
	c.mu.RLock()
	n := len(c.items)
	c.mu.RUnlock()
	return n
}

func (c *Cache[K, V]) sweepLocked(now int64) {
	for k, it := range c.items {
		if it.expiresAt > 0 && now >= it.expiresAt {
			delete(c.items, k)
		}
	}
}
