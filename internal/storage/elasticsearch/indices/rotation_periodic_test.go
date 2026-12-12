// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package indices

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
)

func TestPeriodicRotation_WriteTarget(t *testing.T) {
	r := NewPeriodicRotation(config.SpanIndexName, "2006-01-02", config.RolloverPeriodDay)
	date := time.Date(1995, time.April, 21, 22, 8, 41, 0, time.UTC)
	assert.Equal(t, "jaeger-span-1995-04-21", r.WriteTarget(date))
}

func TestPeriodicRotation_WriteTarget_Hourly(t *testing.T) {
	r := NewPeriodicRotation(config.SpanIndexName, "2006-01-02-15", config.RolloverPeriodHour)
	date := time.Date(2019, time.October, 10, 5, 0, 0, 0, time.UTC)
	assert.Equal(t, "jaeger-span-2019-10-10-05", r.WriteTarget(date))
}

func TestPeriodicRotation_ReadTargets(t *testing.T) {
	r := NewPeriodicRotation(config.SpanIndexName, "2006-01-02", config.RolloverPeriodDay)
	today := time.Date(1995, time.April, 21, 4, 12, 19, 95, time.UTC)
	yesterday := today.AddDate(0, 0, -1)

	tests := []struct {
		name     string
		start    time.Time
		end      time.Time
		expected []string
	}{
		{
			name:     "same day",
			start:    today.Add(-time.Millisecond),
			end:      today,
			expected: []string{"jaeger-span-1995-04-21"},
		},
		{
			name:  "spans two days",
			start: today.Add(-13 * time.Hour),
			end:   today,
			expected: []string{
				"jaeger-span-1995-04-21",
				"jaeger-span-1995-04-20",
			},
		},
		{
			name:  "spans three days",
			start: yesterday.Add(-24 * time.Hour),
			end:   today,
			expected: []string{
				"jaeger-span-1995-04-21",
				"jaeger-span-1995-04-20",
				"jaeger-span-1995-04-19",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, r.ReadTargets(tt.start, tt.end))
		})
	}
}

func TestPeriodicRotation_WriteOpType(t *testing.T) {
	r := NewPeriodicRotation(config.SpanIndexName, "2006-01-02", config.RolloverPeriodDay)
	assert.Equal(t, es.WriteOpIndex, r.WriteOpType())
}

func TestPeriodicRotation_ReadTargetsByPeriod(t *testing.T) {
	end := time.Date(2024, time.February, 10, 8, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		layout   string
		period   config.RolloverPeriod
		start    time.Time
		expected []string
	}{
		{
			name:     "daily",
			layout:   "2006-01-02",
			period:   config.RolloverPeriodDay,
			start:    end.Add(-49 * time.Hour),
			expected: []string{"jaeger-span-2024-02-10", "jaeger-span-2024-02-09", "jaeger-span-2024-02-08"},
		},
		{
			name:     "hourly",
			layout:   "2006-01-02-15",
			period:   config.RolloverPeriodHour,
			start:    end.Add(-90 * time.Minute),
			expected: []string{"jaeger-span-2024-02-10-08", "jaeger-span-2024-02-10-07", "jaeger-span-2024-02-10-06"},
		},
		{
			name:     "monthly over a year boundary reads one index per month",
			layout:   "2006-01",
			period:   config.RolloverPeriodMonth,
			start:    time.Date(2023, time.November, 30, 23, 0, 0, 0, time.UTC),
			expected: []string{"jaeger-span-2024-02", "jaeger-span-2024-01", "jaeger-span-2023-12", "jaeger-span-2023-11"},
		},
		{
			name:     "monthly within one month",
			layout:   "2006-01",
			period:   config.RolloverPeriodMonth,
			start:    end.Add(-72 * time.Hour),
			expected: []string{"jaeger-span-2024-02"},
		},
		{
			name:     "yearly",
			layout:   "2006",
			period:   config.RolloverPeriodYear,
			start:    time.Date(2022, time.July, 1, 0, 0, 0, 0, time.UTC),
			expected: []string{"jaeger-span-2024", "jaeger-span-2023", "jaeger-span-2022"},
		},
		{
			name:     "end before start",
			layout:   "2006-01",
			period:   config.RolloverPeriodMonth,
			start:    end.AddDate(0, 2, 0),
			expected: []string{"jaeger-span-2024-04"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewPeriodicRotation(config.SpanIndexName, tt.layout, tt.period)
			assert.Equal(t, tt.expected, r.ReadTargets(tt.start, end))
		})
	}
}
