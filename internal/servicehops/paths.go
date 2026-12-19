// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"slices"
	"strings"
)

// Path is the node keys on the way from a node without a parent node to a node
// without child nodes.
type Path []NodeKey

// Paths is the paths derivation of RFC 0023, section 5.2: the distinct paths of
// the trace. A path whose first ending node comes earlier in nodes is listed
// earlier. nodes
// is the result of Split, and the derivation has the output shape OutputPaths.
func Paths(nodes []Node, derivation Derivation) []Path {
	hasChild := make([]bool, len(nodes))
	for i := range nodes {
		if parent := nodes[i].Parent; parent != NoParent {
			hasChild[parent] = true
		}
	}
	var paths []Path
	listedPaths := make(map[string]bool)
	for i := range nodes {
		if hasChild[i] {
			continue
		}
		var path Path
		var pathMapKey strings.Builder
		for current := i; current != NoParent; current = nodes[current].Parent {
			key := derivation.nodeKey(&nodes[current])
			path = append(path, key)
			// Every key of one derivation holds the same number of values, so
			// two path map keys are equal only when the paths are.
			pathMapKey.WriteString(key.mapKey())
			pathMapKey.WriteByte('/')
		}
		if listedPaths[pathMapKey.String()] {
			continue
		}
		listedPaths[pathMapKey.String()] = true
		slices.Reverse(path)
		paths = append(paths, path)
	}
	return paths
}
