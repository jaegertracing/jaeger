// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dbmodel

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func hashFixture() SpanRow {
	return SpanRow{
		ID:            "0000000000000001",
		TraceID:       "00000000000000000000000000000001",
		TraceState:    "state",
		ParentSpanID:  "0000000000000002",
		Name:          "GET /api",
		Kind:          "server",
		StartTime:     time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC),
		StatusCode:    "Ok",
		StatusMessage: "success",
		Duration:      42,
		Attributes: Attributes{
			BoolKeys:      []string{"b"},
			BoolValues:    []bool{true},
			DoubleKeys:    []string{"d"},
			DoubleValues:  []float64{1.5},
			IntKeys:       []string{"i"},
			IntValues:     []int64{7},
			StrKeys:       []string{"s"},
			StrValues:     []string{"v"},
			ComplexKeys:   []string{"@map@c"},
			ComplexValues: []string{"{}"},
		},
		EventNames:      []string{"event"},
		EventTimestamps: []time.Time{time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC)},
		EventAttributes: Attributes2D{
			BoolKeys:      [][]string{{"eb"}},
			BoolValues:    [][]bool{{false}},
			DoubleKeys:    [][]string{{"ed"}},
			DoubleValues:  [][]float64{{2.5}},
			IntKeys:       [][]string{{"ei"}},
			IntValues:     [][]int64{{8}},
			StrKeys:       [][]string{{"es"}},
			StrValues:     [][]string{{"ev"}},
			ComplexKeys:   [][]string{{"@slice@ec"}},
			ComplexValues: [][]string{{"[]"}},
		},
		LinkTraceIDs:    []string{"00000000000000000000000000000003"},
		LinkSpanIDs:     []string{"0000000000000003"},
		LinkTraceStates: []string{"link-state"},
		LinkAttributes: Attributes2D{
			BoolKeys:      [][]string{{"lb"}},
			BoolValues:    [][]bool{{true}},
			DoubleKeys:    [][]string{{"ld"}},
			DoubleValues:  [][]float64{{3.5}},
			IntKeys:       [][]string{{"li"}},
			IntValues:     [][]int64{{9}},
			StrKeys:       [][]string{{"ls"}},
			StrValues:     [][]string{{"lv"}},
			ComplexKeys:   [][]string{{"@bytes@lc"}},
			ComplexValues: [][]string{{"AA=="}},
		},
		ServiceName: "svc",
		ResourceAttributes: Attributes{
			StrKeys:   []string{"service.name"},
			StrValues: []string{"svc"},
		},
		ScopeName:    "scope",
		ScopeVersion: "1.0",
		ScopeAttributes: Attributes{
			IntKeys:   []string{"scope.int"},
			IntValues: []int64{1},
		},
	}
}

func TestSpanHash_IsStable(t *testing.T) {
	a := hashFixture()
	b := hashFixture()
	assert.Equal(t, a.Hash(), b.Hash())
}

func TestSpanHash_DependsOnEveryField(t *testing.T) {
	mutations := map[string]func(*SpanRow){
		"id":                  func(r *SpanRow) { r.ID = "changed" },
		"trace_id":            func(r *SpanRow) { r.TraceID = "changed" },
		"trace_state":         func(r *SpanRow) { r.TraceState = "changed" },
		"parent_span_id":      func(r *SpanRow) { r.ParentSpanID = "changed" },
		"name":                func(r *SpanRow) { r.Name = "changed" },
		"kind":                func(r *SpanRow) { r.Kind = "client" },
		"start_time":          func(r *SpanRow) { r.StartTime = r.StartTime.Add(time.Nanosecond) },
		"status_code":         func(r *SpanRow) { r.StatusCode = "Error" },
		"status_message":      func(r *SpanRow) { r.StatusMessage = "changed" },
		"duration":            func(r *SpanRow) { r.Duration++ },
		"attributes":          func(r *SpanRow) { r.Attributes.StrValues[0] = "changed" },
		"event_names":         func(r *SpanRow) { r.EventNames[0] = "changed" },
		"event_timestamps":    func(r *SpanRow) { r.EventTimestamps[0] = r.EventTimestamps[0].Add(time.Nanosecond) },
		"event_attributes":    func(r *SpanRow) { r.EventAttributes.IntValues[0][0]++ },
		"link_trace_ids":      func(r *SpanRow) { r.LinkTraceIDs[0] = "changed" },
		"link_span_ids":       func(r *SpanRow) { r.LinkSpanIDs[0] = "changed" },
		"link_trace_states":   func(r *SpanRow) { r.LinkTraceStates[0] = "changed" },
		"link_attributes":     func(r *SpanRow) { r.LinkAttributes.BoolValues[0][0] = false },
		"service_name":        func(r *SpanRow) { r.ServiceName = "changed" },
		"resource_attributes": func(r *SpanRow) { r.ResourceAttributes.StrValues[0] = "changed" },
		"scope_name":          func(r *SpanRow) { r.ScopeName = "changed" },
		"scope_version":       func(r *SpanRow) { r.ScopeVersion = "changed" },
		"scope_attributes":    func(r *SpanRow) { r.ScopeAttributes.IntValues[0]++ },
	}
	base := hashFixture()
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			changed := hashFixture()
			mutate(&changed)
			assert.NotEqual(t, base.Hash(), changed.Hash(), "a change to %s must change the hash", name)
		})
	}
}

// TestSpanHash_SharedSpanID covers the OTLP case of a client and a server span
// that carry the same span ID: they are different spans, so they must not
// collapse into one.
func TestSpanHash_SharedSpanID(t *testing.T) {
	client := hashFixture()
	client.Kind = "client"
	client.Name = "client call"
	server := hashFixture()
	server.Kind = "server"
	server.Name = "server call"
	require.Equal(t, client.ID, server.ID)
	require.Equal(t, client.TraceID, server.TraceID)
	assert.NotEqual(t, client.Hash(), server.Hash())
}

// TestSpanHash_NilAndEmpty checks that a nil slice and an empty one hash the
// same, because ClickHouse stores both as an empty array.
func TestSpanHash_NilAndEmpty(t *testing.T) {
	nilSlice := hashFixture()
	nilSlice.Attributes.StrKeys = nil
	emptySlice := hashFixture()
	emptySlice.Attributes.StrKeys = []string{}
	assert.Equal(t, nilSlice.Hash(), emptySlice.Hash())
}

// TestSpanHash_AttributeOrder checks that the hash identifies the stored
// content, so attributes in another order are another row. ClickHouse stores
// the arrays in insert order, and a retry resends the same order.
func TestSpanHash_AttributeOrder(t *testing.T) {
	first := hashFixture()
	first.Attributes.StrKeys = []string{"a", "b"}
	first.Attributes.StrValues = []string{"1", "2"}
	second := hashFixture()
	second.Attributes.StrKeys = []string{"b", "a"}
	second.Attributes.StrValues = []string{"2", "1"}
	assert.NotEqual(t, first.Hash(), second.Hash())
}
