// Copyright (c) 2018 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore_test

import (
	"context"
	"fmt"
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
		startT := time.Now()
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
		assert.Len(t, trs, 5)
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

func TestErrorTagSearch(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		base := time.Now().Truncate(time.Millisecond)
		write := func(traceLow uint64, spanID uint64, op string, offset time.Duration, tags ...model.KeyValue) {
			s := model.Span{
				TraceID:       model.TraceID{High: 1, Low: traceLow},
				SpanID:        model.SpanID(spanID),
				OperationName: op,
				Process:       &model.Process{ServiceName: "checkout"},
				StartTime:     base.Add(offset),
				Duration:      10 * time.Millisecond,
				Tags:          tags,
			}
			require.NoError(t, sw.WriteSpan(context.Background(), &s))
		}

		// Older healthy traces (no error tag, like OTLP UNSET/OK)
		write(1, 1, "validate", 1*time.Millisecond)
		write(2, 2, "validate", 2*time.Millisecond)

		// Mixed trace: one error span ("pay") and one non-error span ("validate")
		write(3, 31, "pay", 3*time.Millisecond, model.Bool("error", true))
		write(3, 32, "validate", 3*time.Millisecond)

		// Newer pure-error traces (sit ahead of healthy traces in newest-first order)
		write(4, 4, "pay", 4*time.Millisecond, model.Bool("error", true))
		write(5, 5, "pay", 5*time.Millisecond, model.Bool("error", true))

		// Trace with a non-boolean literal error tag
		write(6, 6, "pay", 6*time.Millisecond, model.String("error", "oops"))

		findIDs := func(op string, tags map[string]string, limit uint32) []uint64 {
			ids, err := sr.FindTraceIDs(context.Background(), &spanstore.TraceQueryParameters{
				ServiceName:   "checkout",
				OperationName: op,
				StartTimeMin:  base,
				StartTimeMax:  base.Add(10 * time.Millisecond),
				Tags:          tags,
				NumTraces:     limit,
			})
			require.NoError(t, err)
			out := make([]uint64, len(ids))
			for i, id := range ids {
				out[i] = id.Low
			}
			return out
		}

		// error=false returns non-error and mixed traces, excluding pure-error traces (4, 5)
		assert.Equal(t, []uint64{6, 3, 2, 1}, findIDs("", map[string]string{"error": "false"}, 10))

		// limit applies AFTER excluding pure-error traces 5 and 4
		assert.Equal(t, []uint64{6, 3}, findIDs("", map[string]string{"error": "false"}, 2))

		// operation + error=false: mixed trace 3 matches "validate", not "pay"
		assert.Equal(t, []uint64{3, 2, 1}, findIDs("validate", map[string]string{"error": "false"}, 10))
		assert.Equal(t, []uint64{6}, findIDs("pay", map[string]string{"error": "false"}, 10))

		// error=true returns traces that have an error=true span (5, 4, 3)
		assert.Equal(t, []uint64{5, 4, 3}, findIDs("", map[string]string{"error": "true"}, 10))

		// non-boolean error value keeps literal tag matching
		assert.Equal(t, []uint64{6}, findIDs("", map[string]string{"error": "oops"}, 10))
	})
}

func TestErrorFalseMatchesAcrossNonErrorSpans(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(t testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		ctx := context.Background()
		start := time.Now().Truncate(time.Millisecond)
		traceID := model.TraceID{High: 1, Low: 1}
		write := func(id model.SpanID, operation string, duration time.Duration, tags ...model.KeyValue) {
			require.NoError(t, sw.WriteSpan(ctx, &model.Span{
				TraceID:       traceID,
				SpanID:        id,
				OperationName: operation,
				Process:       &model.Process{ServiceName: "checkout"},
				StartTime:     start,
				Duration:      duration,
				Tags:          tags,
			}))
		}
		write(1, "validate", 5*time.Millisecond, model.String("foo", "bar"))
		write(2, "pay", 20*time.Millisecond, model.String("env", "prod"))

		query := &spanstore.TraceQueryParameters{
			ServiceName:   "checkout",
			OperationName: "pay",
			StartTimeMin:  start.Add(-time.Millisecond),
			StartTimeMax:  start.Add(time.Millisecond),
			DurationMin:   10 * time.Millisecond,
			Tags:          map[string]string{"error": "false", "foo": "bar", "env": "prod"},
		}
		ids, err := sr.FindTraceIDs(ctx, query)
		require.NoError(t, err)
		require.Equal(t, []model.TraceID{traceID}, ids)

		// An error span does not invalidate predicates satisfied by the non-error spans.
		write(3, "refund", 20*time.Millisecond, model.Bool("error", true), model.String("event", "declined"))
		ids, err = sr.FindTraceIDs(ctx, query)
		require.NoError(t, err)
		assert.Equal(t, []model.TraceID{traceID}, ids)

		query.Tags["event"] = "declined"
		ids, err = sr.FindTraceIDs(ctx, query)
		require.NoError(t, err)
		assert.Empty(t, ids)
	})
}

func TestErrorFalseSpanFilteringEdgeCases(t *testing.T) {
	t.Parallel()
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, sr spanstore.Reader) {
		base := time.Now().Truncate(time.Millisecond)
		writeSpan := func(s model.Span) {
			require.NoError(t, sw.WriteSpan(context.Background(), &s))
		}

		// Trace 1: mixed across services — checkout errored, billing succeeded.
		// Must NOT match checkout + error=false.
		writeSpan(model.Span{
			TraceID:       model.TraceID{High: 2, Low: 1},
			SpanID:        1,
			OperationName: "pay",
			Process:       &model.Process{ServiceName: "checkout"},
			StartTime:     base.Add(2 * time.Millisecond),
			Duration:      20 * time.Millisecond,
			Tags:          model.KeyValues{model.Bool("error", true)},
		})
		writeSpan(model.Span{
			TraceID:       model.TraceID{High: 2, Low: 1},
			SpanID:        2,
			OperationName: "charge",
			Process:       &model.Process{ServiceName: "billing"},
			StartTime:     base.Add(2 * time.Millisecond),
			Duration:      20 * time.Millisecond,
		})

		// Trace 2: checkout errored in window, non-error span is outside time window.
		writeSpan(model.Span{
			TraceID:       model.TraceID{High: 2, Low: 2},
			SpanID:        3,
			OperationName: "pay",
			Process:       &model.Process{ServiceName: "checkout"},
			StartTime:     base.Add(3 * time.Millisecond),
			Duration:      20 * time.Millisecond,
			Tags:          model.KeyValues{model.Bool("error", true)},
		})
		writeSpan(model.Span{
			TraceID:       model.TraceID{High: 2, Low: 2},
			SpanID:        4,
			OperationName: "pay",
			Process:       &model.Process{ServiceName: "checkout"},
			StartTime:     base.Add(50 * time.Millisecond),
			Duration:      20 * time.Millisecond,
		})

		// Trace 3: checkout errored with duration 20ms; non-error spans have 5ms (too short) and 50ms (too long).
		writeSpan(model.Span{
			TraceID:       model.TraceID{High: 2, Low: 3},
			SpanID:        5,
			OperationName: "pay",
			Process:       &model.Process{ServiceName: "checkout"},
			StartTime:     base.Add(4 * time.Millisecond),
			Duration:      20 * time.Millisecond,
			Tags:          model.KeyValues{model.Bool("error", true)},
		})
		writeSpan(model.Span{
			TraceID:       model.TraceID{High: 2, Low: 3},
			SpanID:        6,
			OperationName: "pay",
			Process:       &model.Process{ServiceName: "checkout"},
			StartTime:     base.Add(4 * time.Millisecond),
			Duration:      5 * time.Millisecond,
		})
		writeSpan(model.Span{
			TraceID:       model.TraceID{High: 2, Low: 3},
			SpanID:        7,
			OperationName: "pay",
			Process:       &model.Process{ServiceName: "checkout"},
			StartTime:     base.Add(4 * time.Millisecond),
			Duration:      50 * time.Millisecond,
		})

		// Trace 4: checkout errored with env=prod; non-error span has env=staging (tag mismatch).
		writeSpan(model.Span{
			TraceID:       model.TraceID{High: 2, Low: 4},
			SpanID:        8,
			OperationName: "pay",
			Process:       &model.Process{ServiceName: "checkout"},
			StartTime:     base.Add(5 * time.Millisecond),
			Duration:      20 * time.Millisecond,
			Tags:          model.KeyValues{model.Bool("error", true), model.String("env", "prod")},
		})
		writeSpan(model.Span{
			TraceID:       model.TraceID{High: 2, Low: 4},
			SpanID:        9,
			OperationName: "pay",
			Process:       &model.Process{ServiceName: "checkout"},
			StartTime:     base.Add(5 * time.Millisecond),
			Duration:      20 * time.Millisecond,
			Tags:          model.KeyValues{model.String("env", "staging")},
		})

		// Trace 5: mixed trace where matching tags live on Process.Tags and Logs.Fields.
		writeSpan(model.Span{
			TraceID:       model.TraceID{High: 2, Low: 5},
			SpanID:        10,
			OperationName: "pay",
			Process:       &model.Process{ServiceName: "checkout"},
			StartTime:     base.Add(6 * time.Millisecond),
			Duration:      20 * time.Millisecond,
			Tags:          model.KeyValues{model.Bool("error", true)},
		})
		writeSpan(model.Span{
			TraceID:       model.TraceID{High: 2, Low: 5},
			SpanID:        11,
			OperationName: "pay",
			Process: &model.Process{
				ServiceName: "checkout",
				Tags:        model.KeyValues{model.String("region", "us-east")},
			},
			StartTime: base.Add(6 * time.Millisecond),
			Duration:  20 * time.Millisecond,
			Logs: []model.Log{{
				Timestamp: base.Add(6 * time.Millisecond),
				Fields:    model.KeyValues{model.String("event", "settled")},
			}},
		})

		// Empty candidates for an unknown service.
		ids, err := sr.FindTraceIDs(context.Background(), &spanstore.TraceQueryParameters{
			ServiceName:  "unknown-service",
			StartTimeMin: base,
			StartTimeMax: base.Add(10 * time.Millisecond),
			Tags:         map[string]string{"error": "false"},
		})
		require.NoError(t, err)
		assert.Empty(t, ids)

		// Traces 1, 2, 3, 4 all excluded under time + duration + env=prod; none match env=prod without error.
		ids, err = sr.FindTraceIDs(context.Background(), &spanstore.TraceQueryParameters{
			ServiceName:  "checkout",
			StartTimeMin: base,
			StartTimeMax: base.Add(10 * time.Millisecond),
			DurationMin:  10 * time.Millisecond,
			DurationMax:  30 * time.Millisecond,
			Tags:         map[string]string{"error": "false", "env": "prod"},
		})
		require.NoError(t, err)
		assert.Empty(t, ids)

		// Time + duration bounds exclude traces 1, 2, 3; only trace 4 (non-error staging) and trace 5 match.
		ids, err = sr.FindTraceIDs(context.Background(), &spanstore.TraceQueryParameters{
			ServiceName:  "checkout",
			StartTimeMin: base,
			StartTimeMax: base.Add(10 * time.Millisecond),
			DurationMin:  10 * time.Millisecond,
			DurationMax:  30 * time.Millisecond,
			Tags:         map[string]string{"error": "false"},
		})
		require.NoError(t, err)
		assert.Equal(t, []model.TraceID{{High: 2, Low: 5}, {High: 2, Low: 4}}, ids)

		// Process.Tags + Logs.Fields match on trace 5's non-error span.
		ids, err = sr.FindTraceIDs(context.Background(), &spanstore.TraceQueryParameters{
			ServiceName:  "checkout",
			StartTimeMin: base,
			StartTimeMax: base.Add(10 * time.Millisecond),
			Tags:         map[string]string{"error": "false", "region": "us-east", "event": "settled"},
		})
		require.NoError(t, err)
		assert.Equal(t, []model.TraceID{{High: 2, Low: 5}}, ids)
	})
}
