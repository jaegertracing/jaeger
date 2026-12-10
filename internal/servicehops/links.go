// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"cmp"
	"slices"
)

// Link is the aggregate of the hops from the nodes with one key to the nodes
// with another. Under the derivation LinksByService the keys are service
// names, and Caller and Callee are equal for calls inside one service.
type Link struct {
	Caller NodeKey
	Callee NodeKey
	Hops   int
}

// Links is the links derivation of RFC 0023, section 4.3: one Link for each
// pair of caller and callee key, sorted by caller and then by callee. nodes is
// the result of Split, and the derivation has the output shape OutputLinks.
func Links(nodes []Node, derivation Derivation) []Link {
	type keyPair struct{ caller, callee string }
	indexOf := make(map[keyPair]int)
	var links []Link
	for i := range nodes {
		node := &nodes[i]
		if node.Parent == NoParent {
			continue
		}
		caller := derivation.nodeKey(&nodes[node.Parent])
		callee := derivation.nodeKey(node)
		pair := keyPair{
			caller: caller.mapKey(),
			callee: callee.mapKey(),
		}
		index, ok := indexOf[pair]
		if !ok {
			index = len(links)
			indexOf[pair] = index
			links = append(links, Link{
				Caller: caller,
				Callee: callee,
			})
		}
		links[index].Hops++
	}
	slices.SortFunc(links, func(a, b Link) int {
		return cmp.Or(slices.Compare(a.Caller, b.Caller), slices.Compare(a.Callee, b.Callee))
	})
	return links
}
