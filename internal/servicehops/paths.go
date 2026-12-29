// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"slices"
	"strings"
)

// Path is the node keys on the way from a service node without a parent to a
// service node without children.
type Path []NodeKey

// Paths is the paths derivation of RFC 0023, section 5.2: the distinct paths of
// the trace. A path whose first ending service node comes earlier in
// serviceNodes is listed earlier. serviceNodes is the result of
// SplitIntoServiceNodes, and the derivation has the output shape OutputPaths.
func Paths(serviceNodes []ServiceNode, derivation Derivation) []Path {
	hasChild := make([]bool, len(serviceNodes))
	for i := range serviceNodes {
		if parent := serviceNodes[i].ParentIndex; parent != NoParent {
			hasChild[parent] = true
		}
	}
	var paths []Path
	listedPaths := make(map[string]bool)
	for i := range serviceNodes {
		if hasChild[i] {
			continue
		}
		var path Path
		var pathMapKey strings.Builder
		for current := i; current != NoParent; current = serviceNodes[current].ParentIndex {
			key := derivation.nodeKey(&serviceNodes[current])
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
