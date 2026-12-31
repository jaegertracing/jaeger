// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// DerivationName is the name of a derivation in derivations.json.
type DerivationName string

// These constants name the derivations that a function of this package takes.
// The file also holds the nodes derivation, whose output SplitIntoServiceNodes
// returns.
const (
	GraphByService             DerivationName = "graph-by-service"
	GraphByEndpoint            DerivationName = "graph-by-endpoint"
	GraphByServiceAndInstance  DerivationName = "graph-by-service-and-instance"
	GraphByEndpointAndInstance DerivationName = "graph-by-endpoint-and-instance"
	PathsByEndpoint            DerivationName = "paths"
	LinksByService             DerivationName = "links"
)

// KeyField is a field of a service node that a node key can include.
type KeyField string

const (
	KeyFieldService  KeyField = "service"
	KeyFieldInstance KeyField = "instance"
	KeyFieldEndpoint KeyField = "endpoint"
)

// OutputShape is the form of the output of a derivation.
type OutputShape string

const (
	// OutputNodes is every service node of the trace, which
	// SplitIntoServiceNodes returns.
	OutputNodes OutputShape = "nodes"
	// OutputGraph is the forest of merged nodes, which MergeServiceNodes returns.
	OutputGraph OutputShape = "graph"
	// OutputPaths is the paths from a service node without a parent to a
	// service node without children, which Paths returns.
	OutputPaths OutputShape = "paths"
	// OutputLinks is the hops between pairs of node keys, which Links returns.
	OutputLinks OutputShape = "links"
)

// derivationsJSON states the policy of every view of RFC 0023, section 4 as
// data, so that implementations in other languages read the same file.
//
//go:embed derivations.json
var derivationsJSON []byte

// derivations holds the content of derivations.json.
var derivations = mustParseDerivations(derivationsJSON)

// keyFieldValues gives the value of each key field for a service node.
var keyFieldValues = map[KeyField]func(serviceNode *ServiceNode) string{
	KeyFieldService:  func(serviceNode *ServiceNode) string { return serviceNode.Service },
	KeyFieldInstance: func(serviceNode *ServiceNode) string { return serviceNode.Instance },
	KeyFieldEndpoint: func(serviceNode *ServiceNode) string { return serviceNode.Endpoint },
}

// Derivation is one way to turn the service nodes of a trace into an output.
type Derivation struct {
	Name DerivationName `json:"name"`
	// Key lists the fields of the node key. It is empty for the nodes
	// derivation, which merges nothing.
	Key []KeyField `json:"key"`
	// Output is the form of the output. MergeServiceNodes says which service
	// nodes a graph merges, and the paths and links derivations compare service
	// nodes by the key alone.
	Output OutputShape `json:"output"`
}

// NodeKey holds the values of the key fields of one service node, in the order
// of Derivation.Key.
type NodeKey []string

// Derivations returns a copy of every derivation, in the order of
// derivations.json.
func Derivations() []Derivation {
	copies := make([]Derivation, 0, len(derivations))
	for _, derivation := range derivations {
		copies = append(copies, derivation.clone())
	}
	return copies
}

// DerivationByName returns a copy of the derivation with the given name. It
// panics on a name that derivations.json does not hold, because the names are
// constants of this package.
func DerivationByName(name DerivationName) Derivation {
	for _, derivation := range derivations {
		if derivation.Name == name {
			return derivation.clone()
		}
	}
	panic(fmt.Sprintf("servicehops: no derivation %q", name))
}

// clone returns a copy that shares no memory with d, so that a caller cannot
// change the derivations of the package.
func (d Derivation) clone() Derivation {
	d.Key = slices.Clone(d.Key)
	return d
}

// nodeKey returns the key of a service node under the derivation, without the
// keys of its ancestors.
func (d Derivation) nodeKey(serviceNode *ServiceNode) NodeKey {
	key := make(NodeKey, 0, len(d.Key))
	for _, field := range d.Key {
		key = append(key, keyFieldValues[field](serviceNode))
	}
	return key
}

// mapKey returns the key as one string that is equal only for equal keys, for
// use as the key of a map. Each value is written after its length, so that no
// value can run into the next one.
func (k NodeKey) mapKey() string {
	var mapKey strings.Builder
	for _, value := range k {
		mapKey.WriteString(strconv.Itoa(len(value)))
		mapKey.WriteByte(':')
		mapKey.WriteString(value)
	}
	return mapKey.String()
}

// mustParseDerivations parses the content of derivations.json and panics when
// it is malformed, which a test of this package would catch.
func mustParseDerivations(data []byte) []Derivation {
	parsedDerivations, err := parseDerivations(data)
	if err != nil {
		panic(err)
	}
	return parsedDerivations
}

func parseDerivations(data []byte) ([]Derivation, error) {
	var file struct {
		Derivations []Derivation `json:"derivations"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("derivations.json: %w", err)
	}
	for _, derivation := range file.Derivations {
		for _, field := range derivation.Key {
			if _, ok := keyFieldValues[field]; !ok {
				return nil, fmt.Errorf("derivations.json: %s has unknown key field %q", derivation.Name, field)
			}
		}
		switch derivation.Output {
		case OutputNodes, OutputGraph, OutputPaths, OutputLinks:
		default:
			return nil, fmt.Errorf("derivations.json: %s has unknown output %q", derivation.Name, derivation.Output)
		}
	}
	return file.Derivations, nil
}
