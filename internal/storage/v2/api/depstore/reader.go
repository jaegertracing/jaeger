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
// StartTime and EndTime are the half-open time range [StartTime, EndTime). A Reader assigns
// each call between two services to a range by one timestamp, of the call or of the stored
// record that holds it, so that adjacent ranges count every call once (RFC 0027 §3.5).
type QueryParameters struct {
	StartTime time.Time
	EndTime   time.Time
}

// Reader can load service dependencies from storage.
type Reader interface {
	GetDependencies(ctx context.Context, query QueryParameters) ([]model.DependencyLink, error)
}
