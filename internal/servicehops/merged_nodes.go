// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import "time"

// MergedNode is the service nodes that a graph derivation draws as one: the
// service nodes with equal keys below the same merged parent.
type MergedNode struct {
	// Key is the node key that the members share.
	Key NodeKey
	// ParentIndex is the index of the parent merged node in the slice that
	// MergeServiceNodes returns, or NoParent.
	ParentIndex int
	// Count is the number of members.
	Count int
	// IsSynthetic reports whether every member is a synthetic service node.
	IsSynthetic bool
	// Duration and SelfTime are the sums of those of the members.
	Duration time.Duration
	SelfTime time.Duration
	// Errors is the number of members that count as an error.
	Errors int
}

// MergeServiceNodes is a graph derivation of RFC 0023, section 4.1: the forest
// of merged nodes. The merged nodes are in the order of their first members in
// serviceNodes, so a merged node comes after its parent. Two service nodes
// without a parent are merged when their keys are equal. serviceNodes is the
// result of SplitIntoServiceNodes, and the derivation has the output shape
// OutputGraph.
func MergeServiceNodes(serviceNodes []ServiceNode, derivation Derivation) []MergedNode {
	// identity distinguishes the merged nodes: two service nodes are merged when
	// their parents are in one merged node and their keys are equal.
	type identity struct {
		parent int
		key    string
	}
	var mergedNodes []MergedNode
	indexOf := make(map[identity]int)
	// mergedIndexOf[i] is the index of the merged node that holds serviceNodes[i].
	mergedIndexOf := make([]int, len(serviceNodes))
	for i := range serviceNodes {
		serviceNode := &serviceNodes[i]
		parent := NoParent
		if serviceNode.ParentIndex != NoParent {
			// SplitIntoServiceNodes lists a service node after its parent, so
			// mergedIndexOf holds the parent.
			parent = mergedIndexOf[serviceNode.ParentIndex]
		}
		key := derivation.nodeKey(serviceNode)
		id := identity{
			parent: parent,
			key:    key.mapKey(),
		}
		mergedIndex, ok := indexOf[id]
		if !ok {
			mergedIndex = len(mergedNodes)
			indexOf[id] = mergedIndex
			mergedNodes = append(mergedNodes, MergedNode{
				Key:         key,
				ParentIndex: parent,
				IsSynthetic: true,
			})
		}
		mergedIndexOf[i] = mergedIndex
		mergedNodes[mergedIndex].Count++
		mergedNodes[mergedIndex].Duration += serviceNode.Duration
		mergedNodes[mergedIndex].SelfTime += serviceNode.SelfTime
		if serviceNode.HasError {
			mergedNodes[mergedIndex].Errors++
		}
		mergedNodes[mergedIndex].IsSynthetic = mergedNodes[mergedIndex].IsSynthetic && serviceNode.IsSynthetic
	}
	return mergedNodes
}
