// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package badger

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	"github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

func TestNewFac(t *testing.T) {
	telset := telemetry.NoopSettings()
	telset.Logger = zaptest.NewLogger(t, zaptest.WrapOptions(zap.AddCaller()))
	f, err := NewFactory(*badger.DefaultConfig(), telset)
	require.NoError(t, err)

	_, err = f.CreateTraceReader()
	require.NoError(t, err)

	_, err = f.CreateTraceWriter()
	require.NoError(t, err)

	_, err = f.CreateDependencyReader()
	require.NoError(t, err)

	_, err = f.CreateSamplingStore(5)
	require.NoError(t, err)

	lock, err := f.CreateLock()
	require.NoError(t, err)
	assert.NotNil(t, lock)

	err = f.Purge(context.Background())
	require.NoError(t, err)

	err = f.Close()
	require.NoError(t, err)
}

func TestBadgerStorageFactoryWithConfig(t *testing.T) {
	t.Parallel()
	cfg := badger.Config{}
	_, err := NewFactory(cfg, telemetry.NoopSettings())
	require.ErrorContains(t, err, "cannot create keys directory")

	cfg = badger.Config{
		Ephemeral:             true,
		MaintenanceInterval:   5,
		MetricsUpdateInterval: 10,
	}
	factory, err := NewFactory(cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	factory.Close()
}

func TestBadgerErrorFalseSearchOTLP(t *testing.T) {
	t.Parallel()
	cfg := badger.DefaultConfig()
	cfg.Ephemeral = true
	factory, err := NewFactory(*cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, factory.Close())
	})

	writer, err := factory.CreateTraceWriter()
	require.NoError(t, err)
	reader, err := factory.CreateTraceReader()
	require.NoError(t, err)

	base := time.Now().Truncate(time.Millisecond)
	writeOTLP := func(idByte byte, offset time.Duration, code ptrace.StatusCode) pcommon.TraceID {
		tid := pcommon.TraceID{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, idByte}
		td := ptrace.NewTraces()
		rs := td.ResourceSpans().AppendEmpty()
		rs.Resource().Attributes().PutStr("service.name", "checkout")
		span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetTraceID(tid)
		span.SetSpanID(pcommon.SpanID{0, 0, 0, 0, 0, 0, 0, idByte})
		span.SetName("handle")
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(base.Add(offset)))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(base.Add(offset + 5*time.Millisecond)))
		span.Status().SetCode(code)
		require.NoError(t, writer.WriteTraces(context.Background(), td))
		return tid
	}

	unsetID := writeOTLP(1, 1*time.Millisecond, ptrace.StatusCodeUnset)
	okID := writeOTLP(2, 2*time.Millisecond, ptrace.StatusCodeOk)
	errID := writeOTLP(3, 3*time.Millisecond, ptrace.StatusCodeError)

	search := func(attrs map[string]string) []pcommon.TraceID {
		m := pcommon.NewMap()
		for k, v := range attrs {
			m.PutStr(k, v)
		}
		var got []pcommon.TraceID
		for chunk, findErr := range reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
			ServiceName:  "checkout",
			StartTimeMin: base,
			StartTimeMax: base.Add(10 * time.Millisecond),
			Attributes:   m,
			SearchDepth:  10,
		}) {
			require.NoError(t, findErr)
			for _, found := range chunk.Results {
				got = append(got, found.TraceID)
			}
		}
		return got
	}

	assert.Equal(t, []pcommon.TraceID{errID, okID, unsetID}, search(nil))
	assert.Equal(t, []pcommon.TraceID{errID}, search(map[string]string{"error": "true"}))
	assert.Equal(t, []pcommon.TraceID{okID, unsetID}, search(map[string]string{"error": "false"}))
}
