// Copyright (c) 2018 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore_test

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

func TestWriteReadBack(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		tid := time.Now()
		traces := 40
		spans := 3

		dummyKv := []model.KeyValue{
			{
				Key:   "key",
				VType: model.StringType,
				VStr:  "value",
			},
		}

		for i := range traces {
			for j := range spans {
				s := model.Span{
					TraceID: model.TraceID{
						Low:  uint64(i),
						High: 1,
					},
					SpanID:        model.SpanID(j),
					OperationName: "operation",
					Process: &model.Process{
						ServiceName: "service",
						Tags:        dummyKv,
					},
					StartTime: tid.Add(time.Duration(i)),
					Duration:  time.Duration(i + j),
					Tags:      dummyKv,
					Logs: []model.Log{
						{
							Timestamp: tid,
							Fields:    dummyKv,
						},
					},
				}
				err := sw.WriteSpan(context.Background(), &s)
				require.NoError(t, err)
			}
		}

		for i := range traces {
			tr, err := sr.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: model.TraceID{
				Low:  uint64(i),
				High: 1,
			}})
			require.NoError(t, err)

			assert.Len(t, tr.Spans, spans)
		}
	})
}

func TestValidation(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(_ testing.TB, _ spanstore.Writer, sr spanstore.Reader) {
		tid := time.Now()
		params := &spanstore.TraceQueryParameters{
			StartTimeMin: tid,
			StartTimeMax: tid.Add(time.Duration(10)),
		}

		params.OperationName = "no-service"
		_, err := sr.FindTraces(context.Background(), params)
		require.EqualError(t, err, "service name must be set")
		params.ServiceName = "find-service"

		_, err = sr.FindTraces(context.Background(), nil)
		require.EqualError(t, err, "malformed request object")

		params.StartTimeMin = params.StartTimeMax.Add(1 * time.Hour)
		_, err = sr.FindTraces(context.Background(), params)
		require.EqualError(t, err, "min start time is above max")
		params.StartTimeMin = tid

		params.DurationMax = time.Duration(1 * time.Millisecond)
		params.DurationMin = time.Duration(1 * time.Minute)
		_, err = sr.FindTraces(context.Background(), params)
		require.EqualError(t, err, "min duration is above max")

		params = &spanstore.TraceQueryParameters{
			StartTimeMin: tid,
		}
		_, err = sr.FindTraces(context.Background(), params)
		require.EqualError(t, err, "start and end time must be set")

		params.StartTimeMax = tid.Add(1 * time.Minute)
		params.Tags = map[string]string{"A": "B"}
		_, err = sr.FindTraces(context.Background(), params)
		require.EqualError(t, err, "service name must be set")
	})
}

func TestIndexSeeks(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		startT := time.Now().Truncate(time.Microsecond) // the unit in which Badger compares the bounds
		traces := 60
		spans := 3
		tid := startT

		traceOrder := make([]uint64, traces)

		for i := range traces {
			lowId := rand.Uint64()
			traceOrder[i] = lowId
			tid = tid.Add(time.Duration(time.Millisecond * time.Duration(i)))

			for j := range spans {
				s := model.Span{
					TraceID: model.TraceID{
						Low:  lowId,
						High: 1,
					},
					SpanID:        model.SpanID(rand.Uint64()),
					OperationName: fmt.Sprintf("operation-%d", j),
					Process: &model.Process{
						ServiceName: fmt.Sprintf("service-%d", i%4),
					},
					StartTime: tid,
					Duration:  time.Duration(time.Duration(i+j) * time.Millisecond),
					Tags: model.KeyValues{
						model.KeyValue{
							Key:   fmt.Sprintf("k%d", i),
							VStr:  fmt.Sprintf("val%d", j),
							VType: model.StringType,
						},
						{
							Key:   "error",
							VType: model.BoolType,
							VBool: true,
						},
					},
				}

				err := sw.WriteSpan(context.Background(), &s)
				require.NoError(t, err)
			}
		}

		testOrder := func(trs []*model.Trace) {
			// Assert that we returned correctly in DESC time order
			for l := 1; l < len(trs); l++ {
				assert.True(t, trs[l].Spans[spans-1].StartTime.Before(trs[l-1].Spans[spans-1].StartTime))
			}
		}

		params := &spanstore.TraceQueryParameters{
			StartTimeMin: startT,
			StartTimeMax: startT.Add(time.Duration(time.Millisecond * 10)),
			ServiceName:  "service-1",
		}

		trs, err := sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Len(t, trs, 1)
		assert.Len(t, trs[0].Spans, spans)

		params.OperationName = "operation-1"
		trs, err = sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Len(t, trs, 1)

		params.ServiceName = "service-10" // this should not match
		trs, err = sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Empty(t, trs)

		params.OperationName = "operation-4"
		trs, err = sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Empty(t, trs)

		// Multi-index hits

		params.StartTimeMax = startT.Add(time.Duration(time.Millisecond * 666))
		params.ServiceName = "service-3"
		params.OperationName = "operation-1"
		tags := make(map[string]string)
		tags["k11"] = "val0"
		tags["error"] = "true"
		params.Tags = tags
		params.DurationMin = time.Duration(1 * time.Millisecond)
		trs, err = sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Len(t, trs, 1)
		assert.Len(t, trs[0].Spans, spans)

		// Query limited amount of hits

		params.StartTimeMax = startT.Add(time.Duration(time.Hour * 1))
		delete(params.Tags, "k11")
		params.NumTraces = 2
		trs, err = sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Len(t, trs, 2)
		assert.Equal(t, traceOrder[59], trs[0].Spans[0].TraceID.Low)
		assert.Equal(t, traceOrder[55], trs[1].Spans[0].TraceID.Low)
		testOrder(trs)

		// Check for DESC return order with duration index
		params = &spanstore.TraceQueryParameters{
			StartTimeMin: startT,
			StartTimeMax: startT.Add(time.Duration(time.Hour * 1)),
			DurationMin:  time.Duration(30 * time.Millisecond), // Filters one
			DurationMax:  time.Duration(50 * time.Millisecond), // Filters three
			NumTraces:    9,
		}
		trs, err = sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Len(t, trs, 9) // Returns 23, we limited to 9

		// Check the newest items are returned
		assert.Equal(t, traceOrder[50], trs[0].Spans[0].TraceID.Low)
		assert.Equal(t, traceOrder[42], trs[8].Spans[0].TraceID.Low)
		testOrder(trs)

		// Check for DESC return order without duration index, but still with limit
		params.DurationMin = 0
		params.DurationMax = 0
		params.NumTraces = 7
		trs, err = sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Len(t, trs, 7)
		assert.Equal(t, traceOrder[59], trs[0].Spans[0].TraceID.Low)
		assert.Equal(t, traceOrder[53], trs[6].Spans[0].TraceID.Low)
		testOrder(trs)

		// StartTime, endTime scan - full table scan (so technically no index seek)
		params = &spanstore.TraceQueryParameters{
			StartTimeMin: startT,
			StartTimeMax: startT.Add(time.Duration(time.Millisecond * 10)),
		}

		trs, err = sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Len(t, trs, 4) // the trace that starts exactly on the upper bound is left out
		assert.Len(t, trs[0].Spans, spans)
		testOrder(trs)

		// StartTime and Duration queries
		params.StartTimeMax = startT.Add(time.Duration(time.Hour * 10))
		params.DurationMin = time.Duration(53 * time.Millisecond) // trace 51 (min)
		params.DurationMax = time.Duration(56 * time.Millisecond) // trace 56 (max)

		trs, err = sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Len(t, trs, 6)
		assert.Equal(t, traceOrder[56], trs[0].Spans[0].TraceID.Low)
		assert.Equal(t, traceOrder[51], trs[5].Spans[0].TraceID.Low)
		testOrder(trs)
	})
}

func TestFindTraceIDsTimeRange(t *testing.T) {
	t.Parallel()
	lower := time.UnixMicro(1_792_750_500_000_000).UTC()
	upper := lower.Add(10 * time.Millisecond)
	const (
		beforeLower = iota + 1
		onLower
		belowUpper
		onUpper
		afterUpper
	)
	starts := map[uint64]time.Time{
		beforeLower: lower.Add(-time.Microsecond),
		onLower:     lower,
		belowUpper:  upper.Add(-time.Microsecond),
		onUpper:     upper,
		afterUpper:  upper.Add(time.Microsecond),
	}
	// Each search reads the time range from a different index, or from the primary keys.
	searches := []struct {
		name  string
		query spanstore.TraceQueryParameters
	}{
		{name: "no service"},
		{name: "service", query: spanstore.TraceQueryParameters{ServiceName: "service"}},
		{name: "operation", query: spanstore.TraceQueryParameters{ServiceName: "service", OperationName: "operation"}},
		{name: "tag", query: spanstore.TraceQueryParameters{ServiceName: "service", Tags: map[string]string{"k": "v"}}},
		{name: "duration", query: spanstore.TraceQueryParameters{DurationMin: time.Millisecond}},
	}
	ranges := []struct {
		name     string
		min, max time.Time
		expected []uint64
	}{
		{name: "bounds on spans", min: lower, max: upper, expected: []uint64{onLower, belowUpper}},
		{name: "adjacent range", min: upper, max: upper.Add(time.Millisecond), expected: []uint64{onUpper, afterUpper}},
		{name: "upper bound one nanosecond after a span", min: lower, max: upper.Add(time.Nanosecond), expected: []uint64{onLower, belowUpper, onUpper}},
		{name: "upper bound at the end of a microsecond", min: lower, max: upper.Add(999 * time.Nanosecond), expected: []uint64{onLower, belowUpper, onUpper}},
		{name: "lower bound inside a microsecond", min: lower.Add(time.Nanosecond), max: upper, expected: []uint64{onLower, belowUpper}},
		{name: "equal bounds", min: lower, max: lower},
		{name: "latest upper bound", min: upper, max: time.Unix(0, math.MaxInt64), expected: []uint64{onUpper, afterUpper}},
	}
	runFactoryTest(t, func(tb testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		for id, start := range starts {
			require.NoError(tb, sw.WriteSpan(context.Background(), &model.Span{
				TraceID:       model.NewTraceID(0, id),
				SpanID:        model.NewSpanID(id),
				OperationName: "operation",
				Process:       model.NewProcess("service", nil),
				StartTime:     start,
				Duration:      time.Second,
				Tags:          model.KeyValues{model.String("k", "v")},
			}))
		}
		for _, search := range searches {
			for _, tr := range ranges {
				query := search.query
				query.StartTimeMin, query.StartTimeMax = tr.min, tr.max
				ids, err := sr.FindTraceIDs(context.Background(), &query)
				require.NoError(tb, err)
				var found []uint64
				for _, id := range ids {
					found = append(found, id.Low)
				}
				assert.ElementsMatch(tb, tr.expected, found, "%s, %s", search.name, tr.name)
			}
		}
	})
}

// A search by duration must not match a trace through a span that starts outside the time range,
// when another span of the trace starts inside it.
func TestFindTraceIDsDurationOutsideTimeRange(t *testing.T) {
	t.Parallel()
	lower := time.UnixMicro(1_792_750_500_000_000).UTC()
	upper := lower.Add(10 * time.Millisecond)
	const (
		longBeforeLower = iota + 1
		longOnLower
		longOnUpper
	)
	longSpanStarts := map[uint64]time.Time{
		longBeforeLower: lower.Add(-time.Microsecond),
		longOnLower:     lower,
		longOnUpper:     upper,
	}
	runFactoryTest(t, func(tb testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		write := func(traceID, spanID uint64, start time.Time, duration time.Duration) {
			require.NoError(tb, sw.WriteSpan(context.Background(), &model.Span{
				TraceID:       model.NewTraceID(0, traceID),
				SpanID:        model.NewSpanID(spanID),
				OperationName: "operation",
				Process:       model.NewProcess("service", nil),
				StartTime:     start,
				Duration:      duration,
			}))
		}
		for id, start := range longSpanStarts {
			write(id, 1, start, time.Minute)
			write(id, 2, lower.Add(time.Millisecond), time.Millisecond)
		}
		for _, service := range []string{"", "service"} {
			ids, err := sr.FindTraceIDs(context.Background(), &spanstore.TraceQueryParameters{
				ServiceName:  service,
				StartTimeMin: lower,
				StartTimeMax: upper,
				DurationMin:  time.Second,
			})
			require.NoError(tb, err)
			assert.Equal(tb, []model.TraceID{model.NewTraceID(0, longOnLower)}, ids, "service %q", service)
		}
	})
}

// Timestamps are unsigned, so rounding up a bound in the last two microseconds before 1970 must not
// wrap around to zero.
func TestFindTraceIDsBefore1970(t *testing.T) {
	t.Parallel()
	starts := map[uint64]time.Time{
		1: time.Unix(0, -5500),
		2: time.Unix(0, -3000),
		3: time.Unix(0, -1800),
		4: time.Unix(0, -1500),
		5: time.Unix(0, -1001),
		6: time.Unix(0, -1000),
		7: time.Unix(0, -1),
		8: time.Unix(0, 0),
		9: time.Unix(0, 1000),
	}
	queries := []spanstore.TraceQueryParameters{
		{},
		{ServiceName: "service"},
		{ServiceName: "service", OperationName: "operation"},
		{ServiceName: "service", Tags: map[string]string{"k": "v"}},
		{DurationMin: time.Millisecond},
	}
	runFactoryTest(t, func(tb testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		for id, start := range starts {
			require.NoError(tb, sw.WriteSpan(context.Background(), &model.Span{
				TraceID:       model.NewTraceID(0, id),
				SpanID:        model.NewSpanID(id),
				OperationName: "operation",
				Process:       model.NewProcess("service", nil),
				StartTime:     start,
				Duration:      time.Second,
				Tags:          model.KeyValues{model.String("k", "v")},
			}))
		}
		for _, query := range queries {
			for upper, expected := range map[int64][]uint64{
				-1500: {1, 2, 3},
				-1001: {1, 2, 3, 4},
				-1000: {1, 2, 3, 4, 5},
				-1:    {1, 2, 3, 4, 5, 6},
				0:     {1, 2, 3, 4, 5, 6, 7},
				1000:  {1, 2, 3, 4, 5, 6, 7, 8},
				2000:  {1, 2, 3, 4, 5, 6, 7, 8, 9},
				-5200: {1}, // in the same microsecond as the first span
			} {
				query.StartTimeMin, query.StartTimeMax = time.Unix(0, -10_000), time.Unix(0, upper)
				ids, err := sr.FindTraceIDs(context.Background(), &query)
				require.NoError(tb, err)
				var found []uint64
				for _, id := range ids {
					found = append(found, id.Low)
				}
				assert.ElementsMatch(tb, expected, found, "%+v, upper bound %d ns", query, upper)
			}
		}
	})
}

func TestFindTraceIDsEpochBoundary(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(tb testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		write := func(id, span uint64, ns int64, service string, duration time.Duration) {
			require.NoError(tb, sw.WriteSpan(context.Background(), &model.Span{
				TraceID: model.NewTraceID(0, id), SpanID: model.NewSpanID(span),
				Process: model.NewProcess(service, nil), OperationName: "operation",
				StartTime: time.Unix(0, ns), Duration: duration,
			}))
		}
		// The two spans share a timestamp key. Only the later span has the
		// requested service and duration, and it starts exactly on the bound.
		write(1, 1, -1800, "other", time.Microsecond)
		write(1, 2, -1500, "service", time.Second)
		write(2, 3, -1700, "service", time.Second)
		write(3, 4, 1000, "service", time.Second)
		write(4, 5, -2001, "service", time.Second)
		write(5, 6, -2000, "service", time.Second)
		for _, query := range []spanstore.TraceQueryParameters{
			{ServiceName: "service"}, {DurationMin: time.Millisecond},
		} {
			query.StartTimeMin, query.StartTimeMax = time.Unix(0, -1999), time.Unix(0, -1500)
			ids, err := sr.FindTraceIDs(context.Background(), &query)
			require.NoError(tb, err)
			assert.Equal(tb, []model.TraceID{model.NewTraceID(0, 2)}, ids)
		}
		for _, query := range []spanstore.TraceQueryParameters{{}, {ServiceName: "service"}} {
			query.StartTimeMin, query.StartTimeMax = time.Unix(0, -3000), time.Unix(0, -2000)
			ids, err := sr.FindTraceIDs(t.Context(), &query)
			require.NoError(tb, err)
			assert.Equal(tb, []model.TraceID{model.NewTraceID(0, 4)}, ids)

			query.StartTimeMin, query.StartTimeMax = time.Unix(0, -2000), time.Unix(0, 2000)
			query.NumTraces = 1
			ids, err = sr.FindTraceIDs(t.Context(), &query)
			require.NoError(tb, err)
			assert.Equal(tb, []model.TraceID{model.NewTraceID(0, 3)}, ids)
		}
	})
}

func TestFindNothing(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(_ testing.TB, _ spanstore.Writer, sr spanstore.Reader) {
		startT := time.Now()
		params := &spanstore.TraceQueryParameters{
			StartTimeMin: startT,
			StartTimeMax: startT.Add(time.Duration(time.Millisecond * 10)),
			ServiceName:  "service-1",
		}

		trs, err := sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Empty(t, trs)

		tr, err := sr.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: model.TraceID{Low: 0, High: 0}})
		assert.Equal(t, spanstore.ErrTraceNotFound, err)
		assert.Nil(t, tr)
	})
}

func TestWriteDuplicates(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, _ spanstore.Reader) {
		tid := time.Now()
		times := 40
		spans := 3
		for i := range times {
			for j := range spans {
				s := model.Span{
					TraceID: model.TraceID{
						Low:  uint64(0),
						High: 1,
					},
					SpanID:        model.SpanID(j),
					OperationName: "operation",
					Process: &model.Process{
						ServiceName: "service",
					},
					StartTime: tid.Add(time.Duration(10)),
					Duration:  time.Duration(i + j),
				}
				err := sw.WriteSpan(context.Background(), &s)
				require.NoError(t, err)
			}
		}
	})
}

func TestFailedWriteDoesNotCacheNames(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		s := model.Span{
			TraceID:       model.TraceID{Low: 1, High: 1},
			SpanID:        model.SpanID(1),
			OperationName: "operation",
			Process:       &model.Process{ServiceName: "service"},
			StartTime:     time.Now(),
			Duration:      time.Millisecond,
			// The tag value goes into an index key, and Badger rejects keys
			// longer than 65000 bytes, so the write fails.
			Tags: []model.KeyValue{{Key: "key", VType: model.StringType, VStr: strings.Repeat("x", 70000)}},
		}
		err := sw.WriteSpan(context.Background(), &s)
		require.ErrorContains(t, err, "exceeded 65000 limit")

		services, err := sr.GetServices(context.Background())
		require.NoError(t, err)
		assert.Empty(t, services)

		operations, err := sr.GetOperations(context.Background(), tracestore.OperationQueryParams{ServiceName: "service"})
		require.NoError(t, err)
		assert.Empty(t, operations)
	})
}

func TestMenuSeeks(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		tid := time.Now()
		traces := 40
		services := 4
		spans := 3
		for i := range traces {
			for j := range spans {
				s := model.Span{
					TraceID: model.TraceID{
						Low:  uint64(i),
						High: 1,
					},
					SpanID:        model.SpanID(j),
					OperationName: fmt.Sprintf("operation-%d", j),
					Process: &model.Process{
						ServiceName: fmt.Sprintf("service-%d", i%services),
					},
					StartTime: tid.Add(time.Duration(i)),
					Duration:  time.Duration(i + j),
				}
				err := sw.WriteSpan(context.Background(), &s)
				require.NoError(t, err)
			}
		}

		operations, err := sr.GetOperations(
			context.Background(),
			tracestore.OperationQueryParams{ServiceName: "service-1"},
		)
		require.NoError(t, err)

		serviceList, err := sr.GetServices(context.Background())
		require.NoError(t, err)

		assert.Len(t, operations, spans)
		assert.Len(t, serviceList, services)
	})
}

func TestPersist(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	p := func(t *testing.T, dir string, test func(t *testing.T, sw spanstore.Writer, sr spanstore.Reader)) {
		f := badger.NewFactory()
		f.Config.Ephemeral = false
		f.Config.Directories.Keys = dir
		f.Config.Directories.Values = dir
		err := f.Initialize(metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		defer func() {
			require.NoError(t, f.Close())
		}()

		sw, err := f.CreateSpanWriter()
		require.NoError(t, err)

		sr, err := f.CreateSpanReader()
		require.NoError(t, err)

		test(t, sw, sr)
	}

	p(t, dir, func(t *testing.T, sw spanstore.Writer, _ spanstore.Reader) {
		s := model.Span{
			TraceID: model.TraceID{
				Low:  uint64(1),
				High: 1,
			},
			SpanID:        model.SpanID(4),
			OperationName: "operation-p",
			Process: &model.Process{
				ServiceName: "service-p",
			},
			StartTime: time.Now(),
			Duration:  time.Duration(1 * time.Hour),
		}
		err := sw.WriteSpan(context.Background(), &s)
		require.NoError(t, err)
	})

	p(t, dir, func(t *testing.T, _ spanstore.Writer, sr spanstore.Reader) {
		trace, err := sr.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: model.TraceID{
			Low:  uint64(1),
			High: 1,
		}})
		require.NoError(t, err)
		assert.Equal(t, "operation-p", trace.Spans[0].OperationName)

		services, err := sr.GetServices(context.Background())
		require.NoError(t, err)
		assert.Len(t, services, 1)
	})
}

// Opens a badger db and runs a test on it.
func runFactoryTest(tb testing.TB, test func(tb testing.TB, sw spanstore.Writer, sr spanstore.Reader)) {
	f := badger.NewFactory()
	f.Config.Ephemeral = true
	f.Config.SyncWrites = false
	err := f.Initialize(metrics.NullFactory, zap.NewNop())
	require.NoError(tb, err)
	defer func() {
		require.NoError(tb, f.Close())
	}()

	sw, err := f.CreateSpanWriter()
	require.NoError(tb, err)

	sr, err := f.CreateSpanReader()
	require.NoError(tb, err)

	test(tb, sw, sr)
}

// Benchmarks intended for profiling

func writeSpans(sw spanstore.Writer, tags []model.KeyValue, services, operations []string, traces, spans int, high uint64, tid time.Time) {
	for i := range traces {
		for j := range spans {
			s := model.Span{
				TraceID: model.TraceID{
					Low:  uint64(i),
					High: high,
				},
				SpanID:        model.SpanID(j),
				OperationName: operations[j],
				Process: &model.Process{
					ServiceName: services[j],
				},
				Tags:      tags,
				StartTime: tid.Add(time.Duration(time.Millisecond)),
				Duration:  time.Duration(time.Millisecond * time.Duration(i+j)),
			}
			_ = sw.WriteSpan(context.Background(), &s)
		}
	}
}

func BenchmarkWrites(b *testing.B) {
	runFactoryTest(b, func(_ testing.TB, sw spanstore.Writer, _ spanstore.Reader) {
		tid := time.Now()
		traces := 1000
		spans := 32
		tagsCount := 64
		tags, services, operations := makeWriteSupports(tagsCount, spans)

		f, err := os.Create("writes.out")
		if err != nil {
			b.Fatal("could not create CPU profile: ", err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			b.Fatal("could not start CPU profile: ", err)
		}
		defer pprof.StopCPUProfile()

		b.ResetTimer()
		for a := 0; a < b.N; a++ {
			writeSpans(sw, tags, services, operations, traces, spans, uint64(0), tid)
		}
		b.StopTimer()
	})
}

func makeWriteSupports(tagsCount, spans int) (tags []model.KeyValue, services []string, operations []string) {
	tags = make([]model.KeyValue, tagsCount)
	for i := range tagsCount {
		tags[i] = model.KeyValue{
			Key:  fmt.Sprintf("a%d", i),
			VStr: fmt.Sprintf("b%d", i),
		}
	}
	operations = make([]string, spans)
	for j := range spans {
		operations[j] = fmt.Sprintf("operation-%d", j)
	}
	services = make([]string, spans)
	for i := range spans {
		services[i] = fmt.Sprintf("service-%d", i)
	}

	return tags, services, operations
}

func makeReadBenchmark(b *testing.B, _ time.Time, params *spanstore.TraceQueryParameters, outputFile string) {
	runLargeFactoryTest(b, func(_ testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		tid := time.Now()

		// Total amount of traces is traces * tracesTimes
		traces := 1000
		tracesTimes := 1

		// Total amount of spans written is traces * tracesTimes * spans
		spans := 32

		// Default is 160k

		tagsCount := 64
		tags, services, operations := makeWriteSupports(tagsCount, spans)

		for h := range tracesTimes {
			writeSpans(sw, tags, services, operations, traces, spans, uint64(h), tid)
		}

		f, err := os.Create(outputFile)
		if err != nil {
			b.Fatal("could not create CPU profile: ", err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			b.Fatal("could not start CPU profile: ", err)
		}
		defer pprof.StopCPUProfile()

		b.ResetTimer()
		for a := 0; a < b.N; a++ {
			sr.FindTraces(context.Background(), params)
		}
		b.StopTimer()
	})
}

func BenchmarkServiceTagsRangeQueryLimitIndexFetch(b *testing.B) {
	tid := time.Now()
	params := &spanstore.TraceQueryParameters{
		StartTimeMin: tid,
		StartTimeMax: tid.Add(time.Duration(time.Millisecond * 2000)),
		ServiceName:  "service-1",
		Tags: map[string]string{
			"a8": "b8",
		},
	}

	params.DurationMin = time.Duration(1 * time.Millisecond) // durationQuery takes 53% of total execution time..
	params.NumTraces = 50

	makeReadBenchmark(b, tid, params, "scanrangeandindexlimit.out")
}

func BenchmarkServiceIndexLimitFetch(b *testing.B) {
	tid := time.Now()
	params := &spanstore.TraceQueryParameters{
		StartTimeMin: tid,
		StartTimeMax: tid.Add(time.Duration(time.Millisecond * 2000)),
		ServiceName:  "service-1",
	}

	params.NumTraces = 50

	makeReadBenchmark(b, tid, params, "serviceindexlimit.out")
}

// Opens a badger db and runs a test on it.
func runLargeFactoryTest(tb testing.TB, test func(tb testing.TB, sw spanstore.Writer, sr spanstore.Reader)) {
	assertion := require.New(tb)
	f := badger.NewFactory()

	dir := filepath.Join(tb.TempDir(), "badger-testRun")
	err := os.MkdirAll(dir, 0o700)
	assertion.NoError(err)
	f.Config.Directories.Keys = dir
	f.Config.Directories.Values = dir
	f.Config.Ephemeral = false
	f.Config.SyncWrites = false

	err = f.Initialize(metrics.NullFactory, zap.NewNop())
	assertion.NoError(err)
	defer func() {
		err := f.Close()
		os.RemoveAll(dir)
		require.NoError(tb, err)
	}()

	sw, err := f.CreateSpanWriter()
	assertion.NoError(err)

	sr, err := f.CreateSpanReader()
	assertion.NoError(err)

	test(tb, sw, sr)
}

// TestRandomTraceID from issue #1808
func TestRandomTraceID(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		s1 := model.Span{
			TraceID: model.TraceID{
				Low:  uint64(14767110704788176287),
				High: 0,
			},
			SpanID:        model.SpanID(14976775253976086374),
			OperationName: "/",
			Process: &model.Process{
				ServiceName: "nginx",
			},
			Tags: model.KeyValues{
				model.KeyValue{
					Key:   "http.request_id",
					VStr:  "first",
					VType: model.StringType,
				},
			},
			StartTime: time.Now(),
			Duration:  1 * time.Second,
		}
		err := sw.WriteSpan(context.Background(), &s1)
		require.NoError(t, err)

		s2 := model.Span{
			TraceID: model.TraceID{
				Low:  uint64(4775132888371984950),
				High: 0,
			},
			SpanID:        model.SpanID(13576481569227028654),
			OperationName: "/",
			Process: &model.Process{
				ServiceName: "nginx",
			},
			Tags: model.KeyValues{
				model.KeyValue{
					Key:   "http.request_id",
					VStr:  "second",
					VType: model.StringType,
				},
			},
			StartTime: time.Now(),
			Duration:  1 * time.Second,
		}
		err = sw.WriteSpan(context.Background(), &s2)
		require.NoError(t, err)

		params := &spanstore.TraceQueryParameters{
			StartTimeMin: time.Now().Add(-1 * time.Minute),
			StartTimeMax: time.Now(),
			ServiceName:  "nginx",
			Tags: map[string]string{
				"http.request_id": "second",
			},
		}
		traces, err := sr.FindTraces(context.Background(), params)
		require.NoError(t, err)
		assert.Len(t, traces, 1)
	})
}
