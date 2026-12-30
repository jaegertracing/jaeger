// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// TraceChunk holds spans of one trace. The chunks of one trace are consecutive in a result.
type TraceChunk struct {
	// TraceID is set even when Spans is empty.
	TraceID pcommon.TraceID
	Spans   ptrace.Traces
	// Truncated is set only on the last chunk of a trace, when a limit on spans per trace
	// caused spans of that trace to be left out.
	Truncated bool
}
