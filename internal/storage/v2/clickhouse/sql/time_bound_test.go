// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package sql

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestTimeBoundUnixNano(t *testing.T) {
	earliest := time.Date(1677, 9, 21, 0, 12, 43, 145224192, time.UTC)
	latest := time.Date(2262, 4, 11, 23, 47, 16, 854775807, time.UTC)
	tests := []struct {
		name     string
		bound    time.Time
		unixNano int64
	}{
		{
			name:     "inside the range",
			bound:    time.Date(2025, 1, 1, 12, 0, 10, 400000000, time.UTC),
			unixNano: 1735732810400000000,
		},
		{
			name:     "at the lower limit",
			bound:    earliest,
			unixNano: math.MinInt64,
		},
		{
			name:     "at the upper limit",
			bound:    latest,
			unixNano: math.MaxInt64,
		},
		{
			name:     "one nanosecond below the range",
			bound:    earliest.Add(-time.Nanosecond),
			unixNano: math.MinInt64,
		},
		{
			name:     "one nanosecond above the range",
			bound:    latest.Add(time.Nanosecond),
			unixNano: math.MaxInt64,
		},
		{
			name:     "far above the range",
			bound:    time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
			unixNano: math.MaxInt64,
		},
		{
			name:     "zero time",
			bound:    time.Time{},
			unixNano: math.MinInt64,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.unixNano, TimeBoundUnixNano(tt.bound))
		})
	}
}
