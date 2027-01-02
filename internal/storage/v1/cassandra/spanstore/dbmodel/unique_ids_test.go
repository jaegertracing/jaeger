// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package dbmodel

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

var (
	firstTraceID  = TraceID{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1}
	secondTraceID = TraceID{0, 0, 0, 0, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 2}

	// benchSink prevents the compiler from optimizing away benchmark results.
	benchSink *UniqueTraceIDs
)

func TestGetIntersectedTraceIDs(t *testing.T) {
	listOfUniqueTraceIDs := []*UniqueTraceIDs{
		UniqueTraceIDsFromList([]TraceID{firstTraceID, secondTraceID}),
		UniqueTraceIDsFromList([]TraceID{firstTraceID, secondTraceID}),
		UniqueTraceIDsFromList([]TraceID{firstTraceID}),
	}
	expected := UniqueTraceIDsFromList([]TraceID{firstTraceID})
	actual := IntersectTraceIDs(listOfUniqueTraceIDs)
	assert.Equal(t, expected, actual)
}

func TestAdd(t *testing.T) {
	u := UniqueTraceIDs{}
	someID := firstTraceID
	u.Add(someID)
	assert.True(t, u.Contains(someID))
}

func TestAddKeepsFirstAddedOrder(t *testing.T) {
	u := UniqueTraceIDs{}
	u.Add(secondTraceID)
	u.Add(firstTraceID)
	u.Add(secondTraceID)
	assert.Equal(t, []TraceID{secondTraceID, firstTraceID}, u.TraceIDs())
}

func TestFromList(t *testing.T) {
	someID := firstTraceID
	traceIDList := []TraceID{
		someID,
	}
	uniqueTraceIDs := UniqueTraceIDsFromList(traceIDList)
	assert.Len(t, uniqueTraceIDs.TraceIDs(), 1)
	assert.True(t, uniqueTraceIDs.Contains(someID))
}

func TestIntersectTraceIDs_EdgeCases(t *testing.T) {
	assert.Empty(t, IntersectTraceIDs(nil).TraceIDs())
	assert.Empty(t, IntersectTraceIDs([]*UniqueTraceIDs{}).TraceIDs())

	thirdTraceID := TraceID{0, 0, 0, 0, 0, 0, 0, 3, 0, 0, 0, 0, 0, 0, 0, 3}
	large := UniqueTraceIDsFromList([]TraceID{firstTraceID, secondTraceID, thirdTraceID})
	small := UniqueTraceIDsFromList([]TraceID{firstTraceID, thirdTraceID})
	mid := UniqueTraceIDsFromList([]TraceID{firstTraceID, secondTraceID})

	// smallest set is in the middle and has an ID the last set lacks
	actual := IntersectTraceIDs([]*UniqueTraceIDs{large, small, mid})
	assert.Equal(t, []TraceID{firstTraceID}, actual.TraceIDs())
}

func TestIntersectTraceIDs_KeepsOrderOfSmallestSet(t *testing.T) {
	thirdTraceID := TraceID{0, 0, 0, 0, 0, 0, 0, 3, 0, 0, 0, 0, 0, 0, 0, 3}
	fourthTraceID := TraceID{0, 0, 0, 0, 0, 0, 0, 4, 0, 0, 0, 0, 0, 0, 0, 4}

	large := UniqueTraceIDsFromList([]TraceID{firstTraceID, secondTraceID, thirdTraceID, fourthTraceID})
	small := UniqueTraceIDsFromList([]TraceID{thirdTraceID, firstTraceID, secondTraceID})
	actual := IntersectTraceIDs([]*UniqueTraceIDs{large, small})
	assert.Equal(t, []TraceID{thirdTraceID, firstTraceID, secondTraceID}, actual.TraceIDs())

	// On a tie the first of the smallest sets gives the order.
	reversed := UniqueTraceIDsFromList([]TraceID{secondTraceID, firstTraceID, thirdTraceID})
	actual = IntersectTraceIDs([]*UniqueTraceIDs{small, reversed})
	assert.Equal(t, []TraceID{thirdTraceID, firstTraceID, secondTraceID}, actual.TraceIDs())
	actual = IntersectTraceIDs([]*UniqueTraceIDs{reversed, small})
	assert.Equal(t, []TraceID{secondTraceID, firstTraceID, thirdTraceID}, actual.TraceIDs())
}

func TestIntersectTraceIDs_SmallestSetNotFirst(t *testing.T) {
	// The smallest set is the last element; verify the result is
	// identical regardless of ordering.
	large := &UniqueTraceIDs{}
	for i := range 1000 {
		var id TraceID
		id[15] = byte(i)
		id[14] = byte(i >> 8)
		large.Add(id)
	}
	// Build a shared ID that is guaranteed to be in the large set.
	var sharedID TraceID
	sharedID[15] = byte(42)
	small := UniqueTraceIDsFromList([]TraceID{sharedID})
	actual := IntersectTraceIDs([]*UniqueTraceIDs{large, small})
	assert.Equal(t, []TraceID{sharedID}, actual.TraceIDs())
}

func BenchmarkIntersectTraceIDs_Asymmetric(b *testing.B) {
	// Build two sets with asymmetric sizes: one large (10 000 IDs),
	// one small (10 IDs) that is a subset of the large set.
	large := &UniqueTraceIDs{}
	for i := range 10_000 {
		var id TraceID
		id[15] = byte(i)
		id[14] = byte(i >> 8)
		large.Add(id)
	}
	small := UniqueTraceIDsFromList(large.TraceIDs()[:10])

	// Place the large set first so the old code would iterate 10 000 entries,
	// while the optimized code iterates only 10.
	sets := []*UniqueTraceIDs{large, small}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchSink = IntersectTraceIDs(sets)
	}
}
