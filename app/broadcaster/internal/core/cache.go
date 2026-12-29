package core

import (
	"context"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-util/errors"
)

// RouteTableCache provides optional hints that expire on lookup.
type RouteTableCache struct {
	routeTable routetable.ReadOnlyRouteTable
	cache      sync.Map // routeTableKey -> *CacheEntry
	cacheTTL   time.Duration
}

func NewRouteTableCache(routeTable routetable.ReadOnlyRouteTable, _ string, cacheTTL time.Duration) *RouteTableCache {
	return &RouteTableCache{routeTable: routeTable, cacheTTL: cacheTTL}
}

func (*RouteTableCache) Stop(context.Context) error {
	return nil
}

func (c *RouteTableCache) buildCacheKey(uid int64, color string) string {
	return c.routeTable.BuildKey(color, uid)
}

func (c *RouteTableCache) get(ctx context.Context, uid int64, color string) (string, error) {
	cacheKey := c.buildCacheKey(uid, color)

	if value, exists := c.cache.Load(cacheKey); exists {
		entry := value.(*CacheEntry)
		if !entry.IsExpired() {
			return entry.Value, nil
		}

		c.cache.Delete(cacheKey)
	}

	endpoint, err := c.routeTable.Get(ctx, color, uid)
	if err != nil {
		return "", errors.WithMessage(err, "failed to get route from table")
	}

	c.updateCache(cacheKey, endpoint)

	return endpoint, nil
}

func (c *RouteTableCache) updateCache(cacheKey, endpoint string) {
	c.cache.Store(cacheKey, NewCacheEntry(endpoint, c.cacheTTL))
}

// BuildKey returns the key for given color and oid
func (c *RouteTableCache) BuildKey(color string, oid int64) string {
	return c.routeTable.BuildKey(color, oid)
}

// GetCacheSize returns the current cache size for monitoring
func (c *RouteTableCache) GetCacheSize() int {
	count := 0
	c.cache.Range(func(key, value any) bool {
		count++
		return true
	})
	return count
}

// GetCacheStats returns detailed cache statistics
func (c *RouteTableCache) GetCacheStats() map[string]any {
	totalEntries := 0
	expiredEntries := 0

	c.cache.Range(func(key, value any) bool {
		totalEntries++
		entry := value.(*CacheEntry)
		if entry.IsExpired() {
			expiredEntries++
		}
		return true
	})

	return map[string]any{
		"total_entries":   totalEntries,
		"expired_entries": expiredEntries,
		"cache_ttl_ms":    c.cacheTTL.Milliseconds(),
	}
}

// ClearCache removes all entries from the cache (useful for testing)
func (c *RouteTableCache) ClearCache() {
	c.cache.Range(func(key, value any) bool {
		c.cache.Delete(key)
		return true
	})
}

type CacheEntry struct {
	Value     string
	ExpiresAt time.Time
}

func NewCacheEntry(value string, ttl time.Duration) *CacheEntry {
	return &CacheEntry{
		Value:     value,
		ExpiresAt: time.Now().Add(ttl),
	}
}

func (e *CacheEntry) IsExpired() bool {
	return time.Now().After(e.ExpiresAt)
}
