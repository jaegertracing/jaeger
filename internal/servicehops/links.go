// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"cmp"
	"slices"
)

// Link is the aggregate of the hops from the nodes of one service to the nodes
// of another. Caller and Callee are equal for calls inside one service.
type Link struct {
	Caller string
	Callee string
	Hops   int
}

// Links is the links derivation of RFC 0023, section 4.3: one Link for each
// pair of caller and callee service, sorted by caller and then by callee.
func Links(nodes []Node) []Link {
	type servicePair struct{ caller, callee string }
	hops := make(map[servicePair]int)
	for _, node := range nodes {
		if node.Parent == NoParent {
			continue
		}
		hops[servicePair{
			caller: nodes[node.Parent].Service,
			callee: node.Service,
		}]++
	}
	links := make([]Link, 0, len(hops))
	for pair, count := range hops {
		links = append(links, Link{
			Caller: pair.caller,
			Callee: pair.callee,
			Hops:   count,
		})
	}
	slices.SortFunc(links, func(a, b Link) int {
		return cmp.Or(cmp.Compare(a.Caller, b.Caller), cmp.Compare(a.Callee, b.Callee))
	})
	return links
}
