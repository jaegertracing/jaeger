// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package cache

import (
	"container/list"
	"reflect"
	"sync"
	"time"
)

// LRU is a concurrent fixed size cache that evicts elements in LRU order as well as by TTL.
type LRU struct {
	mux      sync.Mutex
	byAccess *list.List
	byKey    map[string]*list.Element
	maxSize  int
	ttl      time.Duration
	TimeNow  func() time.Time
	onEvict  EvictCallback
}

// NewLRUWithOptions creates a new LRU cache with the given options.
func NewLRUWithOptions(maxSize int, opts *Options) *LRU {
	if opts == nil {
		opts = &Options{}
	}
	if opts.TimeNow == nil {
		opts.TimeNow = time.Now
	}
	return &LRU{
		byAccess: list.New(),
		byKey:    make(map[string]*list.Element, opts.InitialCapacity),
		ttl:      opts.TTL,
		maxSize:  maxSize,
		TimeNow:  opts.TimeNow,
		onEvict:  opts.OnEvict,
	}
}

// Get retrieves the value stored under the given key
func (c *LRU) Get(key string) any {
	c.mux.Lock()
	defer c.mux.Unlock()

	elt := c.byKey[key]
	if elt == nil {
		return nil
	}

	if c.evictIfExpired(elt) {
		return nil
	}

	cacheEntry := elt.Value.(*cacheEntry)
	c.byAccess.MoveToFront(elt)
	return cacheEntry.value
}

// Put puts a new value associated with a given key, returning the existing value (if present)
func (c *LRU) Put(key string, value any) any {
	c.mux.Lock()
	defer c.mux.Unlock()
	elt := c.byKey[key]
	return c.putWithMutexHold(key, value, elt)
}

// CompareAndSwap puts a new value associated with a given key if existing value matches oldValue.
// It returns itemInCache as the element in cache after the function is executed and replaced as true if value is replaced, false otherwise.
func (c *LRU) CompareAndSwap(key string, oldValue, newValue any) (itemInCache any, replaced bool) {
	c.mux.Lock()
	defer c.mux.Unlock()

	elt := c.byKey[key]
	if elt != nil && c.evictIfExpired(elt) {
		elt = nil
	}

	// If entry not found, old value should be nil
	if elt == nil && oldValue != nil {
		return nil, false
	}

	if elt != nil {
		// Entry found, compare it with that you expect.
		entry := elt.Value.(*cacheEntry)
		if !cacheValuesEqual(entry.value, oldValue) {
			return entry.value, false
		}
	}
	c.putWithMutexHold(key, newValue, elt)
	return newValue, true
}

// cacheValuesEqual reports whether two cache values are equal. The Cache
// interface accepts values of any type, and comparing interface values whose
// dynamic type is uncomparable (such as slices or maps) with == panics, so
// values of uncomparable types are compared with reflect.DeepEqual instead.
func cacheValuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	if reflect.TypeOf(a).Comparable() {
		return a == b
	}
	return reflect.DeepEqual(a, b)
}

// evictIfExpired removes elt if its entry has passed its TTL, calling onEvict the
// same way everywhere this check is needed. Returns true if elt was evicted, so the
// caller can treat the key as absent.
// Caller is expected to hold the c.mux mutex before calling.
func (c *LRU) evictIfExpired(elt *list.Element) bool {
	entry := elt.Value.(*cacheEntry)
	if entry.expiration.IsZero() || !c.TimeNow().After(entry.expiration) {
		return false
	}
	if c.onEvict != nil {
		c.onEvict(entry.key, entry.value)
	}
	c.byAccess.Remove(elt)
	delete(c.byKey, entry.key)
	return true
}

// putWithMutexHold populates the cache and returns the inserted value.
// Caller is expected to hold the c.mut mutex before calling.
func (c *LRU) putWithMutexHold(key string, value any, elt *list.Element) any {
	if elt != nil {
		entry := elt.Value.(*cacheEntry)
		existing := entry.value
		entry.value = value
		if c.ttl != 0 {
			entry.expiration = c.TimeNow().Add(c.ttl)
		}
		c.byAccess.MoveToFront(elt)
		return existing
	}

	entry := &cacheEntry{
		key:   key,
		value: value,
	}

	if c.ttl != 0 {
		entry.expiration = c.TimeNow().Add(c.ttl)
	}
	c.byKey[key] = c.byAccess.PushFront(entry)
	for len(c.byKey) > c.maxSize {
		oldest := c.byAccess.Remove(c.byAccess.Back()).(*cacheEntry)
		if c.onEvict != nil {
			c.onEvict(oldest.key, oldest.value)
		}
		delete(c.byKey, oldest.key)
	}

	return nil
}

// Delete deletes a key, value pair associated with a key
func (c *LRU) Delete(key string) {
	c.mux.Lock()
	defer c.mux.Unlock()

	elt := c.byKey[key]
	if elt != nil {
		entry := c.byAccess.Remove(elt).(*cacheEntry)
		if c.onEvict != nil {
			c.onEvict(entry.key, entry.value)
		}
		delete(c.byKey, key)
	}
}

// Clear deletes every key, value pair in the cache
func (c *LRU) Clear() {
	c.mux.Lock()
	defer c.mux.Unlock()

	if c.onEvict != nil {
		for _, elt := range c.byKey {
			entry := elt.Value.(*cacheEntry)
			c.onEvict(entry.key, entry.value)
		}
	}
	c.byAccess.Init()
	c.byKey = make(map[string]*list.Element)
}

// Size returns the number of entries currently in the lru, useful if cache is not full
func (c *LRU) Size() int {
	c.mux.Lock()
	defer c.mux.Unlock()

	return len(c.byKey)
}

type cacheEntry struct {
	key        string
	expiration time.Time
	value      any
}
