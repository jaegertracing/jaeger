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
// StartTime is inclusive and EndTime is exclusive. A Reader must count each call between
// two services in one such range only, so that the counts of adjacent ranges add up.
// RFC 0027 §3.5 says which timestamp of a call decides its range, and §3.6 says how a
// Reader with a coarser unit of time rounds the bounds, which lets two adjacent ranges
// with unaligned bounds share a record.
type QueryParameters struct {
	StartTime time.Time
	EndTime   time.Time
}

// Reader can load service dependencies from storage.
type Reader interface {
	GetDependencies(ctx context.Context, query QueryParameters) ([]model.DependencyLink, error)
}
