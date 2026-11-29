// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"time"
)

func CalculateDeletionCutoff(currTime time.Time, numOfDays int, relativeIndexEnabled bool) time.Time {
	year, month, day := currTime.Date()
	// tomorrow midnight
	cutoffTime := time.Date(year, month, day, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
	if relativeIndexEnabled {
		cutoffTime = currTime
	}
	return cutoffTime.Add(-time.Hour * 24 * time.Duration(numOfDays))
}

// CalculatePeriodEndCutoff is CalculateDeletionCutoff for indices judged by the
// end of the period in their name. The cutoff is never later than currTime, so
// with zero days the index of the current period is not deleted on its last
// day, while it can still be written to.
func CalculatePeriodEndCutoff(currTime time.Time, numOfDays int, relativeIndexEnabled bool) time.Time {
	cutoff := CalculateDeletionCutoff(currTime, numOfDays, relativeIndexEnabled)
	if cutoff.After(currTime) {
		return currTime
	}
	return cutoff
}
