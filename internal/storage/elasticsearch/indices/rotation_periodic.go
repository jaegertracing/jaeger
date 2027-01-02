// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package indices

import (
	"time"

	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
)

// PeriodicRotation writes to time-based indices (e.g., "jaeger-span-2024-06-18" daily
// or "jaeger-span-2024-06" monthly) and reads by computing which indices fall
// within a time range, one index per period.
type PeriodicRotation struct {
	indexPrefix string
	dateLayout  string
	period      config.RolloverPeriod
}

var _ Rotation = (*PeriodicRotation)(nil)

// NewPeriodicRotation creates a PeriodicRotation whose indices each cover one period.
func NewPeriodicRotation(indexPrefix, dateLayout string, period config.RolloverPeriod) *PeriodicRotation {
	return &PeriodicRotation{
		indexPrefix: indexPrefix,
		dateLayout:  dateLayout,
		period:      period,
	}
}

func (s *PeriodicRotation) WriteTarget(spanTime time.Time) string {
	return IndexWithDate(s.indexPrefix, s.dateLayout, spanTime)
}

func (s *PeriodicRotation) ReadTargets(startTime, endTime time.Time) []string {
	return periodIndices(s.indexPrefix, s.dateLayout, startTime, endTime, s.period)
}

func (*PeriodicRotation) WriteOpType() es.WriteOpType     { return es.WriteOpIndex }
func (*PeriodicRotation) RequiresDocumentTimestamp() bool { return false }
