// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/servicehops/fixtures"
)

// F01-chain is the chain A, B, C, D. Listing it twice shows that the call
// counts of several traces are summed. F03-synthetic-nodes adds a second hop
// from A to B, and its services sort among those of the chain.
func TestDependencyGraph_SumsTraces(t *testing.T) {
	chainTrace, err := fixtures.ReadTraces("F01-chain")
	require.NoError(t, err)
	syntheticNodesTrace, err := fixtures.ReadTraces("F03-synthetic-nodes")
	require.NoError(t, err)

	var graph DependencyGraph
	graph.AddTrace(chainTrace)
	graph.AddTrace(syntheticNodesTrace)
	graph.AddTrace(chainTrace)

	assert.Equal(t, []model.DependencyLink{
		{Parent: "A", Child: "B", CallCount: 3},
		{Parent: "A", Child: "C", CallCount: 1},
		{Parent: "A", Child: "D", CallCount: 1},
		{Parent: "A", Child: "E", CallCount: 1},
		{Parent: "A", Child: "G", CallCount: 1},
		{Parent: "A", Child: "H", CallCount: 1},
		{Parent: "A", Child: "db.example", CallCount: 1},
		{Parent: "A", Child: "orders", CallCount: 1},
		{Parent: "B", Child: "C", CallCount: 2},
		{Parent: "C", Child: "D", CallCount: 2},
		{Parent: "H", Child: "I", CallCount: 1},
	}, graph.DependencyLinks())
}

func TestDependencyGraph_NoTraces(t *testing.T) {
	var graph DependencyGraph
	assert.Empty(t, graph.DependencyLinks())
}
