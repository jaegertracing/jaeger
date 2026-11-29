// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDateLayout(t *testing.T) {
	tests := []struct {
		layout string
		suffix string
		end    time.Time
	}{
		{"2006", "2024", time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)},
		{"2006-01", "2024-02", time.Date(2024, time.March, 1, 0, 0, 0, 0, time.UTC)},
		{"2006.01", "2024.12", time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)},
		{"20060102", "20240229", time.Date(2024, time.March, 1, 0, 0, 0, 0, time.UTC)},
		{"2006-01-02", "2024-02-29", time.Date(2024, time.March, 1, 0, 0, 0, 0, time.UTC)},
		{"2006@01@02", "2024@12@31", time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)},
		{"2006-01-02-15", "2024-12-31-23", time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)},
	}
	for _, test := range tests {
		t.Run(test.layout, func(t *testing.T) {
			d, err := ParseDateLayout(test.layout)
			require.NoError(t, err)
			end, ok := d.periodEnd(test.suffix)
			require.True(t, ok)
			assert.Equal(t, test.end, end)
		})
	}
}

func TestParseDateLayoutRejectsUnsupportedLayouts(t *testing.T) {
	for _, layout := range []string{
		"",              // no year
		"01-02",         // no year
		"2006-02",       // day without month
		"2006-01-15",    // hour without day
		"06-01",         // two-digit year
		"2006-Jan",      // month name
		"2006-1",        // unpadded month
		"2006-01-_2",    // space-padded day
		"2006-01-02-04", // minutes
		"2006-01-01",    // month twice
		"2006w01",       // letter separator
		"2006é01",       // non-ASCII separator
		"200601",        // same shape as rollover numbers
		"012006",        // same shape as rollover numbers
	} {
		t.Run(layout, func(t *testing.T) {
			_, err := ParseDateLayout(layout)
			require.Error(t, err)
		})
	}
}

func TestDateLayoutPeriodEndRejectsInvalidDates(t *testing.T) {
	d, err := ParseDateLayout("2006-01")
	require.NoError(t, err)
	for _, suffix := range []string{"2024-13", "2024-00", "2024-1", "abcd-01"} {
		_, ok := d.periodEnd(suffix)
		assert.False(t, ok, suffix)
	}
}
