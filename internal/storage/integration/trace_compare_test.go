// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"testing"

	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/pdatatest/ptracetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

func TestDedupeSpans(t *testing.T) {
	trace := ptrace.NewTraces()
	spans := trace.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	spans.AppendEmpty().SetSpanID([8]byte{1})
	spans.AppendEmpty().SetSpanID([8]byte{1})
	spans.AppendEmpty().SetSpanID([8]byte{2})
	dedupeSpans(trace)
	assert.Equal(t, 2, trace.SpanCount())
}

func TestMakeTraceReadyForComparison_PreservesSchemaURLs(t *testing.T) {
	buildTrace := func(resURL, scopeURL string) ptrace.Traces {
		td := ptrace.NewTraces()
		rs := td.ResourceSpans().AppendEmpty()
		rs.SetSchemaUrl(resURL)
		ss := rs.ScopeSpans().AppendEmpty()
		ss.SetSchemaUrl(scopeURL)
		ss.Spans().AppendEmpty().SetSpanID([8]byte{1})
		return td
	}

	expected := buildTrace("https://opentelemetry.io/schemas/1.24.0", "https://opentelemetry.io/schemas/1.21.0")
	actual := buildTrace("https://opentelemetry.io/schemas/1.24.0", "https://opentelemetry.io/schemas/1.21.0")
	makeTraceReadyForComparison(expected)
	makeTraceReadyForComparison(actual)
	require.NoError(t, ptracetest.CompareTraces(expected, actual))
	assert.Equal(t, "https://opentelemetry.io/schemas/1.24.0", expected.ResourceSpans().At(0).SchemaUrl())
	assert.Equal(t, "https://opentelemetry.io/schemas/1.21.0", expected.ResourceSpans().At(0).ScopeSpans().At(0).SchemaUrl())

	different := buildTrace("https://opentelemetry.io/schemas/1.25.0", "https://opentelemetry.io/schemas/1.21.0")
	makeTraceReadyForComparison(different)
	require.Error(t, ptracetest.CompareTraces(expected, different))
}
