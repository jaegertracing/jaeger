// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import "time"

// MergedNode is the nodes that a graph derivation draws as one: the nodes with
// equal keys below the same merged parent.
type MergedNode struct {
	// Key is the node key that the members share.
	Key NodeKey
	// Parent is the index of the parent merged node in the slice that Graph
	// returns, or NoParent.
	Parent int
	// Count is the number of members.
	Count int
	// Synthetic reports whether every member is a synthetic node.
	Synthetic bool
	// Duration and SelfTime are the sums of those of the members.
	Duration time.Duration
	SelfTime time.Duration
	// Errors is the number of members that count as an error.
	Errors int
}

// Graph is a graph derivation of RFC 0023, section 4.1: the forest of merged
// nodes. The merged nodes are in the order of their first members in nodes, so
// a merged node comes after its parent. Two nodes without a parent node are
// merged when their keys are equal. nodes is the result of Split, and the
// derivation has
// the output shape OutputGraph.
func Graph(nodes []Node, derivation Derivation) []MergedNode {
	// identity distinguishes the merged nodes: two nodes are merged when their
	// parents are in one merged node and their keys are equal.
	type identity struct {
		parent int
		key    string
	}
	var mergedNodes []MergedNode
	indexOf := make(map[identity]int)
	// mergedIndexOf[i] is the index of the merged node that holds nodes[i].
	mergedIndexOf := make([]int, len(nodes))
	for i := range nodes {
		node := &nodes[i]
		parent := NoParent
		if node.Parent != NoParent {
			// Split lists a node after its parent, so mergedIndexOf holds the parent.
			parent = mergedIndexOf[node.Parent]
		}
		key := derivation.nodeKey(node)
		id := identity{
			parent: parent,
			key:    key.mapKey(),
		}
		mergedIndex, ok := indexOf[id]
		if !ok {
			mergedIndex = len(mergedNodes)
			indexOf[id] = mergedIndex
			mergedNodes = append(mergedNodes, MergedNode{
				Key:       key,
				Parent:    parent,
				Synthetic: true,
			})
		}
		mergedIndexOf[i] = mergedIndex
		mergedNodes[mergedIndex].Count++
		mergedNodes[mergedIndex].Duration += node.Duration
		mergedNodes[mergedIndex].SelfTime += node.SelfTime
		if node.HasError {
			mergedNodes[mergedIndex].Errors++
		}
		mergedNodes[mergedIndex].Synthetic = mergedNodes[mergedIndex].Synthetic && node.Synthetic
	}
	return mergedNodes
}
