// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/featuregate"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

func TestWriterPersistsOperationKind(t *testing.T) {
	runWithBadger(t, func(db *badger.DB, t *testing.T) {
		span := createDummySpan()
		span.Tags = []model.KeyValue{model.String("span.kind", "server")}
		writer := NewSpanWriter(db, NewCacheStore(db, time.Hour), time.Hour)
		require.NoError(t, writer.WriteSpan(context.Background(), &span))
		key := createIndexKey(operationNameIndexKey, []byte(span.Process.ServiceName+span.OperationName), model.TimeAsEpochMicroseconds(span.StartTime), span.TraceID)
		require.NoError(t, db.View(func(txn *badger.Txn) error {
			item, err := txn.Get(key)
			require.NoError(t, err)
			value, err := item.ValueCopy(nil)
			require.NoError(t, err)
			require.NotEmpty(t, value, "operation index must retain kind for cache rebuilds")
			splits, err := decodeOperationSplits(value, item.ExpiresAt())
			require.NoError(t, err)
			assert.Equal(t, []operationSplit{{serviceLength: len(span.Process.ServiceName), expiry: item.ExpiresAt(), kinds: []string{"server"}}}, splits)
			return nil
		}))
	})
}

func setOperationIndexGate(t *testing.T, enabled bool) {
	t.Helper()
	previous := operationIndexGate.IsEnabled()
	require.NoError(t, featuregate.GlobalRegistry().Set(operationIndexGate.ID(), enabled))
	t.Cleanup(func() {
		require.NoError(t, featuregate.GlobalRegistry().Set(operationIndexGate.ID(), previous))
	})
}

func TestOperationSplitsEncoding(t *testing.T) {
	for _, splits := range [][]operationSplit{
		{{kinds: []string{""}}},
		{{serviceLength: 7, expiry: 42, kinds: []string{"", "client", "server", "unknown\x00\xff"}}},
		{
			{serviceLength: 3, expiry: 10, kinds: []string{"client"}},
			{serviceLength: 6, kinds: []string{"server"}},
			{serviceLength: unknownServiceLength, expiry: 5},
		},
	} {
		decoded, err := decodeOperationSplits(encodeOperationSplits(splits), 99)
		require.NoError(t, err)
		assert.Equal(t, splits, decoded)
	}
	legacy, err := decodeOperationSplits(nil, 99)
	require.NoError(t, err)
	assert.Equal(t, []operationSplit{{serviceLength: unknownServiceLength, expiry: 99}}, legacy)
	known := operationSplit{serviceLength: 3, kinds: []string{"server"}}
	unknown := operationSplit{serviceLength: unknownServiceLength}
	for name, value := range map[string][]byte{
		"version":         {2},
		"no splits":       {1},
		"short split":     {1, 0, 0, 0, 3, 0, 0, 0},
		"no kinds":        encodeOperationSplits([]operationSplit{{serviceLength: 3}}),
		"unknown kinds":   encodeOperationSplits([]operationSplit{{serviceLength: unknownServiceLength, kinds: []string{"server"}}}),
		"short length":    {1, 0, 0, 0, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0},
		"short kind":      {1, 0, 0, 0, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0xff, 0xff, 0xff, 0xff},
		"duplicate":       encodeOperationSplits([]operationSplit{{serviceLength: 3, kinds: []string{"server", "server"}}}),
		"unsorted":        encodeOperationSplits([]operationSplit{{serviceLength: 3, kinds: []string{"server", "client"}}}),
		"duplicate split": encodeOperationSplits([]operationSplit{known, known}),
		"unknown first":   encodeOperationSplits([]operationSplit{unknown, known}),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeOperationSplits(value, 0)
			require.Error(t, err)
		})
	}
}

func TestOperationsWithKindsAndPrefill(t *testing.T) {
	setOperationIndexGate(t, true)
	runWithBadger(t, func(db *badger.DB, t *testing.T) {
		cache := NewCacheStore(db, time.Hour)
		reader := NewTraceReader(db, cache, true)
		writer := NewSpanWriter(db, cache, time.Hour)
		span := createDummySpan()
		service := span.Process.ServiceName
		span.Process.Tags = []model.KeyValue{model.String(model.SpanKindKey, "process-kind")}
		var want []tracestore.Operation
		for i, tags := range [][]model.KeyValue{
			nil,
			{model.String(model.SpanKindKey, "")},
			{model.String(model.SpanKindKey, "client")},
			{model.String(model.SpanKindKey, "server"), model.String(model.SpanKindKey, "ignored")},
			{model.String(model.SpanKindKey, "custom\x00\xff")},
			{model.Int64(model.SpanKindKey, 42)},
		} {
			span.SpanID = model.SpanID(i)
			span.Tags = tags
			require.NoError(t, writer.WriteSpan(t.Context(), &span))
			if i != 1 {
				want = append(want, tracestore.Operation{Name: span.OperationName, SpanKind: spanKind(&span)})
			}
		}
		slices.SortFunc(want, func(a, b tracestore.Operation) int { return cmp.Compare(a.SpanKind, b.SpanKind) })
		for _, current := range []*TraceReader{reader, NewTraceReader(db, NewCacheStore(db, time.Hour), true)} {
			assert.True(t, current.OperationIndexReadiness().Ready)
			ops, err := current.GetOperations(t.Context(), tracestore.OperationQueryParams{ServiceName: service})
			require.NoError(t, err)
			assert.Equal(t, want, ops)
			for _, kind := range []string{"client", "server", "missing"} {
				ops, err = current.GetOperations(t.Context(), tracestore.OperationQueryParams{ServiceName: service, SpanKind: kind})
				require.NoError(t, err)
				if kind == "missing" {
					assert.Empty(t, ops)
				} else {
					assert.Equal(t, []tracestore.Operation{{Name: span.OperationName, SpanKind: kind}}, ops)
				}
			}
			ops, err = current.GetOperations(t.Context(), tracestore.OperationQueryParams{ServiceName: "missing"})
			require.NoError(t, err)
			assert.Empty(t, ops)
			ids, err := current.FindTraceIDs(t.Context(), &spanstore.TraceQueryParameters{
				ServiceName: service, OperationName: span.OperationName,
				StartTimeMin: span.StartTime.Add(-time.Second), StartTimeMax: span.StartTime.Add(time.Second),
			})
			require.NoError(t, err)
			assert.Equal(t, []model.TraceID{span.TraceID}, ids)
		}
		setOperationIndexGate(t, false)
		ops, err := reader.GetOperations(t.Context(), tracestore.OperationQueryParams{ServiceName: service, SpanKind: "missing"})
		require.NoError(t, err)
		assert.Equal(t, []tracestore.Operation{{Name: span.OperationName}}, ops)
	})
}

func TestOperationIndexConcurrentWrites(t *testing.T) {
	setOperationIndexGate(t, true)
	runWithBadger(t, func(db *badger.DB, t *testing.T) {
		cache := NewCacheStore(db, time.Hour)
		reader := NewTraceReader(db, cache, true)
		writer := NewSpanWriter(db, cache, time.Hour)
		span := createDummySpan()
		const writers = 16
		var group sync.WaitGroup
		errors := make(chan error, writers)
		start := make(chan struct{})
		for i := range writers {
			group.Go(func() {
				local := span
				local.SpanID = model.SpanID(i)
				local.Tags = []model.KeyValue{model.String(model.SpanKindKey, fmt.Sprintf("kind-%02d", i))}
				<-start
				errors <- writer.WriteSpan(t.Context(), &local)
			})
		}
		close(start)
		group.Wait()
		close(errors)
		for err := range errors {
			require.NoError(t, err)
		}
		for _, current := range []*TraceReader{reader, NewTraceReader(db, NewCacheStore(db, time.Hour), true)} {
			ops, err := current.GetOperations(t.Context(), tracestore.OperationQueryParams{ServiceName: span.Process.ServiceName})
			require.NoError(t, err)
			require.Len(t, ops, writers)
			for i, op := range ops {
				assert.Equal(t, fmt.Sprintf("kind-%02d", i), op.SpanKind)
			}
		}
	})
}

func TestOperationIndexFailedWriteDoesNotUpdateCache(t *testing.T) {
	runWithBadger(t, func(db *badger.DB, t *testing.T) {
		cache := NewCacheStore(db, time.Hour)
		writer := NewSpanWriter(db, cache, time.Hour)
		span := createDummySpan()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, writer.WriteSpan(ctx, &span), context.Canceled)
		assert.Empty(t, cache.services)
		assert.Empty(t, cache.operations)
		key := createIndexKey(operationNameIndexKey, []byte(span.Process.ServiceName+span.OperationName), model.TimeAsEpochMicroseconds(span.StartTime), span.TraceID)
	})
}

func TestOperationIndexWriteOverInvalidValue(t *testing.T) {
	setOperationIndexGate(t, true)
	runWithBadger(t, func(db *badger.DB, t *testing.T) {
		span := createDummySpan()
		span.Tags = []model.KeyValue{model.String(model.SpanKindKey, "server")}
		key := createIndexKey(operationNameIndexKey, []byte(span.Process.ServiceName+span.OperationName), model.TimeAsEpochMicroseconds(span.StartTime), span.TraceID)
		expiry := uint64(time.Now().Add(3 * time.Hour).Unix())
		require.NoError(t, db.Update(func(txn *badger.Txn) error {
			return txn.SetEntry(&badger.Entry{Key: key, Value: []byte{0xff}, ExpiresAt: expiry})
		}))
		require.NoError(t, NewSpanWriter(db, NewCacheStore(db, time.Hour), time.Hour).WriteSpan(t.Context(), &span))
		require.NoError(t, db.View(func(txn *badger.Txn) error {
			item, err := txn.Get(key)
			require.NoError(t, err)
			value, err := item.ValueCopy(nil)
			require.NoError(t, err)
			splits, err := decodeOperationSplits(value, item.ExpiresAt())
			require.NoError(t, err)
			require.Len(t, splits, 2)
			assert.Equal(t, []string{"server"}, splits[0].kinds)
			assert.Equal(t, operationSplit{serviceLength: unknownServiceLength, expiry: expiry}, splits[1])
			return nil
		}))
		reader := NewTraceReader(db, NewCacheStore(db, time.Hour), true)
		assert.Equal(t, 1, reader.OperationIndexReadiness().PartialEntries)
		ops, err := reader.GetOperations(t.Context(), tracestore.OperationQueryParams{ServiceName: span.Process.ServiceName})
		require.NoError(t, err)
		assert.Equal(t, []tracestore.Operation{{Name: span.OperationName}}, ops)
	})
}

func TestOperationIndexTransactionErrors(t *testing.T) {
	runWithBadger(t, func(db *badger.DB, t *testing.T) {
		txn := db.NewTransaction(true)
		txn.Discard()
		_, _, err := mergeOperationIndex(txn, []byte("operation"), len("service"), "server", 0)
		require.ErrorIs(t, err, badger.ErrDiscardedTxn)
		_, err = mergeServiceExpiry(txn, []byte("service"), 0)
		require.ErrorIs(t, err, badger.ErrDiscardedTxn)
		span := createDummySpan()
		span.OperationName = strings.Repeat("x", 1<<16)
		cache := NewCacheStore(db, time.Hour)
		require.ErrorContains(t, NewSpanWriter(db, cache, time.Hour).WriteSpan(t.Context(), &span), "Key with size")
		assert.Empty(t, cache.services)
		assert.Empty(t, cache.operations)
	})
	t.Run("span exceeds transaction limit", func(t *testing.T) {
		db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithMemTableSize(1 << 20).WithValueThreshold(1024).WithLogger(nil))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		cache := NewCacheStore(db, time.Hour)
		span := createDummySpan()
		span.Tags = make([]model.KeyValue, 3000)
		for i := range span.Tags {
			span.Tags[i] = model.String(fmt.Sprintf("key-%d", i), strings.Repeat("x", 64))
		}
		require.ErrorIs(t, NewSpanWriter(db, cache, time.Hour).WriteSpan(t.Context(), &span), badger.ErrTxnTooBig)
		assert.Empty(t, cache.services)
		assert.Empty(t, cache.operations)
	})
}

// TestOperationIndexServiceNameCollision covers "foo"+"barX" and "foobar"+"X", which share
// one operation index key within a trace because the key has no separator.
func TestOperationIndexServiceNameCollision(t *testing.T) {
	setOperationIndexGate(t, true)
	runWithBadger(t, func(db *badger.DB, t *testing.T) {
		cache := NewCacheStore(db, time.Hour)
		reader := NewTraceReader(db, cache, true)
		long := createDummySpan()
		long.Process = &model.Process{ServiceName: "foobar"}
		long.OperationName = "X"
		long.Tags = []model.KeyValue{model.String(model.SpanKindKey, "server")}
		short := long
		short.SpanID = 1
		short.Process = &model.Process{ServiceName: "foo"}
		short.OperationName = "barX"
		short.Tags = []model.KeyValue{model.String(model.SpanKindKey, "client")}

		start := model.TimeAsEpochMicroseconds(long.StartTime)
		key := createIndexKey(operationNameIndexKey, []byte("foobarX"), start, long.TraceID)
		require.Equal(t, key, createIndexKey(operationNameIndexKey, []byte("foo"+"barX"), start, short.TraceID))

		require.NoError(t, NewSpanWriter(db, cache, 2*time.Hour).WriteSpan(t.Context(), &long))
		require.NoError(t, NewSpanWriter(db, cache, time.Hour).WriteSpan(t.Context(), &short))

		limit := uint64(time.Now().Add(90 * time.Minute).Unix())
		require.NoError(t, db.View(func(txn *badger.Txn) error {
			item, err := txn.Get(key)
			require.NoError(t, err)
			value, err := item.ValueCopy(nil)
			require.NoError(t, err)
			splits, err := decodeOperationSplits(value, item.ExpiresAt())
			require.NoError(t, err)
			require.Len(t, splits, 2, "both splits must stay in the entry")
			assert.Equal(t, len("foo"), splits[0].serviceLength)
			assert.Equal(t, []string{"client"}, splits[0].kinds, "kinds of foobar/X must not mix into foo/barX")
			assert.Less(t, splits[0].expiry, limit, "foobar's expiry must not extend foo's split")
			assert.Equal(t, len("foobar"), splits[1].serviceLength)
			assert.Equal(t, []string{"server"}, splits[1].kinds)
			assert.GreaterOrEqual(t, item.ExpiresAt(), limit, "the key must live until its longest split expires")
			item, err = txn.Get(createIndexKey(serviceNameIndexKey, []byte("foo"), start, short.TraceID))
			require.NoError(t, err)
			assert.Less(t, item.ExpiresAt(), limit, "foobar's expiry must not extend foo's service entry")
			return nil
		}))

		fresh := NewTraceReader(db, NewCacheStore(db, time.Hour), true)
		assert.True(t, fresh.OperationIndexReadiness().Ready)
		for _, current := range []*TraceReader{reader, fresh} {
			ops, err := current.GetOperations(t.Context(), tracestore.OperationQueryParams{ServiceName: "foo"})
			require.NoError(t, err)
			assert.Equal(t, []tracestore.Operation{{Name: "barX", SpanKind: "client"}}, ops)
			ops, err = current.GetOperations(t.Context(), tracestore.OperationQueryParams{ServiceName: "foobar"})
			require.NoError(t, err)
			assert.Equal(t, []tracestore.Operation{{Name: "X", SpanKind: "server"}}, ops, "foobar/X must stay discoverable after a restart")
		}
		assert.Less(t, fresh.cache.services["foo"], limit, "prefill must not extend foo's expiry from foobar's split")
	})
}

// TestOperationIndexLegacyCollision covers a legacy nil value at a key shared by "foo"+"barX"
// and "foobar"+"X". The value cannot tell which split wrote it.
func TestOperationIndexLegacyCollision(t *testing.T) {
	setOperationIndexGate(t, true)
	runWithBadger(t, func(db *badger.DB, t *testing.T) {
		span := createDummySpan()
		span.Process = &model.Process{ServiceName: "foobar"}
		span.OperationName = "X"
		span.Tags = []model.KeyValue{model.String(model.SpanKindKey, "server")}
		start := model.TimeAsEpochMicroseconds(span.StartTime)
		key := createIndexKey(operationNameIndexKey, []byte("foobarX"), start, span.TraceID)
		short := uint64(time.Now().Add(time.Hour).Unix())
		long := uint64(time.Now().Add(3 * time.Hour).Unix())
		require.NoError(t, db.Update(func(txn *badger.Txn) error {
			require.NoError(t, txn.SetEntry(&badger.Entry{Key: createIndexKey(serviceNameIndexKey, []byte("foo"), start, span.TraceID), ExpiresAt: short}))
			return txn.SetEntry(&badger.Entry{Key: key, ExpiresAt: long})
		}))

		before := NewTraceReader(db, NewCacheStore(db, time.Hour), true)
		assert.Equal(t, short, before.cache.services["foo"], "a legacy entry must not extend foo's expiry")
		ops, err := before.GetOperations(t.Context(), tracestore.OperationQueryParams{ServiceName: "foo"})
		require.NoError(t, err)
		assert.Equal(t, []tracestore.Operation{{Name: "barX"}}, ops, "legacy names stay listed as before")

		require.NoError(t, NewSpanWriter(db, NewCacheStore(db, time.Hour), 2*time.Hour).WriteSpan(t.Context(), &span))
		require.NoError(t, db.View(func(txn *badger.Txn) error {
			item, err := txn.Get(key)
			require.NoError(t, err)
			value, err := item.ValueCopy(nil)
			require.NoError(t, err)
			splits, err := decodeOperationSplits(value, item.ExpiresAt())
			require.NoError(t, err)
			require.Len(t, splits, 2)
			assert.Equal(t, []string{"server"}, splits[0].kinds)
			assert.Equal(t, operationSplit{serviceLength: unknownServiceLength, expiry: long}, splits[1],
				"the legacy split keeps its own expiry and is not merged into foobar")
			return nil
		}))

		after := NewTraceReader(db, NewCacheStore(db, time.Hour), true)
		assert.Equal(t, 1, after.OperationIndexReadiness().PartialEntries)
		assert.Equal(t, short, after.cache.services["foo"])
		for service, want := range map[string][]tracestore.Operation{
			"foo":    {{Name: "barX"}},
			"foobar": {{Name: "X"}},
		} {
			ops, err := after.GetOperations(t.Context(), tracestore.OperationQueryParams{ServiceName: service})
			require.NoError(t, err)
			assert.Equal(t, want, ops, service)
		}
	})
}
