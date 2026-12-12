// Copyright (c) 2018 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dependencystore

import (
	"context"
	"math"
	"time"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/servicehops"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

// DependencyStore handles all queries and insertions to Badger dependencies
type DependencyStore struct {
	reader spanstore.Reader
}

// NewDependencyStore returns a DependencyStore
func NewDependencyStore(store spanstore.Reader) *DependencyStore {
	return &DependencyStore{
		reader: store,
	}
}

// GetDependencies returns all interservice dependencies, implements DependencyReader
func (s *DependencyStore) GetDependencies(ctx context.Context, endTs time.Time, lookback time.Duration) ([]model.DependencyLink, error) {
	params := &spanstore.TraceQueryParameters{
		StartTimeMin: endTs.Add(-1 * lookback),
		StartTimeMax: endTs,
		// The badger trace reader replaces a NumTraces of 0 with its default
		// search limit of 100, so set the maximum to count every trace in the
		// window.
		NumTraces: math.MaxUint32,
	}

	// We need to do a full table scan - if this becomes a bottleneck, we can write an index that describes
	// dependencyKeyPrefix + timestamp + parent + child key and do a key-only seek (which is fast - but requires additional writes)

	// GetDependencies is not shipped with a context like the SpanReader / SpanWriter
	traces, err := s.reader.FindTraces(ctx, params)
	if err != nil {
		return nil, err
	}
	if !servicehops.DependencyGraphGate.IsEnabled() {
		deps := map[servicePair]*model.DependencyLink{}
		for _, tr := range traces {
			processTrace(deps, tr)
		}
		return depMapToSlice(deps), nil
	}
	var graph servicehops.DependencyGraph
	for _, trace := range traces {
		graph.AddTrace(v1adapter.V1TraceToOtelTrace(trace))
	}
	return graph.DependencyLinks(), nil
}

type servicePair struct {
	parent string
	child  string
}

// depMapToSlice modifies the spans to DependencyLink in the same way as the memory storage plugin
func depMapToSlice(deps map[servicePair]*model.DependencyLink) []model.DependencyLink {
	retMe := make([]model.DependencyLink, 0, len(deps))
	for _, dep := range deps {
		retMe = append(retMe, *dep)
	}
	return retMe
}

// processTrace is the rule that the store used before RFC 0023: one call for
// each span whose parent has a different service name. It runs while
// servicehops.DependencyGraphGate is disabled, and it is deleted when the gate
// becomes Stable.
func processTrace(deps map[servicePair]*model.DependencyLink, trace *model.Trace) {
	for _, s := range trace.Spans {
		parentSpan := seekToSpan(trace, s.ParentSpanID())
		if parentSpan != nil {
			if parentSpan.Process.ServiceName == s.Process.ServiceName {
				continue
			}
			depKey := servicePair{parent: parentSpan.Process.ServiceName, child: s.Process.ServiceName}
			if _, ok := deps[depKey]; !ok {
				deps[depKey] = &model.DependencyLink{
					Parent:    parentSpan.Process.ServiceName,
					Child:     s.Process.ServiceName,
					CallCount: 1,
				}
			} else {
				deps[depKey].CallCount++
			}
		}
	}
}

func seekToSpan(trace *model.Trace, spanID model.SpanID) *model.Span {
	for _, s := range trace.Spans {
		if s.SpanID == spanID {
			return s
		}
	}
	return nil
}
