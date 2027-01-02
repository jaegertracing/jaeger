// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRolloverPeriod(t *testing.T) {
	for in, want := range map[string]RolloverPeriod{
		"":      RolloverPeriodDay,
		"hour":  RolloverPeriodHour,
		"day":   RolloverPeriodDay,
		"month": RolloverPeriodMonth,
		"year":  RolloverPeriodYear,
	} {
		got, err := ParseRolloverPeriod(in)
		require.NoError(t, err)
		assert.Equal(t, want, got, in)
	}
	_, err := ParseRolloverPeriod("week")
	require.ErrorContains(t, err, `got "week"`)
}

func TestRolloverPeriodStartAndAdd(t *testing.T) {
	ts := time.Date(2024, time.March, 31, 15, 42, 7, 0, time.FixedZone("UTC+2", 2*60*60))
	tests := []struct {
		period RolloverPeriod
		start  time.Time
		prev   time.Time
		next   time.Time
	}{
		{
			period: RolloverPeriodHour,
			start:  time.Date(2024, time.March, 31, 13, 0, 0, 0, time.UTC),
			prev:   time.Date(2024, time.March, 31, 12, 0, 0, 0, time.UTC),
			next:   time.Date(2024, time.March, 31, 14, 0, 0, 0, time.UTC),
		},
		{
			period: RolloverPeriodDay,
			start:  time.Date(2024, time.March, 31, 0, 0, 0, 0, time.UTC),
			prev:   time.Date(2024, time.March, 30, 0, 0, 0, 0, time.UTC),
			next:   time.Date(2024, time.April, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			// Stepping from March 31 by a month must not land on March 2 or 3.
			period: RolloverPeriodMonth,
			start:  time.Date(2024, time.March, 1, 0, 0, 0, 0, time.UTC),
			prev:   time.Date(2024, time.February, 1, 0, 0, 0, 0, time.UTC),
			next:   time.Date(2024, time.April, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			period: RolloverPeriodYear,
			start:  time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC),
			prev:   time.Date(2023, time.January, 1, 0, 0, 0, 0, time.UTC),
			next:   time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, tt := range tests {
		t.Run(string(tt.period), func(t *testing.T) {
			start := tt.period.Start(ts)
			assert.Equal(t, tt.start, start)
			assert.Equal(t, tt.prev, tt.period.Add(start, -1))
			assert.Equal(t, tt.next, tt.period.Add(start, 1))
		})
	}
}

func TestLayoutRolloverPeriod(t *testing.T) {
	for layout, want := range map[string]RolloverPeriod{
		"2006-01-02-15":   RolloverPeriodHour,
		"2006-01-02":      RolloverPeriodDay,
		"2006.01.02":      RolloverPeriodDay,
		"2006-01":         RolloverPeriodMonth,
		"2006":            RolloverPeriodYear,
		"2006-01-02-03PM": RolloverPeriodHour,
	} {
		got, err := LayoutRolloverPeriod(layout)
		require.NoError(t, err)
		assert.Equal(t, want, got, layout)
	}
	_, err := LayoutRolloverPeriod("2006-01-02-15-04")
	require.ErrorContains(t, err, "changes more often than every hour")

	// Layouts whose index names cannot be read back to their period: the cleaner
	// would compute a wrong period end and delete indices that are still current.
	for layout, period := range map[string]string{
		"01":            "month",
		"Jan":           "month",
		"01-02":         "day",
		"2006-01-02-03": "hour",
	} {
		_, err := LayoutRolloverPeriod(layout)
		require.ErrorContains(t, err, "does not identify the "+period, layout)
	}
}
