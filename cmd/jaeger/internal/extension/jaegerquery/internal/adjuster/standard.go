// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package adjuster

import (
	"time"
)

// StandardAdjusters returns a list of adjusters applied by the query service
// before returning the data to the API clients.
func StandardAdjusters(maxClockSkewAdjust time.Duration) []Adjuster {
	return []Adjuster{
		SortCollections(),
		// DeduplicateSpans depends on SortCollections running first.
		// It must also run before DeduplicateClientServerSpanIDs: the latter gives each
		// copy of a shared-ID server span a different new ID, which hides the duplicate.
		DeduplicateSpans(),
		DeduplicateClientServerSpanIDs(),
		CorrectClockSkew(maxClockSkewAdjust),
		NormalizeIPAttributes(),
		MoveLibraryAttributes(),
		RemoveEmptySpanLinks(),
	}
}
