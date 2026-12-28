// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

func TestBuiltinFieldValue_TimestampUnixNanoRange(t *testing.T) {
	earliestTimestamp := time.Date(1677, 9, 21, 0, 12, 43, 145224192, time.UTC)
	latestTimestamp := time.Date(2262, 4, 11, 23, 47, 16, 854775807, time.UTC)
	representableTimestamps := []struct {
		instant  time.Time
		unixNano int64
	}{
		{
			instant:  earliestTimestamp,
			unixNano: math.MinInt64,
		},
		{
			instant:  latestTimestamp,
			unixNano: math.MaxInt64,
		},
	}
	for _, tt := range representableTimestamps {
		value, err := builtinFieldValue(expression.FieldTypeTimestamp, &expression.TimestampValue{Value: tt.instant})
		require.NoError(t, err)
		assert.Equal(t, tt.unixNano, value)
	}
	outOfRangeTimestamps := []time.Time{
		earliestTimestamp.Add(-time.Nanosecond),
		latestTimestamp.Add(time.Nanosecond),
		time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC),
		{},
	}
	for _, instant := range outOfRangeTimestamps {
		_, err := builtinFieldValue(expression.FieldTypeTimestamp, &expression.TimestampValue{Value: instant})
		require.ErrorIs(t, err, tracestore.ErrFilterUnsupported)
		require.ErrorContains(t, err, "outside the range")
	}
}

func TestBuiltinFieldValue_WrongConstantTypeForTimestamp(t *testing.T) {
	_, err := builtinFieldValue(expression.FieldTypeTimestamp, str("2026-01-01T00:00:00Z"))
	require.ErrorIs(t, err, tracestore.ErrFilterUnsupported)
}

func TestBuiltinFieldValue_UnsupportedFieldType(t *testing.T) {
	_, err := builtinFieldValue("no-such-type", str("2026-01-01T00:00:00Z"))
	require.ErrorIs(t, err, tracestore.ErrFilterUnsupported)
}

func TestBuiltinFieldValue_WrongConstantTypeForKindStatusAndDuration(t *testing.T) {
	tests := []struct {
		name      string
		fieldType expression.FieldType
	}{
		{"kind", expression.FieldTypeSpanKind},
		{"status", expression.FieldTypeSpanStatus},
		{"duration", expression.FieldTypeDuration},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := builtinFieldValue(tt.fieldType, &expression.IntValue{Value: 1})
			require.ErrorIs(t, err, tracestore.ErrFilterUnsupported)
		})
	}
}

// TestSpanStatusColumnValue_UnrecognizedWord pins that an out-of-set span.status word is
// refused rather than silently read as "unset": the query boundary already restricts span.status
// to its closed word set (RFC 0005 §5.4), so a word this reader does not recognize means a
// remote-storage client skipped that check.
func TestSpanStatusColumnValue_UnrecognizedWord(t *testing.T) {
	_, err := spanStatusColumnValue("bogus")
	require.ErrorIs(t, err, tracestore.ErrFilterInvalid)
}
