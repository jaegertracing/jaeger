// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

// The test is in an external test package because the Badger store imports
// v1adapter, and a test of the package itself cannot import Badger back.
package v1adapter_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

func TestWriteTraces(t *testing.T) {
	f := badger.NewFactory()
	err := f.Initialize(metrics.NullFactory, zap.NewNop())
	require.NoError(t, err)
	defer func() {
		require.NoError(t, f.Close())
	}()

	spanWriter, err := f.CreateSpanWriter()
	require.NoError(t, err)
	spanReader, err := f.CreateSpanReader()
	require.NoError(t, err)
	traceWriter := v1adapter.NewTraceWriter(spanWriter)

	td := ptrace.NewTraces()
	span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetSpanID(pcommon.SpanID{0, 0, 0, 0, 0, 5, 0, 0})
	tdID := pcommon.TraceID{15: 1}
	span.SetTraceID(tdID)
	err = traceWriter.WriteTraces(context.Background(), td)
	require.NoError(t, err)

	traceID, err := model.TraceIDFromBytes(tdID[:])
	require.NoError(t, err)
	query := spanstore.GetTraceParameters{TraceID: traceID}
	trace, err := spanReader.GetTrace(context.Background(), query)
	require.NoError(t, err)
	require.NotNil(t, trace)
	assert.Len(t, trace.Spans, 1)
}
