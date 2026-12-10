// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"cmp"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	hopfixtures "github.com/jaegertracing/jaeger/internal/servicehops/fixtures"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
)

// testGetDependenciesFromTraces is for a backend that computes the dependency
// graph from the traces it holds. For every fixture of RFC 0023 that states
// links, it writes the trace of the fixture and expects those links. Each
// fixture has the backend to itself, because a dependency query has only a
// time range and would count the traces of the corpus too.
func (s *StorageIntegration) testGetDependenciesFromTraces(t *testing.T) {
	if s.DependencyReader == nil {
		t.Skip("Skipping GetDependenciesFromTraces test because dependency reader is nil")
		return
	}
	s.skipIfNeeded(t)

	for _, name := range hopfixtures.Names() {
		expectedOutput, err := hopfixtures.ReadExpected(name)
		require.NoError(t, err)
		if expectedOutput.Links == nil {
			continue
		}
		t.Run(name, func(t *testing.T) {
			defer s.cleanUp(t)
			var expected []model.DependencyLink
			for _, link := range expectedOutput.Links {
				expected = append(expected, model.DependencyLink{
					Parent:    link.Caller[0],
					Child:     link.Callee[0],
					CallCount: uint64(link.Hops), //nolint:gosec // G115
				})
			}
			traces, err := hopfixtures.ReadTraces(name)
			require.NoError(t, err)
			// The fixtures have a fixed date, which a backend may no longer keep.
			now := time.Now()
			newDateOffsetNormalizer(now).normalizeTrace(traces)
			s.writeTrace(t, traces)

			var actual []model.DependencyLink
			found := s.waitForCondition(t, func(t *testing.T) bool {
				var err error
				actual, err = s.DependencyReader.GetDependencies(context.Background(), depstore.QueryParameters{
					StartTime: now.Add(-72 * time.Hour),
					EndTime:   now,
				})
				if err != nil {
					t.Log(err)
					return false
				}
				// A dependency reader promises no order.
				slices.SortFunc(actual, func(a, b model.DependencyLink) int {
					return cmp.Or(cmp.Compare(a.Parent, b.Parent), cmp.Compare(a.Child, b.Child))
				})
				return assert.ObjectsAreEqual(expected, actual)
			})
			if !found {
				assert.Equal(t, expected, actual)
			}
		})
	}
}
