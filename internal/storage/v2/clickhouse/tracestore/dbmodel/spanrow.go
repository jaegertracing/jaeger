// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dbmodel

import (
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"go.opentelemetry.io/collector/pdata/pcommon"
)

// ComplexKeyPrefix returns the prefix that the complex attribute group puts before the key of
// a value of valueType, which says whether the value is bytes, a slice or a map. It returns an
// empty string for a type that has a group of its own, where the key is stored as it is.
func ComplexKeyPrefix(valueType pcommon.ValueType) string {
	switch valueType {
	case pcommon.ValueTypeBytes:
		return "@bytes@"
	case pcommon.ValueTypeSlice:
		return "@slice@"
	case pcommon.ValueTypeMap:
		return "@map@"
	default:
		return ""
	}
}

// SpanRow represents a single record in the ClickHouse `spans` table.
//
// Complex attributes are non-primitive OTLP types that require special serialization
// before being stored. These types are encoded as follows:
//
//   - pcommon.ValueTypeBytes:
//     Represents raw byte data. The value is Base64-encoded and stored as a string.
//     Keys for this type are prefixed with `@bytes@`.
//
//   - pcommon.ValueTypeSlice:
//     Represents an OTLP slice (array). The value is serialized to JSON and stored
//     as a string. Keys for this type are prefixed with `@slice@`.
//
//   - pcommon.ValueTypeMap:
//     Represents an OTLP map. The value is serialized to JSON and stored
//     as a string. Keys for this type are prefixed with `@map@`.
type SpanRow struct {
	// --- Span ---
	ID                          string
	TraceID                     string
	TraceState                  string
	ParentSpanID                string
	Name                        string
	Kind                        string
	StartTime                   time.Time
	StatusCode                  string
	StatusMessage               string
	Duration                    int64
	Flags                       uint32
	DroppedAttributesCount      uint32
	DroppedEventsCount          uint32
	DroppedLinksCount           uint32
	Attributes                  Attributes
	EventNames                  []string
	EventTimestamps             []time.Time
	EventAttributes             Attributes2D
	EventDroppedAttributesCount []uint32
	LinkTraceIDs                []string
	LinkSpanIDs                 []string
	LinkTraceStates             []string
	LinkAttributes              Attributes2D
	LinkDroppedAttributesCount  []uint32
	LinkFlags                   []uint32

	// --- Resource ---
	ServiceName        string
	ResourceSchemaURL  string
	ResourceAttributes Attributes

	// --- Scope ---
	ScopeName                   string
	ScopeVersion                string
	ScopeSchemaURL              string
	ScopeDroppedAttributesCount uint32
	ScopeAttributes             Attributes
}

type Attributes struct {
	BoolKeys      []string
	BoolValues    []bool
	DoubleKeys    []string
	DoubleValues  []float64
	IntKeys       []string
	IntValues     []int64
	StrKeys       []string
	StrValues     []string
	ComplexKeys   []string
	ComplexValues []string
}

type Attributes2D struct {
	BoolKeys      [][]string
	BoolValues    [][]bool
	DoubleKeys    [][]string
	DoubleValues  [][]float64
	IntKeys       [][]string
	IntValues     [][]int64
	StrKeys       [][]string
	StrValues     [][]string
	ComplexKeys   [][]string
	ComplexValues [][]string
}

func ScanRow(rows driver.Rows) (*SpanRow, error) {
	var sr SpanRow
	err := rows.Scan(
		&sr.ID,
		&sr.TraceID,
		&sr.TraceState,
		&sr.ParentSpanID,
		&sr.Name,
		&sr.Kind,
		&sr.StartTime,
		&sr.StatusCode,
		&sr.StatusMessage,
		&sr.Duration,
		&sr.Attributes.BoolKeys,
		&sr.Attributes.BoolValues,
		&sr.Attributes.DoubleKeys,
		&sr.Attributes.DoubleValues,
		&sr.Attributes.IntKeys,
		&sr.Attributes.IntValues,
		&sr.Attributes.StrKeys,
		&sr.Attributes.StrValues,
		&sr.Attributes.ComplexKeys,
		&sr.Attributes.ComplexValues,
		&sr.EventNames,
		&sr.EventTimestamps,
		&sr.EventAttributes.BoolKeys,
		&sr.EventAttributes.BoolValues,
		&sr.EventAttributes.DoubleKeys,
		&sr.EventAttributes.DoubleValues,
		&sr.EventAttributes.IntKeys,
		&sr.EventAttributes.IntValues,
		&sr.EventAttributes.StrKeys,
		&sr.EventAttributes.StrValues,
		&sr.EventAttributes.ComplexKeys,
		&sr.EventAttributes.ComplexValues,
		&sr.LinkTraceIDs,
		&sr.LinkSpanIDs,
		&sr.LinkTraceStates,
		&sr.LinkAttributes.BoolKeys,
		&sr.LinkAttributes.BoolValues,
		&sr.LinkAttributes.DoubleKeys,
		&sr.LinkAttributes.DoubleValues,
		&sr.LinkAttributes.IntKeys,
		&sr.LinkAttributes.IntValues,
		&sr.LinkAttributes.StrKeys,
		&sr.LinkAttributes.StrValues,
		&sr.LinkAttributes.ComplexKeys,
		&sr.LinkAttributes.ComplexValues,
		&sr.ServiceName,
		&sr.ResourceAttributes.BoolKeys,
		&sr.ResourceAttributes.BoolValues,
		&sr.ResourceAttributes.DoubleKeys,
		&sr.ResourceAttributes.DoubleValues,
		&sr.ResourceAttributes.IntKeys,
		&sr.ResourceAttributes.IntValues,
		&sr.ResourceAttributes.StrKeys,
		&sr.ResourceAttributes.StrValues,
		&sr.ResourceAttributes.ComplexKeys,
		&sr.ResourceAttributes.ComplexValues,
		&sr.ScopeName,
		&sr.ScopeVersion,
		&sr.ScopeAttributes.BoolKeys,
		&sr.ScopeAttributes.BoolValues,
		&sr.ScopeAttributes.DoubleKeys,
		&sr.ScopeAttributes.DoubleValues,
		&sr.ScopeAttributes.IntKeys,
		&sr.ScopeAttributes.IntValues,
		&sr.ScopeAttributes.StrKeys,
		&sr.ScopeAttributes.StrValues,
		&sr.ScopeAttributes.ComplexKeys,
		&sr.ScopeAttributes.ComplexValues,
		&sr.Flags,
		&sr.DroppedAttributesCount,
		&sr.DroppedEventsCount,
		&sr.DroppedLinksCount,
		&sr.EventDroppedAttributesCount,
		&sr.LinkDroppedAttributesCount,
		&sr.LinkFlags,
		&sr.ResourceSchemaURL,
		&sr.ScopeSchemaURL,
		&sr.ScopeDroppedAttributesCount,
	)
	if err != nil {
		return nil, err
	}
	return &sr, nil
}
