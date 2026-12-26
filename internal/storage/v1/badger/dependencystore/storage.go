// Copyright (c) 2018 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dependencystore

import (
	"context"
	"time"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/servicehops"
	"github.com/jaegertracing/jaeger/internal/storage/v1/badger/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

// DependencyStore handles all queries and insertions to Badger dependencies
type DependencyStore struct {
	reader *spanstore.TraceReader
}

// NewDependencyStore returns a DependencyStore
func NewDependencyStore(store *spanstore.TraceReader) *DependencyStore {
	return &DependencyStore{
		reader: store,
	}
}

// GetDependencies returns all interservice dependencies, implements DependencyReader
func (s *DependencyStore) GetDependencies(ctx context.Context, endTs time.Time, lookback time.Duration) ([]model.DependencyLink, error) {
	useGraph := servicehops.DependencyGraphGate.IsEnabled()
	var graph servicehops.DependencyGraph
	deps := map[string]*model.DependencyLink{}

	// We need to do a full table scan - if this becomes a bottleneck, we can write an index that describes
	// dependencyKeyPrefix + timestamp + parent + child key and do a key-only seek (which is fast - but requires additional writes)
	err := s.reader.ScanTraces(ctx, endTs.Add(-1*lookback), endTs, func(trace *model.Trace) {
		if useGraph {
			graph.AddTrace(v1adapter.V1TraceToOtelTrace(trace))
		} else {
			processTrace(deps, trace)
		}
	})
	if err != nil {
		return nil, err
	}
	if useGraph {
		return graph.DependencyLinks(), nil
	}
	return depMapToSlice(deps), nil
}

// depMapToSlice modifies the spans to DependencyLink in the same way as the memory storage plugin
func depMapToSlice(deps map[string]*model.DependencyLink) []model.DependencyLink {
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
func processTrace(deps map[string]*model.DependencyLink, trace *model.Trace) {
	for _, s := range trace.Spans {
		parentSpan := seekToSpan(trace, s.ParentSpanID())
		if parentSpan != nil {
			if parentSpan.Process.ServiceName == s.Process.ServiceName {
				continue
			}
			depKey := parentSpan.Process.ServiceName + "&&&" + s.Process.ServiceName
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
