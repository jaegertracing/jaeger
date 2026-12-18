// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package dbmodel

import (
	"bytes"
	"encoding/gob"
	"encoding/hex"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/jaegertracing/jaeger-idl/model/v1"
)

const (
	ChildOf     = "child-of"
	FollowsFrom = "follows-from"

	StringType  = "string"
	BoolType    = "bool"
	Int64Type   = "int64"
	Float64Type = "float64"
	BinaryType  = "binary"
)

// Span is the database representation of a span.
type Span struct {
	TraceID       TraceID
	SpanID        int64
	ParentID      int64 // deprecated
	OperationName string
	Flags         int32
	StartTime     int64 // microseconds since epoch
	Duration      int64 // microseconds
	Tags          []KeyValue
	Logs          []Log
	Refs          []SpanRef
	Process       Process
	ServiceName   string
	SpanHash      int64
}

// Hash implements Hash from Hashable.
func (s Span) Hash(w io.Writer) (err error) {
	sCopy := s
	sCopy.SpanHash = 0
	// The bytes are the same as the output of a new gob.Encoder: the type
	// definitions of Span, then the value.
	e, _ := spanEncoders.Get().(*spanEncoder)
	err = e.enc.Encode(sCopy)
	if err == nil {
		_, err = w.Write(spanGobTypes())
	}
	if err == nil {
		_, err = w.Write(e.buf.Bytes())
	}
	e.buf.Reset()
	spanEncoders.Put(e)
	return err
}

// spanEncoder is a gob encoder that has already sent the type definitions of Span.
type spanEncoder struct {
	buf bytes.Buffer
	enc *gob.Encoder
}

var spanEncoders = sync.Pool{
	New: func() any {
		e := &spanEncoder{}
		e.enc = gob.NewEncoder(&e.buf)
		_ = e.enc.Encode(Span{}) // sends the type definitions
		e.buf.Reset()
		return e
	},
}

// spanGobTypes returns the type definitions of Span that a new gob.Encoder
// sends before the first value.
var spanGobTypes = sync.OnceValue(func() []byte {
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	_ = enc.Encode(Span{})
	first := buf.Len()
	_ = enc.Encode(Span{})
	value := buf.Len() - first
	return bytes.Clone(buf.Bytes()[:first-value])
})

// KeyValue is the UDT representation of a Jaeger KeyValue.
type KeyValue struct {
	Key          string  `cql:"key"`
	ValueType    string  `cql:"value_type"`
	ValueString  string  `cql:"value_string" json:"value_string,omitempty"`
	ValueBool    bool    `cql:"value_bool" json:"value_bool,omitempty"`
	ValueInt64   int64   `cql:"value_long" json:"value_long,omitempty"`     // using more natural column name for Cassandra
	ValueFloat64 float64 `cql:"value_double" json:"value_double,omitempty"` // using more natural column name for Cassandra
	ValueBinary  []byte  `cql:"value_binary" json:"value_binary,omitempty"`
}

func (t *KeyValue) compareValues(that *KeyValue) int {
	switch t.ValueType {
	case StringType:
		return strings.Compare(t.ValueString, that.ValueString)
	case BoolType:
		if t.ValueBool != that.ValueBool {
			if !t.ValueBool {
				return -1
			}
			return 1
		}
	case Int64Type:
		return int(t.ValueInt64 - that.ValueInt64)
	case Float64Type:
		if t.ValueFloat64 != that.ValueFloat64 {
			if t.ValueFloat64 < that.ValueFloat64 {
				return -1
			}
			return 1
		}
	case BinaryType:
		return bytes.Compare(t.ValueBinary, that.ValueBinary)
	default:
		return -1 // theoretical case, not stating them equal but placing the base pointer before other
	}
	return 0
}

func (t *KeyValue) Compare(that any) int {
	if that == nil {
		if t == nil {
			return 0
		}
		return 1
	}
	that1, ok := that.(*KeyValue)
	if !ok {
		that2, ok := that.(KeyValue)
		if !ok {
			return 1
		}
		that1 = &that2
	}
	if that1 == nil {
		if t == nil {
			return 0
		}
		return 1
	} else if t == nil {
		return -1
	}
	if cmp := strings.Compare(t.Key, that1.Key); cmp != 0 {
		return cmp
	}
	if cmp := strings.Compare(t.ValueType, that1.ValueType); cmp != 0 {
		return cmp
	}
	return t.compareValues(that1)
}

func (t *KeyValue) Equal(that any) bool {
	return t.Compare(that) == 0
}

func (t *KeyValue) AsString() string {
	switch t.ValueType {
	case StringType:
		return t.ValueString
	case BoolType:
		if t.ValueBool {
			return "true"
		}
		return "false"
	case Int64Type:
		return strconv.FormatInt(t.ValueInt64, 10)
	case Float64Type:
		return strconv.FormatFloat(t.ValueFloat64, 'g', 10, 64)
	case BinaryType:
		return hex.EncodeToString(t.ValueBinary)
	default:
		return "unknown type " + t.ValueType
	}
}

func SortKVs(kvs []KeyValue) {
	slices.SortFunc(kvs, func(a, b KeyValue) int {
		return a.Compare(b)
	})
}

func compareKVs(a, b []KeyValue) int {
	if lenComp := len(a) - len(b); lenComp != 0 {
		return lenComp
	}
	return slices.CompareFunc(a, b, func(a KeyValue, b KeyValue) int {
		return a.Compare(b)
	})
}

func SortLogs(logs []Log) {
	for _, log := range logs {
		SortKVs(log.Fields)
	}
	slices.SortFunc(logs, func(a, b Log) int {
		if timeComp := compareInt64(a.Timestamp, b.Timestamp); timeComp != 0 {
			return timeComp
		}
		return compareKVs(a.Fields, b.Fields)
	})
}

func SortSpanRefs(spanRefs []SpanRef) {
	slices.SortFunc(spanRefs, func(a, b SpanRef) int {
		if traceIDComp := bytes.Compare(a.TraceID[:], b.TraceID[:]); traceIDComp != 0 {
			return traceIDComp
		}
		if spanIDComp := compareInt64(a.SpanID, b.SpanID); spanIDComp != 0 {
			return spanIDComp
		}
		return strings.Compare(a.RefType, b.RefType)
	})
}

func compareInt64(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// Log is the UDT representation of a Jaeger Log.
type Log struct {
	Timestamp int64      `cql:"ts"` // microseconds since epoch
	Fields    []KeyValue `cql:"fields"`
}

// SpanRef is the UDT representation of a Jaeger Span Reference.
type SpanRef struct {
	RefType string  `cql:"ref_type"`
	TraceID TraceID `cql:"trace_id"`
	SpanID  int64   `cql:"span_id"`
}

// Process is the UDT representation of a Jaeger Process.
type Process struct {
	ServiceName string     `cql:"service_name"`
	Tags        []KeyValue `cql:"tags"`
}

// TagInsertion contains the items necessary to insert a tag for a given span
type TagInsertion struct {
	ServiceName string
	TagKey      string
	TagValue    string
}

func (t TagInsertion) String() string {
	const uniqueTagDelimiter = ":"
	var buffer bytes.Buffer
	buffer.WriteString(t.ServiceName)
	buffer.WriteString(uniqueTagDelimiter)
	buffer.WriteString(t.TagKey)
	buffer.WriteString(uniqueTagDelimiter)
	buffer.WriteString(t.TagValue)
	return buffer.String()
}

// Trace is a collection of spans with the same trace ID.
type Trace struct {
	Spans []Span
}

func GetSpanKind(ds *Span) string {
	for _, tag := range ds.Tags {
		if tag.Key == model.SpanKindKey {
			return tag.ValueString
		}
	}
	return ""
}
