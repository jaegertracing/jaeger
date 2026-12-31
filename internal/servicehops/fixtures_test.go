// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/jaegertracing/jaeger/internal/servicehops/fixtures"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

// TestFixtures runs every fixture the way an implementation in another
// language does: it reads the two generated files and compares the output of
// each derivation with the expected output that the fixture states.
func TestFixtures(t *testing.T) {
	for _, name := range fixtures.Names() {
		t.Run(name, func(t *testing.T) {
			traces, err := fixtures.ReadTraces(name)
			require.NoError(t, err)
			expected, err := fixtures.ReadExpected(name)
			require.NoError(t, err)

			serviceNodes := SplitIntoServiceNodes(traces)
			// A misspelled name under "graphs" would never be compared.
			for graphName := range expected.Graphs {
				assert.Equal(t, OutputGraph, DerivationByName(DerivationName(graphName)).Output)
			}
			for _, derivation := range Derivations() {
				switch derivation.Output {
				case OutputNodes:
					assert.Equal(t, expected.Nodes, fixtureServiceNodes(serviceNodes))
				case OutputGraph:
					if expectedGraph, ok := expected.Graphs[string(derivation.Name)]; ok {
						graph := fixtureGraph(MergeServiceNodes(serviceNodes, derivation))
						assert.Equal(t, expectedGraph, graph, string(derivation.Name))
					}
				case OutputPaths:
					if expected.Paths != nil {
						assert.Equal(t, expected.Paths, fixturePaths(Paths(serviceNodes, derivation)))
					}
				case OutputLinks:
					if expected.Links != nil {
						assert.Equal(t, expected.Links, fixtureLinks(Links(serviceNodes, derivation)))
					}
				default:
					t.Fatalf("no test for the output shape %q", derivation.Output)
				}
			}
		})
	}
}

// fixtureServiceNodes renders service nodes in the form of the expected output of a fixture.
func fixtureServiceNodes(serviceNodes []ServiceNode) []fixtures.ServiceNode {
	hexID := func(id pcommon.SpanID) string {
		if id.IsEmpty() {
			return ""
		}
		return id.String()
	}
	var convertedServiceNodes []fixtures.ServiceNode
	for i := range serviceNodes {
		serviceNode := &serviceNodes[i]
		fixtureServiceNode := fixtures.ServiceNode{
			EntrySpan:   hexID(serviceNode.EntrySpan),
			CallerSpan:  hexID(serviceNode.CallerSpan),
			Service:     serviceNode.Service,
			Instance:    serviceNode.Instance,
			Endpoint:    serviceNode.Endpoint,
			IsSynthetic: serviceNode.IsSynthetic,
		}
		if serviceNode.ParentIndex != NoParent {
			fixtureServiceNode.Parent = hexID(serviceNodes[serviceNode.ParentIndex].EntrySpan)
		}
		for _, spanID := range serviceNode.Spans {
			fixtureServiceNode.Spans = append(fixtureServiceNode.Spans, hexID(spanID))
		}
		convertedServiceNodes = append(convertedServiceNodes, fixtureServiceNode)
	}
	return convertedServiceNodes
}

// fixtureLinks renders links in the form of the expected output of a fixture.
func fixtureLinks(links []Link) []fixtures.Link {
	var convertedLinks []fixtures.Link
	for _, link := range links {
		convertedLinks = append(convertedLinks, fixtures.Link{
			Caller: link.Caller,
			Callee: link.Callee,
			Hops:   link.Hops,
		})
	}
	return convertedLinks
}

// fixtureGraph renders merged nodes in the form of the expected output of a fixture.
func fixtureGraph(mergedNodes []MergedNode) []fixtures.MergedNode {
	var convertedMergedNodes []fixtures.MergedNode
	for _, mergedNode := range mergedNodes {
		fixtureMergedNode := fixtures.MergedNode{
			Key:         mergedNode.Key,
			Count:       mergedNode.Count,
			IsSynthetic: mergedNode.IsSynthetic,
			Duration:    mergedNode.Duration.Nanoseconds(),
			SelfTime:    mergedNode.SelfTime.Nanoseconds(),
			Errors:      mergedNode.Errors,
		}
		if mergedNode.ParentIndex != NoParent {
			fixtureMergedNode.ParentIndex = &mergedNode.ParentIndex
		}
		convertedMergedNodes = append(convertedMergedNodes, fixtureMergedNode)
	}
	return convertedMergedNodes
}

// fixturePaths renders paths in the form of the expected output of a fixture.
func fixturePaths(paths []Path) [][][]string {
	var convertedPaths [][][]string
	for _, path := range paths {
		var convertedPath [][]string
		for _, key := range path {
			convertedPath = append(convertedPath, key)
		}
		convertedPaths = append(convertedPaths, convertedPath)
	}
	return convertedPaths
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
