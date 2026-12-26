// Copyright (c) 2019 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"context"
	"encoding/binary"
	"math"
	"math/rand"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
)

func TestEncodingTypes(t *testing.T) {
	t.Parallel()
	// JSON encoding
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		testSpan := createDummySpan()

		cache := NewCacheStore(store, time.Duration(1*time.Hour))
		sw := NewSpanWriter(store, cache, time.Duration(1*time.Hour))
		rw := NewTraceReader(store, cache, true)

		sw.encodingType = jsonEncoding
		err := sw.WriteSpan(context.Background(), &testSpan)
		require.NoError(t, err)

		tr, err := rw.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: model.TraceID{Low: 0, High: 1}})
		require.NoError(t, err)
		assert.Len(t, tr.Spans, 1)
	})

	// Unknown encoding write
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		testSpan := createDummySpan()

		cache := NewCacheStore(store, time.Duration(1*time.Hour))
		sw := NewSpanWriter(store, cache, time.Duration(1*time.Hour))
		// rw := NewTraceReader(store, cache)

		sw.encodingType = 0x04
		err := sw.WriteSpan(context.Background(), &testSpan)
		require.EqualError(t, err, "unknown encoding type: 0x04")
	})

	// Unknown encoding reader
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		testSpan := createDummySpan()

		cache := NewCacheStore(store, time.Duration(1*time.Hour))
		sw := NewSpanWriter(store, cache, time.Duration(1*time.Hour))
		rw := NewTraceReader(store, cache, true)

		err := sw.WriteSpan(context.Background(), &testSpan)
		require.NoError(t, err)

		startTime := model.TimeAsEpochMicroseconds(testSpan.StartTime)

		key, _, _ := createTraceKV(&testSpan, protoEncoding, startTime)
		e := &badger.Entry{
			Key:       key,
			ExpiresAt: uint64(time.Now().Add(1 * time.Hour).Unix()),
		}
		e.UserMeta = byte(0x04)

		store.Update(func(txn *badger.Txn) error {
			txn.SetEntry(e)
			return nil
		})

		_, err = rw.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: model.TraceID{Low: 0, High: 1}})
		require.EqualError(t, err, "unknown encoding type: 0x04")
	})
}

func TestDecodeErrorReturns(t *testing.T) {
	t.Parallel()
	garbage := []byte{0x08}

	_, err := decodeValue(garbage, protoEncoding)
	require.Error(t, err)

	_, err = decodeValue(garbage, jsonEncoding)
	require.Error(t, err)
}

func TestDuplicateTraceIDDetection(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		testSpan := createDummySpan()
		cache := NewCacheStore(store, time.Duration(1*time.Hour))
		sw := NewSpanWriter(store, cache, time.Duration(1*time.Hour))
		rw := NewTraceReader(store, cache, true)
		origStartTime := testSpan.StartTime

		traceCount := 128
		for range traceCount {
			testSpan.TraceID.Low = rand.Uint64()
			for range 32 {
				testSpan.SpanID = model.SpanID(rand.Uint64())
				testSpan.StartTime = origStartTime.Add(time.Duration(rand.Int31n(8000)) * time.Millisecond)
				err := sw.WriteSpan(context.Background(), &testSpan)
				require.NoError(t, err)
			}
		}

		traces, err := rw.FindTraceIDs(context.Background(), &spanstore.TraceQueryParameters{
			ServiceName:  "service",
			NumTraces:    256, // Default is 100, we want to fetch more than there should be
			StartTimeMax: time.Now().Add(time.Hour),
			StartTimeMin: testSpan.StartTime.Add(-1 * time.Hour),
		})

		require.NoError(t, err)
		assert.Len(t, traces, 128)
	})
}

func createDummySpan() model.Span {
	tid := time.Now()

	dummyKv := []model.KeyValue{
		{
			Key:   "key",
			VType: model.StringType,
			VStr:  "value",
		},
	}

	testSpan := model.Span{
		TraceID: model.TraceID{
			Low:  uint64(0),
			High: 1,
		},
		SpanID:        model.SpanID(0),
		OperationName: "operation",
		Process: &model.Process{
			ServiceName: "service",
			Tags:        dummyKv,
		},
		StartTime: tid.Add(time.Duration(1 * time.Millisecond)),
		Duration:  time.Duration(1 * time.Millisecond),
		Tags:      dummyKv,
		Logs: []model.Log{
			{
				Timestamp: tid,
				Fields:    dummyKv,
			},
		},
	}

	return testSpan
}

func TestMergeJoin(t *testing.T) {
	t.Parallel()
	chk := assert.New(t)

	// Test equals

	left := make([][]byte, 16)
	right := make([][]byte, 16)

	for i := range 16 {
		left[i] = make([]byte, 4)
		binary.BigEndian.PutUint32(left[i], uint32(i))

		right[i] = make([]byte, 4)
		binary.BigEndian.PutUint32(right[i], uint32(i))
	}

	merged := mergeJoinIds(left, right)
	chk.Len(merged, 16)

	// Check order
	chk.Equal(uint32(15), binary.BigEndian.Uint32(merged[15]))

	// Test simple non-equality different size

	merged = mergeJoinIds(left[1:2], right[13:])
	chk.Empty(merged)

	// Different size, some equalities

	merged = mergeJoinIds(left[0:3], right[1:7])
	chk.Len(merged, 2)
	chk.Equal(uint32(2), binary.BigEndian.Uint32(merged[1]))
}

func TestOldReads(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		timeNow := model.TimeAsEpochMicroseconds(time.Now())
		s1Key := createIndexKey(serviceNameIndexKey, []byte("service1"), timeNow, model.TraceID{High: 0, Low: 0})
		s1o1Key := createIndexKey(operationNameIndexKey, []byte("service1operation1"), timeNow, model.TraceID{High: 0, Low: 0})

		tid := time.Now().Add(1 * time.Minute)

		writer := func() {
			store.Update(func(txn *badger.Txn) error {
				txn.SetEntry(&badger.Entry{
					Key:       s1Key,
					ExpiresAt: uint64(tid.Unix()),
				})
				txn.SetEntry(&badger.Entry{
					Key:       s1o1Key,
					ExpiresAt: uint64(tid.Unix()),
				})
				return nil
			})
		}

		cache := NewCacheStore(store, time.Duration(-1*time.Hour))
		writer()

		nuTid := tid.Add(1 * time.Hour)

		cache.Update("service1", "operation1", uint64(tid.Unix()))
		cache.services["service1"] = uint64(nuTid.Unix())
		cache.operations["service1"]["operation1"] = uint64(nuTid.Unix())

		// This is equivalent to populate caches of cache
		_ = NewTraceReader(store, cache, true)

		// Now make sure we didn't use the older timestamps from the DB
		assert.Equal(t, uint64(nuTid.Unix()), cache.services["service1"])
		assert.Equal(t, uint64(nuTid.Unix()), cache.operations["service1"]["operation1"])
	})
}

// writeScanTraces writes traces with spansPerTrace spans each, trace i starting at start+i ms.
func writeScanTraces(t *testing.T, sw *SpanWriter, start time.Time, traces, spansPerTrace int) {
	for i := range traces {
		for j := range spansPerTrace {
			span := createDummySpan()
			span.TraceID = model.TraceID{High: 1, Low: uint64(i)}
			span.SpanID = model.SpanID(j + 1)
			span.StartTime = start.Add(time.Duration(i)*time.Millisecond + time.Duration(j)*time.Microsecond)
			require.NoError(t, sw.WriteSpan(context.Background(), &span))
		}
	}
}

func TestScanTracesMatchesFindTraces(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		sw := NewSpanWriter(store, cache, time.Hour)
		rw := NewTraceReader(store, cache, false)

		start := time.Now().Add(-time.Minute)
		writeScanTraces(t, sw, start, 10, 3)
		// This trace starts before the window and has one span inside it, so
		// both readers must return it with both spans.
		for _, offset := range []time.Duration{-time.Hour, time.Second} {
			span := createDummySpan()
			span.TraceID = model.TraceID{High: 2, Low: 1}
			span.SpanID = model.SpanID(offset)
			span.StartTime = start.Add(offset)
			require.NoError(t, sw.WriteSpan(context.Background(), &span))
		}

		windows := []struct {
			name     string
			min, max time.Time
			traces   int
		}{
			{"all", start.Add(-time.Minute), start.Add(time.Minute), 11},
			{"first five", start.Add(-time.Minute), start.Add(4*time.Millisecond + time.Microsecond), 5},
			{"none", start.Add(time.Hour), start.Add(2 * time.Hour), 0},
		}
		for _, w := range windows {
			t.Run(w.name, func(t *testing.T) {
				want, err := rw.FindTraces(context.Background(), &spanstore.TraceQueryParameters{
					StartTimeMin: w.min,
					StartTimeMax: w.max,
					NumTraces:    math.MaxUint32,
				})
				require.NoError(t, err)
				require.Len(t, want, w.traces)

				var got []*model.Trace
				require.NoError(t, rw.ScanTraces(context.Background(), w.min, w.max, func(tr *model.Trace) {
					got = append(got, tr)
				}))
				assert.ElementsMatch(t, want, got)
			})
		}
	})
}

func TestScanTracesErrors(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		rw := NewTraceReader(store, cache, false)
		noop := func(*model.Trace) {}
		now := time.Now()

		require.ErrorIs(t, rw.ScanTraces(context.Background(), now, now.Add(-time.Second), noop), ErrStartTimeMinGreaterThanMax)
		require.ErrorIs(t, rw.ScanTraces(context.Background(), time.Time{}, now, noop), ErrStartAndEndTimeNotSet)

		// The span with an unknown encoding is in the first trace, so the
		// error is found before the scan reaches the second one.
		testSpan := createDummySpan()
		key, _, err := createTraceKV(&testSpan, protoEncoding, model.TimeAsEpochMicroseconds(testSpan.StartTime))
		require.NoError(t, err)
		require.NoError(t, store.Update(func(txn *badger.Txn) error {
			return txn.SetEntry(&badger.Entry{Key: key, UserMeta: 0x04})
		}))
		testSpan.TraceID.High++
		require.NoError(t, NewSpanWriter(store, cache, time.Hour).WriteSpan(context.Background(), &testSpan))
		err = rw.ScanTraces(context.Background(), now.Add(-time.Hour), now.Add(time.Hour), noop)
		require.EqualError(t, err, "unknown encoding type: 0x04")
	})
}

func TestScanTracesStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		sw := NewSpanWriter(store, cache, time.Hour)
		rw := NewTraceReader(store, cache, false)
		start := time.Now().Add(-time.Minute)
		// One span per trace, so no later key of the same trace checks ctx.
		writeScanTraces(t, sw, start, 2, 1)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		err := rw.ScanTraces(ctx, start.Add(-time.Minute), start.Add(time.Minute), func(*model.Trace) {
			calls++
			cancel()
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, calls, "scan must stop at the next key after the context is cancelled")
	})
}

func TestReadsStopWhenCancelled(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		sw := NewSpanWriter(store, cache, time.Hour)
		rw := NewTraceReader(store, cache, false)
		start := time.Now().Add(-time.Minute)
		writeScanTraces(t, sw, start, 3, 2)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := rw.GetTrace(ctx, spanstore.GetTraceParameters{TraceID: model.TraceID{High: 1, Low: 0}})
		require.ErrorIs(t, err, context.Canceled)

		err = rw.ScanTraces(ctx, start.Add(-time.Minute), start.Add(time.Minute), func(*model.Trace) {
			t.Fatal("no trace may be read after the context is cancelled")
		})
		require.ErrorIs(t, err, context.Canceled)

		queries := map[string]*spanstore.TraceQueryParameters{
			"time range": {},
			"service":    {ServiceName: "service"},
			"tags":       {ServiceName: "service", OperationName: "operation", Tags: map[string]string{"key": "value"}},
			"duration":   {DurationMin: time.Microsecond},
		}
		for name, q := range queries {
			t.Run(name, func(t *testing.T) {
				q.StartTimeMin = start.Add(-time.Minute)
				q.StartTimeMax = start.Add(time.Minute)
				_, err := rw.FindTraces(ctx, q)
				require.ErrorIs(t, err, context.Canceled)
			})
		}
	})
}

func liveHeap() int64 {
	runtime.GC() //nolint:revive // the live heap is only accurate right after a full collection
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// TestScanTracesMemoryDoesNotGrowWithTraceCount is not parallel because it
// measures the live heap, which other tests would add to.
func TestScanTracesMemoryDoesNotGrowWithTraceCount(t *testing.T) {
	// Holding 1000 of these traces at once takes about 4.7 MiB.
	const maxScanHeap = 1 << 20
	for _, traces := range []int{1000, 10000} {
		t.Run(strconv.Itoa(traces), func(t *testing.T) {
			runWithBadger(t, func(store *badger.DB, t *testing.T) {
				cache := NewCacheStore(store, time.Hour)
				sw := NewSpanWriter(store, cache, time.Hour)
				rw := NewTraceReader(store, cache, false)
				start := time.Now().Add(-time.Minute)
				writeScanTraces(t, sw, start, traces, 5)

				base := liveHeap()
				var peak int64
				calls := 0
				err := rw.ScanTraces(context.Background(), start.Add(-time.Minute), start.Add(time.Minute), func(*model.Trace) {
					calls++
					if calls%(traces/4) == 0 {
						peak = max(peak, liveHeap()-base)
					}
				})
				require.NoError(t, err)
				assert.Equal(t, traces, calls)
				assert.Less(t, peak, int64(maxScanHeap), "live heap during the scan grew by %d bytes", peak)
			})
		})
	}
}

// TestScanTracesBufferHoldsOneTrace puts one large span at a different position
// in each trace. The reused value buffer must stay the size of one trace rather
// than keep a large buffer for every position. Not parallel: it measures the
// live heap.
func TestScanTracesBufferHoldsOneTrace(t *testing.T) {
	const (
		traces    = 40
		largeSize = 64 << 10
	)
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		sw := NewSpanWriter(store, cache, time.Hour)
		rw := NewTraceReader(store, cache, false)
		start := time.Now().Add(-time.Minute)
		large := strings.Repeat("x", largeSize)
		for i := range traces {
			for j := range traces {
				span := createDummySpan()
				span.TraceID = model.TraceID{High: 1, Low: uint64(i)}
				span.SpanID = model.SpanID(j + 1)
				span.StartTime = start.Add(time.Duration(j) * time.Microsecond)
				if j == i {
					span.Warnings = []string{large}
				}
				require.NoError(t, sw.WriteSpan(context.Background(), &span))
			}
		}

		base := liveHeap()
		var held int64
		calls := 0
		err := rw.ScanTraces(context.Background(), start.Add(-time.Minute), start.Add(time.Minute), func(*model.Trace) {
			calls++
			// The last trace is yielded after the walk ends, when nothing reads
			// the buffers again, so measure at the one before it.
			if calls == traces-1 {
				held = liveHeap() - base
			}
		})
		require.NoError(t, err)
		require.Equal(t, traces, calls)
		// One buffer per position would hold traces*largeSize, about 2.5 MiB;
		// one trace's buffer plus the decoded trace is about 0.3 MiB.
		assert.Less(t, held, int64(traces*largeSize/2), "live heap during the scan grew by %d bytes", held)
	})
}
