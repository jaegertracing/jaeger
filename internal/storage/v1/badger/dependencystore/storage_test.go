// Copyright (c) 2018 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dependencystore_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/servicehops"
	"github.com/jaegertracing/jaeger/internal/servicehops/fixtures"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/dependencystore"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

// Opens a badger db and runs a test on it.
func runFactoryTest(tb testing.TB, test func(tb testing.TB, sw spanstore.Writer, dr dependencystore.Reader)) {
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

	dr, err := f.CreateDependencyReader()
	require.NoError(tb, err)

	test(tb, sw, dr)
}

func TestDependencyReader(t *testing.T) {
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, dr dependencystore.Reader) {
		tid := time.Now()
		links, err := dr.GetDependencies(context.Background(), tid, time.Hour)
		require.NoError(t, err)
		assert.Empty(t, links)

		traces := 40
		spans := 3
		for i := range traces {
			for j := range spans {
				s := model.Span{
					TraceID: model.TraceID{
						Low:  uint64(i),
						High: 1,
					},
					SpanID:        model.SpanID(j),
					OperationName: "operation-a",
					Process: &model.Process{
						ServiceName: fmt.Sprintf("service-%d", j),
					},
					StartTime: tid.Add(time.Duration(i)),
					Duration:  time.Duration(i + j),
				}
				if j > 0 {
					s.References = []model.SpanRef{model.NewChildOfRef(s.TraceID, model.SpanID(j-1))}
				}
				err := sw.WriteSpan(context.Background(), &s)
				require.NoError(t, err)
			}
		}
		links, err = dr.GetDependencies(context.Background(), time.Now(), time.Hour)
		require.NoError(t, err)
		assert.NotEmpty(t, links)
		assert.Len(t, links, spans-1)                       // First span does not create a dependency
		assert.Equal(t, uint64(traces), links[0].CallCount) // Each trace calls the same services
	})
}

func TestDependencyReaderReadsAllTracesInWindow(t *testing.T) {
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, dr dependencystore.Reader) {
		start := time.Now().Add(-time.Minute)
		// More traces than the default trace search limit of 100. The oldest
		// trace is the only one that calls payments.
		traces := 150
		for i := range traces {
			child := "database"
			if i == 0 {
				child = "payments"
			}
			traceID := model.TraceID{Low: uint64(i), High: 1}
			parent := model.Span{
				TraceID:       traceID,
				SpanID:        model.SpanID(1),
				OperationName: "request",
				Process:       &model.Process{ServiceName: "frontend"},
				StartTime:     start.Add(time.Duration(i) * time.Millisecond),
				Duration:      time.Millisecond,
			}
			span := parent
			span.SpanID = model.SpanID(2)
			span.Process = &model.Process{ServiceName: child}
			span.References = []model.SpanRef{model.NewChildOfRef(traceID, parent.SpanID)}
			require.NoError(t, sw.WriteSpan(context.Background(), &parent))
			require.NoError(t, sw.WriteSpan(context.Background(), &span))
		}

		links, err := dr.GetDependencies(context.Background(), time.Now(), time.Hour)
		require.NoError(t, err)
		callCounts := map[string]uint64{}
		for _, link := range links {
			callCounts[link.Parent+"->"+link.Child] = link.CallCount
		}
		assert.Equal(t, map[string]uint64{
			"frontend->database": uint64(traces - 1),
			"frontend->payments": 1,
		}, callCounts)
	})
}

// The store returns the links that each fixture of RFC 0023 states, among them
// a link from a service to itself and a link to a callee that reports no spans.
func TestDependencyReaderServiceHopsFixtures(t *testing.T) {
	for _, name := range fixtures.Names() {
		t.Run(name, func(t *testing.T) {
			traces, err := fixtures.ReadTraces(name)
			require.NoError(t, err)
			expected, err := fixtures.ReadExpected(name)
			require.NoError(t, err)
			if expected.Links == nil {
				t.Skip("the fixture states no links")
			}
			var expectedLinks []model.DependencyLink
			for _, link := range expected.Links {
				expectedLinks = append(expectedLinks, model.DependencyLink{
					Parent:    link.Caller[0],
					Child:     link.Callee[0],
					CallCount: uint64(link.Hops),
				})
			}

			runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, dr dependencystore.Reader) {
				require.NoError(t, v1adapter.NewTraceWriter(sw).WriteTraces(context.Background(), traces))
				// The window holds every trace that the store can hold.
				now := time.Now()
				links, err := dr.GetDependencies(context.Background(), now, now.Sub(time.Unix(1, 0)))
				require.NoError(t, err)
				assert.Equal(t, expectedLinks, links)
			})
		})
	}
}

// While the gate is disabled, the store counts a call only where a span and its
// parent have different service names. F02-boundaries then loses the four
// calls inside service A and the call to the callee E, which reports no spans.
func TestDependencyReaderDependencyGraphGateDisabled(t *testing.T) {
	testutils.SetFeatureGate(t, servicehops.DependencyGraphGate, false)
	traces, err := fixtures.ReadTraces("F02-boundaries")
	require.NoError(t, err)
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, dr dependencystore.Reader) {
		require.NoError(t, v1adapter.NewTraceWriter(sw).WriteTraces(context.Background(), traces))
		now := time.Now()
		links, err := dr.GetDependencies(context.Background(), now, now.Sub(time.Unix(1, 0)))
		require.NoError(t, err)
		assert.ElementsMatch(t, []model.DependencyLink{
			{Parent: "A", Child: "B", CallCount: 2},
			{Parent: "A", Child: "C", CallCount: 2},
		}, links)
	})
}

func TestDependencyReaderStopsWhenCancelled(t *testing.T) {
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, dr dependencystore.Reader) {
		span := model.Span{
			TraceID:   model.TraceID{Low: 1, High: 1},
			SpanID:    model.SpanID(1),
			Process:   &model.Process{ServiceName: "frontend"},
			StartTime: time.Now().Add(-time.Minute),
		}
		require.NoError(t, sw.WriteSpan(context.Background(), &span))

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		links, err := dr.GetDependencies(ctx, time.Now(), time.Hour)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, links)
	})
}

func BenchmarkGetDependencies(b *testing.B) {
	for _, traces := range []int{1000, 10000} {
		// inWindowPct of the traces are inside the lookback window; the rest are older.
		for _, inWindowPct := range []int{100, 10} {
			b.Run(fmt.Sprintf("traces=%d/inWindow=%d%%", traces, inWindowPct), func(b *testing.B) {
				runFactoryTest(b, func(_ testing.TB, sw spanstore.Writer, dr dependencystore.Reader) {
					now := time.Now()
					for i := range traces {
						st := now.Add(-time.Minute)
						if i*100 >= traces*inWindowPct {
							st = now.Add(-3 * time.Hour)
						}
						tid := model.TraceID{High: 1, Low: uint64(i)}
						for j := range 5 {
							s := model.Span{
								TraceID:       tid,
								SpanID:        model.SpanID(j + 1),
								OperationName: "op",
								Process:       &model.Process{ServiceName: fmt.Sprintf("svc-%d", j)},
								StartTime:     st.Add(time.Duration(j) * time.Microsecond),
							}
							if j > 0 {
								s.References = []model.SpanRef{model.NewChildOfRef(tid, model.SpanID(j))}
							}
							if err := sw.WriteSpan(context.Background(), &s); err != nil {
								b.Fatal(err)
							}
						}
					}
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						if _, err := dr.GetDependencies(context.Background(), now, time.Hour); err != nil {
							b.Fatal(err)
						}
					}
				})
			})
		}
	}
}
