// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"time"
)

// RolloverPeriod is the span of time covered by one periodic index.
type RolloverPeriod string

const (
	RolloverPeriodHour  RolloverPeriod = "hour"
	RolloverPeriodDay   RolloverPeriod = "day"
	RolloverPeriodMonth RolloverPeriod = "month"
	RolloverPeriodYear  RolloverPeriod = "year"
)

// ParseRolloverPeriod parses a rollover_frequency value. An empty value means "day".
func ParseRolloverPeriod(frequency string) (RolloverPeriod, error) {
	switch p := RolloverPeriod(frequency); p {
	case "":
		return RolloverPeriodDay, nil
	case RolloverPeriodHour, RolloverPeriodDay, RolloverPeriodMonth, RolloverPeriodYear:
		return p, nil
	default:
		return "", fmt.Errorf(`rollover_frequency must be "hour", "day", "month" or "year", got %q`, frequency)
	}
}

// Start returns the start of the period that contains t, in UTC.
func (p RolloverPeriod) Start(t time.Time) time.Time {
	t = t.UTC()
	switch p {
	case RolloverPeriodHour:
		return t.Truncate(time.Hour)
	case RolloverPeriodMonth:
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	case RolloverPeriodYear:
		return time.Date(t.Year(), time.January, 1, 0, 0, 0, 0, time.UTC)
	default:
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	}
}

// Add returns start moved by n periods. start must be the start of a period,
// so that moving by months does not overflow into the following month.
func (p RolloverPeriod) Add(start time.Time, n int) time.Time {
	switch p {
	case RolloverPeriodHour:
		return start.Add(time.Duration(n) * time.Hour)
	case RolloverPeriodMonth:
		return start.AddDate(0, n, 0)
	case RolloverPeriodYear:
		return start.AddDate(n, 0, 0)
	default:
		return start.AddDate(0, 0, n)
	}
}

// LayoutChangesWithin reports whether the date layout formats two moments of
// the same period differently, i.e. whether it creates more than one index per period.
func (p RolloverPeriod) LayoutChangesWithin(layout string) bool {
	start := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	end := p.Add(start, 1).Add(-time.Nanosecond)
	return start.Format(layout) != end.Format(layout)
}

// LayoutRolloverPeriod returns the longest period over which the date layout
// stays the same, which is the period of the indices it names.
func LayoutRolloverPeriod(layout string) (RolloverPeriod, error) {
	for _, p := range []RolloverPeriod{RolloverPeriodYear, RolloverPeriodMonth, RolloverPeriodDay, RolloverPeriodHour} {
		if !p.LayoutChangesWithin(layout) {
			return p, nil
		}
	}
	return "", fmt.Errorf("date layout %q changes more often than every hour", layout)
}
