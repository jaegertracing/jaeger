// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package indices

import (
	"time"

	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
)

// PeriodicRotation writes to time-based indices (e.g., "jaeger-span-2024-06-18" daily
// or "jaeger-span-2024-06-18-15" hourly) and reads by computing which indices fall
// within a time range.
type PeriodicRotation struct {
	indexPrefix       string
	dateLayout        string
	rolloverFrequency time.Duration
	// period, when set, replaces rolloverFrequency: reads step by calendar
	// periods, which also covers months and years.
	period config.RolloverPeriod
}

var _ Rotation = (*PeriodicRotation)(nil)

// NewPeriodicRotation creates a PeriodicRotation.
// rolloverFrequency is the index rotation period (e.g., 24*time.Hour for daily, 1*time.Hour for hourly).
func NewPeriodicRotation(indexPrefix, dateLayout string, rolloverFrequency time.Duration) *PeriodicRotation {
	return &PeriodicRotation{
		indexPrefix:       indexPrefix,
		dateLayout:        dateLayout,
		rolloverFrequency: -rolloverFrequency,
	}
}

// NewPeriodicRotationForPeriod creates a PeriodicRotation whose indices each cover one period.
func NewPeriodicRotationForPeriod(indexPrefix, dateLayout string, period config.RolloverPeriod) *PeriodicRotation {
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
	if s.period != "" {
		return periodIndices(s.indexPrefix, s.dateLayout, startTime, endTime, s.period)
	}
	return timeRangeIndices(s.indexPrefix, s.dateLayout, startTime, endTime, s.rolloverFrequency)
}

func (*PeriodicRotation) WriteOpType() es.WriteOpType     { return es.WriteOpIndex }
func (*PeriodicRotation) RequiresDocumentTimestamp() bool { return false }
