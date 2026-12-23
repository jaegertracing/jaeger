// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package cache

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestLRU(t *testing.T) {
	cache := NewLRUWithOptions(4, &Options{
		OnEvict: func(_ string, _ any) {
			// do nothing, just for code coverage
		},
	})

	cache.Put("A", "Foo")
	assert.Equal(t, "Foo", cache.Get("A"))
	assert.Nil(t, cache.Get("B"))
	assert.Equal(t, 1, cache.Size())

	cache.Put("B", "Bar")
	cache.Put("C", "Cid")
	cache.Put("D", "Delt")
	assert.Equal(t, 4, cache.Size())

	assert.Equal(t, "Bar", cache.Get("B"))
	assert.Equal(t, "Cid", cache.Get("C"))
	assert.Equal(t, "Delt", cache.Get("D"))

	cache.Put("A", "Foo2")
	assert.Equal(t, "Foo2", cache.Get("A"))

	cache.Put("E", "Epsi")
	assert.Equal(t, "Epsi", cache.Get("E"))
	assert.Equal(t, "Foo2", cache.Get("A"))
	assert.Nil(t, cache.Get("B")) // Oldest, should be evicted

	// Access C, D is now LRU
	cache.Get("C")
	cache.Put("F", "Felp")
	assert.Nil(t, cache.Get("D"))

	cache.Delete("A")
	assert.Nil(t, cache.Get("A"))
}

func TestCompareAndSwap(t *testing.T) {
	cache := NewLRUWithOptions(2, nil)

	item, ok := cache.CompareAndSwap("A", nil, "Foo")
	assert.True(t, ok)
	assert.Equal(t, "Foo", item)
	assert.Equal(t, "Foo", cache.Get("A"))
	assert.Nil(t, cache.Get("B"))
	assert.Equal(t, 1, cache.Size())

	item, ok = cache.CompareAndSwap("B", nil, "Bar")
	assert.True(t, ok)
	assert.Equal(t, 2, cache.Size())
	assert.Equal(t, "Bar", item)
	assert.Equal(t, "Bar", cache.Get("B"))

	item, ok = cache.CompareAndSwap("A", "Foo", "Foo2")
	assert.True(t, ok)
	assert.Equal(t, "Foo2", item)
	assert.Equal(t, "Foo2", cache.Get("A"))

	item, ok = cache.CompareAndSwap("A", nil, "Foo3")
	assert.False(t, ok)
	assert.Equal(t, "Foo2", item)
	assert.Equal(t, "Foo2", cache.Get("A"))

	item, ok = cache.CompareAndSwap("A", "Foo", "Foo3")
	assert.False(t, ok)
	assert.Equal(t, "Foo2", item)
	assert.Equal(t, "Foo2", cache.Get("A"))

	item, ok = cache.CompareAndSwap("F", "foo", "Foo3")
	assert.False(t, ok)
	assert.Nil(t, item)
	assert.Nil(t, cache.Get("F"))

	// Evict the oldest entry
	item, ok = cache.CompareAndSwap("E", nil, "Epsi")
	assert.True(t, ok)
	assert.Equal(t, "Epsi", item)
	assert.Equal(t, "Foo2", cache.Get("A"))
	assert.Nil(t, cache.Get("B")) // Oldest, should be evicted
}

func TestLRUWithTTL(t *testing.T) {
	clk := &simulatedClock{}
	cache := NewLRUWithOptions(5, &Options{
		TTL:     time.Millisecond * 100,
		TimeNow: clk.Now,
	})
	cache.Put("A", "Foo")
	assert.Equal(t, "Foo", cache.Get("A"))

	item, _ := cache.CompareAndSwap("A", "Foo", "Foo2")
	assert.Equal(t, "Foo2", item)
	assert.Equal(t, "Foo2", cache.Get("A"))

	clk.Elapse(time.Millisecond * 50)
	assert.Equal(t, "Foo2", cache.Get("A"))

	clk.Elapse(time.Millisecond * 100)
	assert.Nil(t, cache.Get("A"))
	assert.Equal(t, 0, cache.Size())
}

func TestCompareAndSwapExpired(t *testing.T) {
	clk := &simulatedClock{}
	var evicted []struct {
		key   string
		value any
	}
	cache := NewLRUWithOptions(5, &Options{
		TTL:     time.Millisecond * 100,
		TimeNow: clk.Now,
		OnEvict: func(key string, value any) {
			evicted = append(evicted, struct {
				key   string
				value any
			}{key, value})
		},
	})
	cache.Put("A", "Foo")
	clk.Elapse(time.Millisecond * 200)

	// A is expired but was never Get, so nothing has evicted it yet. CompareAndSwap
	// has to notice that itself rather than compare against the stale value.
	item, ok := cache.CompareAndSwap("A", "Foo", "Bar")
	assert.False(t, ok)
	assert.Nil(t, item)
	if assert.Len(t, evicted, 1, "the expired entry must be evicted, and only once") {
		assert.Equal(t, "A", evicted[0].key)
		assert.Equal(t, "Foo", evicted[0].value)
	}

	item, ok = cache.CompareAndSwap("A", nil, "Bar")
	assert.True(t, ok)
	assert.Equal(t, "Bar", item)
	assert.Equal(t, "Bar", cache.Get("A"))
	assert.Len(t, evicted, 1, "the insert must not evict anything")
}

func TestPutExpired(t *testing.T) {
	clk := &simulatedClock{}
	var evicted []struct {
		key   string
		value any
	}
	cache := NewLRUWithOptions(5, &Options{
		TTL:     time.Millisecond * 100,
		TimeNow: clk.Now,
		OnEvict: func(key string, value any) {
			evicted = append(evicted, struct {
				key   string
				value any
			}{key, value})
		},
	})
	cache.Put("A", "Foo")
	clk.Elapse(time.Millisecond * 200)

	// A is expired but was never Get, so nothing has evicted it yet. Put
	// has to notice that itself: the expired value must not be returned
	// as the previous value, and OnEvict must fire for it exactly once.
	assert.Nil(t, cache.Put("A", "Bar"))
	if assert.Len(t, evicted, 1, "the expired entry must be evicted, and only once") {
		assert.Equal(t, "A", evicted[0].key)
		assert.Equal(t, "Foo", evicted[0].value)
	}
	assert.Equal(t, "Bar", cache.Get("A"))
	assert.Len(t, evicted, 1, "the insert must not evict anything")
}

func TestLRUClear(t *testing.T) {
	var evicted []string
	cache := NewLRUWithOptions(5, &Options{
		OnEvict: func(key string, _ any) {
			evicted = append(evicted, key)
		},
	})
	cache.Put("A", "foo")
	cache.Put("B", "bar")

	cache.Clear()

	assert.Equal(t, 0, cache.Size())
	assert.Nil(t, cache.Get("A"))
	assert.Nil(t, cache.Get("B"))
	assert.ElementsMatch(t, []string{"A", "B"}, evicted)

	// The cache is still usable, and eviction still bounds it by maxSize.
	cache.Put("C", "baz")
	assert.Equal(t, "baz", cache.Get("C"))
	assert.Equal(t, 1, cache.Size())
}

func TestLRUClearWithoutOnEvict(t *testing.T) {
	cache := NewLRUWithOptions(5, nil)
	cache.Put("A", "foo")
	cache.Clear()
	assert.Equal(t, 0, cache.Size())
	assert.Nil(t, cache.Get("A"))
}

func TestDefaultClock(t *testing.T) {
	cache := NewLRUWithOptions(5, &Options{
		TTL: time.Millisecond * 1,
	})
	cache.Put("A", "foo")
	assert.Equal(t, "foo", cache.Get("A"))
	time.Sleep(time.Millisecond * 3)
	assert.Nil(t, cache.Get("A"))
	assert.Equal(t, 0, cache.Size())
}

func TestLRUCacheConcurrentAccess(*testing.T) {
	cache := NewLRUWithOptions(5, nil)
	values := map[string]string{
		"A": "foo",
		"B": "bar",
		"C": "zed",
		"D": "dank",
		"E": "ezpz",
	}

	for k, v := range values {
		cache.Put(k, v)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			<-start

			for range 1000 {
				cache.Get("A")
			}
		})
	}

	close(start)
	wg.Wait()
}

func TestRemoveFunc(t *testing.T) {
	ch := make(chan bool)
	cache := NewLRUWithOptions(5, &Options{
		OnEvict: func(_ string, i any) {
			go func() {
				_, ok := i.(*testing.T)
				assert.True(t, ok)
				ch <- true
			}()
		},
	})

	cache.Put("testing", t)
	cache.Delete("testing")
	assert.Nil(t, cache.Get("testing"))

	timeout := time.NewTimer(time.Millisecond * 300)
	select {
	case b := <-ch:
		assert.True(t, b)
	case <-timeout.C:
		t.Error("RemovedFunc did not send true on channel ch")
	}
}

func TestRemovedFuncWithTTL(t *testing.T) {
	ch := make(chan bool)
	cache := NewLRUWithOptions(5, &Options{
		TTL: time.Millisecond * 5,
		OnEvict: func(_ string, i any) {
			go func() {
				_, ok := i.(*testing.T)
				assert.True(t, ok)
				ch <- true
			}()
		},
	})

	cache.Put("A", t)
	assert.Equal(t, t, cache.Get("A"))
	time.Sleep(time.Millisecond * 10)
	assert.Nil(t, cache.Get("A"))

	timeout := time.NewTimer(time.Millisecond * 30)
	select {
	case b := <-ch:
		assert.True(t, b)
	case <-timeout.C:
		t.Error("RemovedFunc did not send true on channel ch")
	}
}

type simulatedClock struct {
	sync.Mutex
	currTime time.Time
}

func (c *simulatedClock) Now() time.Time {
	c.Lock()
	defer c.Unlock()
	return c.currTime
}

func (c *simulatedClock) Elapse(d time.Duration) time.Time {
	c.Lock()
	defer c.Unlock()
	c.currTime = c.currTime.Add(d)
	return c.currTime
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
