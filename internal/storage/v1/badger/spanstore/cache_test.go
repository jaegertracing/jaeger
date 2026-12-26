// Copyright (c) 2019 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

/*
	Additional cache store tests that need to access internal parts. As such, package must be spanstore and not spanstore_test
*/

func TestExpiredItems(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Duration(-1*time.Hour))

		expireTime := uint64(time.Now().Add(cache.ttl).Unix())

		// Expired service

		cache.Update("service1", "op1", expireTime)
		cache.Update("service1", "op2", expireTime)

		services, err := cache.GetServices()
		require.NoError(t, err)
		assert.Empty(t, services) // Everything should be expired

		// Expired service for operations

		cache.Update("service1", "op1", expireTime)
		cache.Update("service1", "op2", expireTime)

		operations, err := cache.GetOperations("service1")
		require.NoError(t, err)
		assert.Empty(t, operations) // Everything should be expired

		// Expired operations, stable service

		cache.Update("service1", "op1", expireTime)
		cache.Update("service1", "op2", expireTime)

		cache.services["service1"] = uint64(time.Now().Unix() + 1e10)

		operations, err = cache.GetOperations("service1")
		require.NoError(t, err)
		assert.Empty(t, operations) // Everything should be expired
	})
}

func TestGetServicesRemovesExpiredOperations(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Duration(-1*time.Hour))

		expireTime := uint64(time.Now().Add(cache.ttl).Unix())
		cache.Update("service1", "op1", expireTime)

		services, err := cache.GetServices()
		require.NoError(t, err)
		assert.Empty(t, services)

		assert.Empty(t, cache.operations, "GetServices must remove operations for services it expires")
	})
}

// func runFactoryTest(tb testing.TB, test func(tb testing.TB, sw spanstore.Writer, sr spanstore.Reader)) {
func runWithBadger(t *testing.T, test func(store *badger.DB, t *testing.T)) {
	opts := badger.DefaultOptions("")

	opts.SyncWrites = false
	dir := t.TempDir()
	opts.Dir = dir
	opts.ValueDir = dir

	store, err := badger.Open(opts)
	defer func() {
		store.Close()
	}()

	require.NoError(t, err)

	test(store, t)
}

// Run with -race: the reads must not touch the maps outside the lock while spans are written.
func TestCacheReadsDuringUpdates(t *testing.T) {
	cache := NewCacheStore(nil, time.Hour)
	expireTime := uint64(time.Now().Add(time.Hour).Unix())

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 1000 {
			cache.Update(strconv.Itoa(i), "operation", expireTime)
		}
	})
	wg.Go(func() {
		for range 1000 {
			_, err := cache.GetServices()
			assert.NoError(t, err)
		}
	})
	wg.Go(func() {
		for range 1000 {
			_, err := cache.GetOperations("0")
			assert.NoError(t, err)
		}
	})
	wg.Wait()
}
