// Package cache provides an LRU cache with a time to live for tool results.
package cache

import (
	"container/list"
	"sync"
	"time"
)

type cacheEntry struct {
	key       string
	result    string
	createdAt time.Time
}

// SearchCache is an LRU cache of tool results, safe for concurrent use.
//
// Keys match exactly. A key holds a tool's arguments, where one digit is the
// difference between two customers' orders, so a near match is a miss.
type SearchCache struct {
	mu         sync.Mutex // Get reorders the list, so there are no pure readers
	items      map[string]*list.Element
	lru        *list.List // front = most recent
	maxEntries int
	ttl        time.Duration
}

// NewSearchCache creates a new cache with the given capacity and TTL per entry.
func NewSearchCache(maxEntries int, ttl time.Duration) *SearchCache {
	return &SearchCache{
		items:      make(map[string]*list.Element),
		lru:        list.New(),
		maxEntries: maxEntries,
		ttl:        ttl,
	}
}

// Get returns the result stored under key, unless it has expired.
func (sc *SearchCache) Get(key string) (string, bool) {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	elem, ok := sc.items[key]
	if !ok {
		return "", false
	}
	entry := elem.Value.(*cacheEntry)
	if time.Since(entry.createdAt) >= sc.ttl {
		sc.removeLocked(elem)
		return "", false
	}
	sc.lru.MoveToFront(elem)
	return entry.result, true
}

// Put stores result under key, replacing any earlier one. An empty key is
// ignored.
func (sc *SearchCache) Put(key string, result string) {
	if key == "" {
		return
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	now := time.Now()
	if elem, ok := sc.items[key]; ok {
		entry := elem.Value.(*cacheEntry)
		entry.result = result
		entry.createdAt = now
		sc.lru.MoveToFront(elem)
		return
	}

	sc.evictExpiredLocked(now)
	for sc.lru.Len() > 0 && sc.lru.Len() >= sc.maxEntries {
		sc.removeLocked(sc.lru.Back())
	}
	sc.items[key] = sc.lru.PushFront(&cacheEntry{key: key, result: result, createdAt: now})
}

func (sc *SearchCache) evictExpiredLocked(now time.Time) {
	for _, elem := range sc.items {
		if now.Sub(elem.Value.(*cacheEntry).createdAt) >= sc.ttl {
			sc.removeLocked(elem)
		}
	}
}

func (sc *SearchCache) removeLocked(elem *list.Element) {
	sc.lru.Remove(elem)
	delete(sc.items, elem.Value.(*cacheEntry).key)
}
