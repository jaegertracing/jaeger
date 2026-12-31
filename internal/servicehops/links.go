// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"cmp"
	"slices"
)

// Link is the aggregate of the hops from the service nodes with one key to the
// service nodes with another. Under the derivation LinksByService the keys are
// service names, and Caller and Callee are equal for calls inside one service.
type Link struct {
	Caller NodeKey
	Callee NodeKey
	Hops   int
}

// Links is the links derivation of RFC 0023, section 4.3: one Link for each
// pair of caller and callee key, sorted by caller and then by callee.
// serviceNodes is the result of SplitIntoServiceNodes, and the derivation has
// the output shape OutputLinks.
func Links(serviceNodes []ServiceNode, derivation Derivation) []Link {
	type keyPair struct{ caller, callee string }
	indexOf := make(map[keyPair]int)
	var links []Link
	for i := range serviceNodes {
		serviceNode := &serviceNodes[i]
		if serviceNode.ParentIndex == NoParent {
			continue
		}
		caller := derivation.nodeKey(&serviceNodes[serviceNode.ParentIndex])
		callee := derivation.nodeKey(serviceNode)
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
