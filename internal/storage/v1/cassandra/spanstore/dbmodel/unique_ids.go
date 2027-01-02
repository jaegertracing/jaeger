// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package dbmodel

// UniqueTraceIDs is a set of unique dbmodel TraceIDs that keeps them in the order
// they were first added. The index queries return their rows newest first, so this
// order is what lets a search keep the most recent traces.
type UniqueTraceIDs struct {
	traceIDs []TraceID
	set      map[TraceID]struct{}
}

// UniqueTraceIDsFromList Takes a list of traceIDs and returns the unique set
func UniqueTraceIDsFromList(traceIDs []TraceID) *UniqueTraceIDs {
	uniqueTraceIDs := &UniqueTraceIDs{}
	for _, traceID := range traceIDs {
		uniqueTraceIDs.Add(traceID)
	}
	return uniqueTraceIDs
}

// Add adds a traceID after the ones already in the set, unless the set has it.
func (u *UniqueTraceIDs) Add(traceID TraceID) {
	if u.Contains(traceID) {
		return
	}
	if u.set == nil {
		u.set = make(map[TraceID]struct{})
	}
	u.set[traceID] = struct{}{}
	u.traceIDs = append(u.traceIDs, traceID)
}

// Contains reports whether the set has traceID.
func (u *UniqueTraceIDs) Contains(traceID TraceID) bool {
	_, ok := u.set[traceID]
	return ok
}

// TraceIDs returns the trace IDs in the order they were first added.
func (u *UniqueTraceIDs) TraceIDs() []TraceID {
	return u.traceIDs
}

// IntersectTraceIDs takes a list of UniqueTraceIDs and intersects them. The result
// keeps the order of the smallest set (the first of them on a tie).
func IntersectTraceIDs(uniqueTraceIdsList []*UniqueTraceIDs) *UniqueTraceIDs {
	if len(uniqueTraceIdsList) == 0 {
		return &UniqueTraceIDs{}
	}

	// Find the smallest set to iterate over, as the intersection
	// can never be larger than the smallest input set.
	smallest := uniqueTraceIdsList[0]
	for _, s := range uniqueTraceIdsList[1:] {
		if len(s.TraceIDs()) < len(smallest.TraceIDs()) {
			smallest = s
		}
	}

	retMe := &UniqueTraceIDs{}
	for _, traceID := range smallest.TraceIDs() {
		keyExistsInAll := true
		for _, otherTraceIds := range uniqueTraceIdsList {
			if !otherTraceIds.Contains(traceID) {
				keyExistsInAll = false
				break
			}
		}
		if keyExistsInAll {
			retMe.Add(traceID)
		}
	}
	return retMe
}
