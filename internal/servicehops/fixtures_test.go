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

			nodes := Split(traces)
			assert.Equal(t, expected.Nodes, fixtureNodes(nodes))
			if expected.Links != nil {
				assert.Equal(t, expected.Links, fixtureLinks(Links(nodes)))
			}
		})
	}
}

// fixtureNodes renders nodes in the form of the expected output of a fixture.
func fixtureNodes(nodes []Node) []fixtures.Node {
	hexID := func(id pcommon.SpanID) string {
		if id.IsEmpty() {
			return ""
		}
		return id.String()
	}
	var convertedNodes []fixtures.Node
	for _, node := range nodes {
		fixtureNode := fixtures.Node{
			Entry:      hexID(node.Entry),
			CallerSpan: hexID(node.CallerSpan),
			Service:    node.Service,
			Instance:   node.Instance,
			Endpoint:   node.Endpoint,
			Synthetic:  node.Synthetic,
		}
		if node.Parent != NoParent {
			fixtureNode.Parent = hexID(nodes[node.Parent].Entry)
		}
		for _, spanID := range node.Spans {
			fixtureNode.Spans = append(fixtureNode.Spans, hexID(spanID))
		}
		convertedNodes = append(convertedNodes, fixtureNode)
	}
	return convertedNodes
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

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
