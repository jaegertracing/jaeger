// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package lookback

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// validUnits are the only values getTimeReference accepts for the --unit flag.
var validUnits = []string{"seconds", "minutes", "hours", "days", "weeks", "months", "years"}

// maxDurationUnitCount is the largest unit-count whose length fits in a time.Duration.
// A larger value overflows and places the lookback cutoff in the future.
func maxDurationUnitCount(units string) (int, bool) {
	var step time.Duration
	switch units {
	case "seconds":
		step = time.Second
	case "minutes":
		step = time.Minute
	case "hours":
		step = time.Hour
	case "days":
		step = 24 * time.Hour
	case "weeks":
		step = 7 * 24 * time.Hour
	default:
		return 0, false
	}
	return int(math.MaxInt64 / int64(step)), true
}

func getTimeReference(currentTime time.Time, units string, unitCount int) (time.Time, error) {
	if max, ok := maxDurationUnitCount(units); ok && unitCount > max {
		return time.Time{}, fmt.Errorf("unit-count %d for unit %q overflows time.Duration (max %d)", unitCount, units, max)
	}
	switch units {
	case "seconds":
		return currentTime.Truncate(time.Second).Add(-time.Duration(unitCount) * time.Second), nil
	case "minutes":
		return currentTime.Truncate(time.Minute).Add(-time.Duration(unitCount) * time.Minute), nil
	case "hours":
		return currentTime.Truncate(time.Hour).Add(-time.Duration(unitCount) * time.Hour), nil
	case "days":
		year, month, day := currentTime.Date()
		tomorrowMidnight := time.Date(year, month, day, 0, 0, 0, 0, currentTime.Location()).AddDate(0, 0, 1)
		return tomorrowMidnight.Add(-time.Hour * 24 * time.Duration(unitCount)), nil
	case "weeks":
		year, month, day := currentTime.Date()
		tomorrowMidnight := time.Date(year, month, day, 0, 0, 0, 0, currentTime.Location()).AddDate(0, 0, 1)
		return tomorrowMidnight.Add(-time.Hour * 24 * time.Duration(7*unitCount)), nil
	case "months":
		year, month, day := currentTime.Date()
		return time.Date(year, month, day, 0, 0, 0, 0, currentTime.Location()).AddDate(0, -1*unitCount, 0), nil
	case "years":
		year, month, day := currentTime.Date()
		return time.Date(year, month, day, 0, 0, 0, 0, currentTime.Location()).AddDate(-1*unitCount, 0, 0), nil
	default:
		return time.Time{}, fmt.Errorf("unknown unit %q, expected one of: %s", units, strings.Join(validUnits, ", "))
	}
}
