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
// StartTime is inclusive and EndTime is exclusive. RFC 0027 §3.5 and §3.6 say how a Reader
// assigns a call to a range.
type QueryParameters struct {
	StartTime time.Time
	EndTime   time.Time
}

// Reader can load service dependencies from storage.
type Reader interface {
	GetDependencies(ctx context.Context, query QueryParameters) ([]model.DependencyLink, error)
}
