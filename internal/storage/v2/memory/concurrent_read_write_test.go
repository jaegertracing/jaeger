// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// TestConcurrentTraceReadWrite checks that public trace reads and writes can
// run concurrently without data races, using separately owned write batches.
func TestConcurrentTraceReadWrite(t *testing.T) {
	for _, method := range []string{"GetTraces", "FindTraces"} {
		t.Run(method, func(t *testing.T) {
			ctx := context.Background()
			store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
			require.NoError(t, err)
			id := pcommon.TraceID{1}
			newBatch := func(sequence int) ptrace.Traces {
				td := ptrace.NewTraces()
				rs := td.ResourceSpans().AppendEmpty()
				rs.Resource().Attributes().PutStr("service.name", "repro")
				span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
				span.SetTraceID(id)
				span.SetSpanID(pcommon.SpanID{byte(sequence), byte(sequence >> 8)})
				span.SetName("operation")
				span.SetStartTimestamp(1000000000)
				span.SetEndTimestamp(1000000001)
				return td
			}
			require.NoError(t, store.WriteTraces(ctx, newBatch(1)))
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				<-start
				for i := range 300 {
					if err := store.WriteTraces(ctx, newBatch(i+2)); err != nil {
						t.Error(err)
						return
					}
				}
			})
			wg.Go(func() {
				<-start
				for range 300 {
					read := store.GetTraces(ctx, tracestore.GetTraceParams{TraceID: id})
					if method == "FindTraces" {
						read = store.FindTraces(ctx, tracestore.TraceQueryParams{ServiceName: "repro", SearchDepth: 10, Attributes: pcommon.NewMap()})
					}
					yielded := 0
					for traces, err := range read {
						yielded++
						if err != nil {
							t.Error(err)
							return
						}
						if len(traces) != 1 || traces[0].SpanCount() == 0 {
							t.Error("expected nonempty trace")
						}
					}
					if yielded != 1 {
						t.Errorf("expected one result, got %d", yielded)
					}
				}
			})
			close(start)
			wg.Wait()
		})
	}
}

func TestTraceReadCopyLocking(t *testing.T) {
	for _, method := range []string{"GetTraces", "FindTraces"} {
		t.Run(method, func(t *testing.T) {
			ctx := context.Background()
			store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
			require.NoError(t, err)
			id := storeOneSpan(t, store, "key", "value")
			tenant := store.getTenant("")

			origMarshal, origUnmarshal := marshalTraces, unmarshalTraces
			t.Cleanup(func() {
				marshalTraces, unmarshalTraces = origMarshal, origUnmarshal
			})
			marshalCalls, unmarshalCalls := 0, 0
			marshalTraces = func(src ptrace.Traces) ([]byte, error) {
				marshalCalls++
				locked := tenant.mu.TryLock()
				if locked {
					tenant.mu.Unlock()
				}
				assert.False(t, locked, "marshaling must hold the tenant read lock")
				readLocked := tenant.mu.TryRLock()
				if readLocked {
					tenant.mu.RUnlock()
				}
				assert.True(t, readLocked, "marshaling must allow other readers")
				return origMarshal(src)
			}
			unmarshalTraces = func(buf []byte) (ptrace.Traces, error) {
				unmarshalCalls++
				locked := tenant.mu.TryLock()
				if locked {
					tenant.mu.Unlock()
				}
				assert.True(t, locked, "unmarshaling must release the tenant lock")
				return origUnmarshal(buf)
			}

			read := store.GetTraces(ctx, tracestore.GetTraceParams{TraceID: id})
			if method == "FindTraces" {
				read = store.FindTraces(ctx, tracestore.TraceQueryParams{
					ServiceName: "svc", SearchDepth: 10, Attributes: pcommon.NewMap(),
				})
			}
			yielded := 0
			for traces, err := range read {
				yielded++
				require.NoError(t, err)
				require.Len(t, traces, 1)
				require.Equal(t, 1, traces[0].SpanCount())
				assert.Equal(t, id, traces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID())
				locked := tenant.mu.TryLock()
				if locked {
					tenant.mu.Unlock()
				}
				assert.True(t, locked, "yielding must release the tenant lock")
			}
			assert.Equal(t, 1, yielded)
			assert.Equal(t, 1, marshalCalls)
			assert.Equal(t, 1, unmarshalCalls)
		})
	}
}
