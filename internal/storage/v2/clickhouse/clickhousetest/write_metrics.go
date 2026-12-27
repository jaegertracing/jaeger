// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhousetest

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jaegertracing/jaeger/internal/metricstest"
)

// AssertOneBatchReported asserts that the write metrics in metricsFactory with the given
// tags report one batch: one attempt, with one insert and a latency-ok duration or, when
// batchFailed is true, with one error and a latency-err duration.
func AssertOneBatchReported(t *testing.T, metricsFactory *metricstest.Factory, tags map[string]string, batchFailed bool) {
	t.Helper()
	inserts, errors := 1, 0
	recordedTimer, idleTimer := "latency-ok", "latency-err"
	if batchFailed {
		inserts, errors = 0, 1
		recordedTimer, idleTimer = idleTimer, recordedTimer
	}
	metricsFactory.AssertCounterMetrics(t,
		metricstest.ExpectedMetric{
			Name:  "attempts",
			Tags:  tags,
			Value: 1,
		},
		metricstest.ExpectedMetric{
			Name:  "inserts",
			Tags:  tags,
			Value: inserts,
		},
		metricstest.ExpectedMetric{
			Name:  "errors",
			Tags:  tags,
			Value: errors,
		},
	)
	// The snapshot holds the percentiles of a timer only after the timer recorded a duration.
	_, gauges := metricsFactory.Snapshot()
	assert.Contains(t, gauges, metricstest.GetKey(recordedTimer, tags, "|", "=")+".P50")
	assert.NotContains(t, gauges, metricstest.GetKey(idleTimer, tags, "|", "=")+".P50")
}
