// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

// TestSkipUnusedShardsContext checks that the reader returns the caller's context unchanged
// when skipping unused shards is off, and a derived context when it is on. The parent's
// skip_unused_shards_test.go checks on the wire which statements carry the setting.
func TestSkipUnusedShardsContext(t *testing.T) {
	ctx := context.Background()
	off := NewReader(&clickhousetest.Driver{}, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	assert.Equal(t, ctx, off.skipUnusedShardsContext(ctx))
	assert.False(t, SkipUnusedShardsRequested(ctx))
	assert.False(t, SkipUnusedShardsRequested(off.skipUnusedShardsContext(ctx)))

	cfg := testReaderConfig
	cfg.OptimizeSkipUnusedShards = true
	on := NewReader(&clickhousetest.Driver{}, NestedLayout{}, cfg, telemetry.NoopSettings())
	onCtx := on.skipUnusedShardsContext(ctx)
	assert.NotEqual(t, ctx, onCtx)
	assert.True(t, SkipUnusedShardsRequested(onCtx))
}

// TestSkipUnusedShardsEnabled_ReadsTraces runs the statements that look traces up by ID
// with skipping unused shards on, and checks that they still return the stored spans and the
// found trace IDs with their bounds.
func TestSkipUnusedShardsEnabled_ReadsTraces(t *testing.T) {
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			nestedSelectSpans: {
				Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   singleSpan,
					ScanFn: scanSpanRowFn(),
				},
			},
		},
	}
	addTraceSearchResponses(conn)
	cfg := testReaderConfig
	cfg.OptimizeSkipUnusedShards = true
	reader := NewReader(conn, NestedLayout{}, cfg, telemetry.NoopSettings())

	traces, err := jiter.FlattenWithErrors(reader.GetTraces(context.Background(), tracestore.GetTraceParams{TraceID: traceID}))
	require.NoError(t, err)
	requireTracesEqual(t, singleSpan, traces)

	ids, err := flattenPageChunks(reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	}))
	require.NoError(t, err)
	require.Len(t, ids, 1)
}
