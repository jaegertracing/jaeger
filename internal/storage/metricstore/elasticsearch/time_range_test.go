// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
)

func TestCalculateTimeRange(t *testing.T) {
	endTime := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	lookback := time.Hour
	startTime := endTime.Add(-lookback)

	tr, err := calculateTimeRange(&metricstore.BaseQueryParameters{
		EndTime:  &endTime,
		Lookback: &lookback,
	})
	require.NoError(t, err)
	assert.Equal(t, startTime.UnixMilli(), tr.startTimeMillis)
	assert.Equal(t, endTime.UnixMilli(), tr.endTimeMillis)
	assert.Equal(t, startTime.UnixMilli(), tr.extendedStartTimeMillis)
}

func TestCalculateTimeRangeRoundsFractionalUpperBoundUp(t *testing.T) {
	endTime := time.Date(2026, 1, 15, 12, 0, 0, 500_000, time.UTC)
	lookback := time.Hour

	tr, err := calculateTimeRange(&metricstore.BaseQueryParameters{
		EndTime:  &endTime,
		Lookback: &lookback,
	})
	require.NoError(t, err)
	assert.Equal(t, endTime.Truncate(time.Millisecond).UnixMilli()+1, tr.endTimeMillis)
	assert.Equal(t, endTime.Add(-lookback).UnixMilli(), tr.startTimeMillis)
}

func TestCalculateRateTimeRange(t *testing.T) {
	endTime := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	lookback := time.Hour
	startTime := endTime.Add(-lookback)
	step := time.Minute

	for _, ratePer := range []time.Duration{5 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour} {
		t.Run(ratePer.String(), func(t *testing.T) {
			tr, err := calculateRateTimeRange(&metricstore.BaseQueryParameters{
				EndTime:  &endTime,
				Lookback: &lookback,
				Step:     &step,
				RatePer:  &ratePer,
			})
			require.NoError(t, err)
			assert.Equal(t, startTime.UnixMilli(), tr.startTimeMillis)
			assert.Equal(t, endTime.UnixMilli(), tr.endTimeMillis)
			assert.Equal(t, startTime.Add(-ratePer).UnixMilli(), tr.extendedStartTimeMillis,
				"extendedStartTimeMillis should equal startTime - RatePer")
		})
	}
}

func TestCalculateRateTimeRangeLooksBackWholeSteps(t *testing.T) {
	endTime := time.Date(2026, 1, 15, 12, 0, 45, 0, time.UTC)
	lookback := time.Hour
	step := time.Minute
	ratePer := 90 * time.Second

	tr, err := calculateRateTimeRange(&metricstore.BaseQueryParameters{
		EndTime:  &endTime,
		Lookback: &lookback,
		Step:     &step,
		RatePer:  &ratePer,
	})
	require.NoError(t, err)
	// A rate over 90s with a 60s step spans two steps.
	assert.Equal(t, endTime.Add(-lookback-2*step).UnixMilli(), tr.extendedStartTimeMillis)
}

func TestCalculateRateTimeRangeRequiresStep(t *testing.T) {
	endTime := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	lookback := time.Hour
	ratePer := time.Minute

	_, err := calculateRateTimeRange(&metricstore.BaseQueryParameters{
		EndTime:  &endTime,
		Lookback: &lookback,
		RatePer:  &ratePer,
	})
	require.ErrorContains(t, err, "Step is required")
}
