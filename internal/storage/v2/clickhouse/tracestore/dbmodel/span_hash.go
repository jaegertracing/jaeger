// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dbmodel

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"math"
	"time"
)

// SpanHashSize is the length in bytes of the content hash of a SpanRow.
const SpanHashSize = 16

// Hash returns a hash of every field of the row. It identifies a span by its
// content, not by its span ID: OTLP allows two spans of one trace to share a
// span ID (for example the client and the server span of one request), so
// (trace_id, span_id) does not identify a span. Two rows hash the same only
// when they carry the same values in the same order.
//
// The hash is what the spans table uses to collapse a retried write: an
// identical span inserted twice has the same hash, so ReplacingMergeTree keeps
// one row, while spans that differ anywhere are kept apart.
func (sr *SpanRow) Hash() [SpanHashSize]byte {
	h := sha256.New()
	writeString(h, "jaeger-span-row-v1")
	writeString(h, sr.ID)
	writeString(h, sr.TraceID)
	writeString(h, sr.TraceState)
	writeString(h, sr.ParentSpanID)
	writeString(h, sr.Name)
	writeString(h, sr.Kind)
	writeTime(h, sr.StartTime)
	writeString(h, sr.StatusCode)
	writeString(h, sr.StatusMessage)
	writeInt64(h, sr.Duration)
	writeAttributes(h, sr.Attributes)
	writeStrings(h, sr.EventNames)
	writeTimes(h, sr.EventTimestamps)
	writeAttributes2D(h, sr.EventAttributes)
	writeStrings(h, sr.LinkTraceIDs)
	writeStrings(h, sr.LinkSpanIDs)
	writeStrings(h, sr.LinkTraceStates)
	writeAttributes2D(h, sr.LinkAttributes)
	writeString(h, sr.ServiceName)
	writeAttributes(h, sr.ResourceAttributes)
	writeString(h, sr.ScopeName)
	writeString(h, sr.ScopeVersion)
	writeAttributes(h, sr.ScopeAttributes)

	var sum [SpanHashSize]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func writeUint64(h hash.Hash, v uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	_, _ = h.Write(b[:])
}

func writeString(h hash.Hash, v string) {
	writeUint64(h, uint64(len(v)))
	_, _ = h.Write([]byte(v))
}

func writeBool(h hash.Hash, v bool) {
	if v {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
}

func writeInt64(h hash.Hash, v int64) {
	var b [binary.MaxVarintLen64]byte
	n := binary.PutVarint(b[:], v)
	_, _ = h.Write(b[:n])
}

func writeFloat64(h hash.Hash, v float64) {
	writeUint64(h, math.Float64bits(v))
}

func writeTime(h hash.Hash, v time.Time) {
	writeInt64(h, v.UnixNano())
}

func writeStrings(h hash.Hash, v []string) {
	writeUint64(h, uint64(len(v)))
	for _, e := range v {
		writeString(h, e)
	}
}

func writeBools(h hash.Hash, v []bool) {
	writeUint64(h, uint64(len(v)))
	for _, e := range v {
		writeBool(h, e)
	}
}

func writeInt64s(h hash.Hash, v []int64) {
	writeUint64(h, uint64(len(v)))
	for _, e := range v {
		writeInt64(h, e)
	}
}

func writeFloat64s(h hash.Hash, v []float64) {
	writeUint64(h, uint64(len(v)))
	for _, e := range v {
		writeFloat64(h, e)
	}
}

func writeTimes(h hash.Hash, v []time.Time) {
	writeUint64(h, uint64(len(v)))
	for _, e := range v {
		writeTime(h, e)
	}
}

func writeAttributes(h hash.Hash, a Attributes) {
	writeStrings(h, a.BoolKeys)
	writeBools(h, a.BoolValues)
	writeStrings(h, a.DoubleKeys)
	writeFloat64s(h, a.DoubleValues)
	writeStrings(h, a.IntKeys)
	writeInt64s(h, a.IntValues)
	writeStrings(h, a.StrKeys)
	writeStrings(h, a.StrValues)
	writeStrings(h, a.ComplexKeys)
	writeStrings(h, a.ComplexValues)
}

func writeAttributes2D(h hash.Hash, a Attributes2D) {
	writeStringSlices(h, a.BoolKeys)
	writeBoolSlices(h, a.BoolValues)
	writeStringSlices(h, a.DoubleKeys)
	writeFloat64Slices(h, a.DoubleValues)
	writeStringSlices(h, a.IntKeys)
	writeInt64Slices(h, a.IntValues)
	writeStringSlices(h, a.StrKeys)
	writeStringSlices(h, a.StrValues)
	writeStringSlices(h, a.ComplexKeys)
	writeStringSlices(h, a.ComplexValues)
}

func writeStringSlices(h hash.Hash, v [][]string) {
	writeUint64(h, uint64(len(v)))
	for _, e := range v {
		writeStrings(h, e)
	}
}

func writeBoolSlices(h hash.Hash, v [][]bool) {
	writeUint64(h, uint64(len(v)))
	for _, e := range v {
		writeBools(h, e)
	}
}

func writeInt64Slices(h hash.Hash, v [][]int64) {
	writeUint64(h, uint64(len(v)))
	for _, e := range v {
		writeInt64s(h, e)
	}
}

func writeFloat64Slices(h hash.Hash, v [][]float64) {
	writeUint64(h, uint64(len(v)))
	for _, e := range v {
		writeFloat64s(h, e)
	}
}
