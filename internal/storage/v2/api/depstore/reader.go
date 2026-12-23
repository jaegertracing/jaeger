// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package depstore

import (
	"context"
	"time"

	"github.com/jaegertracing/jaeger-idl/model/v1"
)

// QueryParameters contains the parameters that can be used to query dependencies.
//
// A Reader must treat StartTime and EndTime as the half-open time range [StartTime, EndTime).
// A Reader that returns stored records must count a record in the range that holds its
// timestamp. A Reader that computes the graph from spans must count a call in the range that
// holds the start timestamp of the entry span of the callee, or of the span of the caller
// when the callee reported no span (RFC 0027 §3.5).
type QueryParameters struct {
	StartTime time.Time
	EndTime   time.Time
}

// Reader can load service dependencies from storage.
type Reader interface {
	GetDependencies(ctx context.Context, query QueryParameters) ([]model.DependencyLink, error)
}
