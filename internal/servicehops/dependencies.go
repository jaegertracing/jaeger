// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"cmp"
	"slices"

	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
)

// DependencyGraphGate makes a store that computes the dependency graph from
// its traces use DependencyGraph. While it is disabled, the store computes
// the graph that it computed before RFC 0023.
var DependencyGraphGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.storage.dependencies.serviceHops",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"Computes the dependency graph of the Memory and Badger storage backends by the "+
			"service hops of RFC 0023: a remote call inside one service is a link from the "+
			"service to itself, and a callee that reports no spans is a service. While it is "+
			"disabled, a backend counts one call for each span whose parent has a different "+
			"service name.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/blob/main/docs/rfc/0023-service-hops.md"),
)

// DependencyGraph counts the calls between each pair of services over the
// traces that AddTrace has received: one call for each hop, including a hop
// inside one service and a hop to a synthetic service node (RFC 0023, section
// 4.3). Its zero value is an empty graph.
type DependencyGraph struct {
	callCountOf map[servicePair]uint64
}

// servicePair is a calling service and the service that it calls.
type servicePair struct {
	caller string
	callee string
}

// AddTrace counts one call for each hop of the trace, from the service of the
// caller service node to the service of the callee service node. trace holds
// the spans of one trace.
func (g *DependencyGraph) AddTrace(trace ptrace.Traces) {
	if g.callCountOf == nil {
		g.callCountOf = make(map[servicePair]uint64)
	}
	for _, link := range Links(SplitIntoServiceNodes(trace), DerivationByName(LinksByService)) {
		pair := servicePair{
			caller: link.Caller[0],
			callee: link.Callee[0],
		}
		g.callCountOf[pair] += uint64(link.Hops) //nolint:gosec // G115
	}
}

// DependencyLinks returns one link for each pair of services with a hop between their
// service nodes, sorted by parent and then by child.
func (g *DependencyGraph) DependencyLinks() []model.DependencyLink {
	dependencyLinks := make([]model.DependencyLink, 0, len(g.callCountOf))
	for pair, callCount := range g.callCountOf {
		dependencyLinks = append(dependencyLinks, model.DependencyLink{
			Parent:    pair.caller,
			Child:     pair.callee,
			CallCount: callCount,
		})
	}
	slices.SortFunc(dependencyLinks, func(a, b model.DependencyLink) int {
		return cmp.Or(cmp.Compare(a.Parent, b.Parent), cmp.Compare(a.Child, b.Child))
	})
	return dependencyLinks
}
