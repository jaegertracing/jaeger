// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhousetest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore/spanstoremetrics"
)

func TestAssertOneBatchReported(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		batchFailed bool
	}{
		{
			name: "inserted batch",
		},
		{
			name:        "failed batch",
			err:         assert.AnError,
			batchFailed: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tags := map[string]string{"table": "spans"}
			metricsFactory := metricstest.NewFactory(0)
			defer metricsFactory.Stop()
			writeMetrics := spanstoremetrics.NewWriter(metricsFactory.Namespace(metrics.NSOptions{Tags: tags}), "")

			writeMetrics.Emit(test.err, time.Millisecond)

			AssertOneBatchReported(t, metricsFactory, tags, test.batchFailed)
		})
	}
}
