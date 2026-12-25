// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package sql

import (
	"math"
	"time"
)

// MinUnixNanoTime and MaxUnixNanoTime are the earliest and the latest instant that a signed
// 64-bit count of Unix nanoseconds holds. A DateTime64(9) column stores such a count, and a
// statement passes a timestamp to fromUnixTimestamp64Nano(?) as one.
var (
	MinUnixNanoTime = time.Unix(0, math.MinInt64)
	MaxUnixNanoTime = time.Unix(0, math.MaxInt64)
)

// TimeBoundUnixNano returns the value that a statement binds to fromUnixTimestamp64Nano(?) for
// an inequality bound on a DateTime64(9) column. The statement takes a number because
// clickhouse-go renders a time.Time argument at seconds precision. A bound before
// MinUnixNanoTime or after MaxUnixNanoTime is replaced with that limit, because the result of
// the UnixNano method is undefined for it. The limit selects the same rows as the bound, except
// that a row stored at exactly the limit instant can be selected by one and not by the other.
func TimeBoundUnixNano(bound time.Time) int64 {
	switch {
	case bound.Before(MinUnixNanoTime):
		return math.MinInt64
	case bound.After(MaxUnixNanoTime):
		return math.MaxInt64
	default:
		return bound.UnixNano()
	}
}
