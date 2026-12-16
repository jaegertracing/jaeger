// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"math"
	"time"
)

// MaxNumOfDays is the largest NUM_OF_DAYS whose length fits in a time.Duration.
// A larger value overflows and moves the deletion cutoff into the future.
const MaxNumOfDays = int(math.MaxInt64 / (24 * time.Hour))

// CalculateDeletionCutoff returns the time numOfDays before currTime. numOfDays
// must not exceed MaxNumOfDays.
func CalculateDeletionCutoff(currTime time.Time, numOfDays int) time.Time {
	return currTime.Add(-time.Hour * 24 * time.Duration(numOfDays))
}
