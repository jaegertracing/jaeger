// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// testSearchTimeRange checks which spans a search selects when they start exactly on a bound of
// its time range, which is half-open (RFC 0027 §3.2). A backend that selects other spans declares
// that outcome in Capabilities, and the test asserts the declared outcome, so that the change
// which makes the backend follow the rule fails until it removes the declaration. A deployment
// without repeatable reads is checked only for the spans that the outcome selects.
func (s *StorageIntegration) testSearchTimeRange(t *testing.T) {
	s.skipIfNeeded(t)
	// The limit is larger than the dataset, so that it never decides what a search returns.
	const limit = 10
	t.Run("TraceIDs", func(t *testing.T) {
		s.skipIfNeeded(t)
		s.assertSearchTimeRange(t, s.findTraceIDs, tracestore.TraceQueryParams{
			SearchDepth: limit,
		})
	})
	t.Run("TraceSummaries", func(t *testing.T) {
		s.skipIfNeeded(t)
		s.assertSearchTimeRange(t, s.findSummaryTraceIDs, tracestore.TraceQueryParams{
			SearchDepth: limit,
		})
	})
	t.Run("Spans", func(t *testing.T) {
		s.skipIfNeeded(t)
		s.assertSearchTimeRange(t, s.findSpanTraceIDs, tracestore.TraceQueryParams{
			Pagination: &tracestore.Pagination{PageSize: limit},
		})
	})
}

func (s *StorageIntegration) assertSearchTimeRange(t *testing.T, search traceIDSearch, query tracestore.TraceQueryParams) {
	traces := s.Corpus.SearchTimeRange
	names := make(map[pcommon.TraceID]string, len(traces))
	for name, trace := range traces {
		names[jptrace.GetTraceID(trace)] = name
	}
	startOf := func(name string) time.Time {
		return traces[name].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).StartTimestamp().AsTime()
	}
	lowerBound, upperBound := startOf("on-lower"), startOf("on-upper")
	query.ServiceName = searchTimeRangeService
	query.Attributes = pcommon.NewMap()
	ctx := context.Background()

	// A span that is not searchable yet is absent from every result, so a search that must leave
	// a span out proves nothing until a wider search has returned that span.
	query.StartTimeMin = lowerBound.Add(-time.Minute)
	query.StartTimeMax = upperBound.Add(time.Minute)
	require.True(t, s.waitForCondition(t, func(t *testing.T) bool {
		ids, _, err := search(ctx, query)
		if err != nil {
			t.Log(err)
			return false
		}
		return len(ids) == len(traces)
	}), "every trace of the dataset must be searchable before the bounds are tested")

	var expectedForBoundOnSpan, expectedForBoundAfterSpan []string
	if !s.Capabilities.SearchExcludesLowerBound() {
		expectedForBoundOnSpan = append(expectedForBoundOnSpan, "on-lower")
		expectedForBoundAfterSpan = append(expectedForBoundAfterSpan, "on-lower")
	}
	expectedForBoundOnSpan = append(expectedForBoundOnSpan, "inside")
	expectedForBoundAfterSpan = append(expectedForBoundAfterSpan, "inside")
	if s.Capabilities.SearchIncludesUpperBound() {
		expectedForBoundOnSpan = append(expectedForBoundOnSpan, "on-upper")
	}
	// A backend whose unit is coarser than a nanosecond must round the upper bound up to its
	// unit, so a bound one nanosecond after a span selects that span (RFC 0027 §3.6).
	if !s.Capabilities.SearchExcludesSpanBelowUpperBound() {
		expectedForBoundAfterSpan = append(expectedForBoundAfterSpan, "on-upper")
	}

	namesOfFoundTraces := func() ([]string, error) {
		ids, _, err := search(ctx, query)
		if err != nil {
			return nil, err
		}
		found := make([]string, 0, len(ids))
		for _, id := range ids {
			name, ok := names[id]
			if !ok {
				name = "a trace of another dataset: " + id.String()
			}
			found = append(found, name)
		}
		return found, nil
	}

	for _, tc := range []struct {
		name         string
		startTimeMax time.Time
		expected     []string
	}{
		{name: "upper bound on a span", startTimeMax: upperBound, expected: expectedForBoundOnSpan},
		{name: "upper bound one nanosecond after a span", startTimeMax: upperBound.Add(time.Nanosecond), expected: expectedForBoundAfterSpan},
	} {
		query.StartTimeMin = lowerBound
		query.StartTimeMax = tc.startTimeMax
		if !s.Capabilities.ReadsAreRepeatable() {
			// Without repeatable reads, this search can miss a span that the wider search
			// returned. The search is therefore repeated until it returns the expected spans,
			// and no span is asserted to be absent.
			var found []string
			_ = s.waitForCondition(t, func(t *testing.T) bool {
				var err error
				found, err = namesOfFoundTraces()
				if err != nil {
					t.Log(err)
					return false
				}
				return !slices.ContainsFunc(tc.expected, func(name string) bool {
					return !slices.Contains(found, name)
				})
			})
			assert.Subset(t, found, tc.expected, tc.name)
			continue
		}
		// This search runs once. A search that is repeated until it returns the expected
		// number of traces would pass on a backend that returns a span outside the range at first.
		found, err := namesOfFoundTraces()
		require.NoError(t, err, tc.name)
		assert.ElementsMatch(t, tc.expected, found, tc.name)
	}
}
