// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"github.com/jaegertracing/jaeger/internal/metrics"
)

// statementMetrics holds what the reader reports about one statement, with the label
// statement.
type statementMetrics struct {
	// ReadRows and ReadBytes are what ClickHouse read to answer the statement. The driver
	// delivers them over the native protocol only, so they are not recorded over HTTP. The
	// buckets are the powers of ten up to 10^12, because a statement reads between one row
	// of a lookup table and every byte of the spans table.
	ReadRows  metrics.Histogram `metric:"read_rows" buckets:"1,1e1,1e2,1e3,1e4,1e5,1e6,1e7,1e8,1e9,1e10,1e11,1e12"`
	ReadBytes metrics.Histogram `metric:"read_bytes" buckets:"1,1e1,1e2,1e3,1e4,1e5,1e6,1e7,1e8,1e9,1e10,1e11,1e12"`
}

// readerMetrics holds the metrics of the reader that the shared decorator does not report.
type readerMetrics struct {
	// byStatementName holds the metrics of each statement by its name.
	byStatementName map[string]*statementMetrics
}

func newReaderMetrics(metricsFactory metrics.Factory) *readerMetrics {
	byStatementName := make(map[string]*statementMetrics, len(statements))
	for _, statement := range statements {
		histograms := &statementMetrics{}
		metrics.MustInit(histograms, metricsFactory.Namespace(metrics.NSOptions{
			Tags: map[string]string{"statement": statement.name},
		}), nil)
		byStatementName[statement.name] = histograms
	}
	return &readerMetrics{byStatementName: byStatementName}
}
