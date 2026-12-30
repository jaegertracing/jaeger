// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"maps"
	"slices"
	"strings"
)

const (
	attributeStorageHoistedColumn  attributeStorage = "hoisted_column"
	attributeStorageAttributeGroup attributeStorage = "attribute_group"

	// attributeComparisonsAttribute is the span attribute that lists the attribute
	// comparisons of the statement of the span, one entry per comparison.
	attributeComparisonsAttribute = "clickhouse.attribute_comparisons"

	// maxListedComparisons limits the entries of that span attribute and of the debug line.
	// An in operator has one comparison per element of its list, and the list has no limit.
	maxListedComparisons = 100

	// maxListedKeyBytes limits the key in the entry that lists a comparison, because callers
	// choose the key and its length.
	maxListedKeyBytes = 256
)

// attributeStorage is the place in a row of the spans table where a comparison looks for
// the value of an attribute.
type attributeStorage string

// attributeComparison records how appendComparison wrote one comparison.
type attributeComparison struct {
	attributeComparisonLabels
	// key is the key as the table stores it. A legacy search on a bytes, slice or map value
	// therefore lists the key with the prefix of its type, such as @bytes@name.
	key string
}

// String returns the comparison as one entry of the span attribute and of the debug line.
// The labels are in the order of their names. The key is last because it is the one part
// that may hold a space, and it is cut to maxListedKeyBytes.
func (c attributeComparison) String() string {
	var entry strings.Builder
	tags := c.tags()
	for _, name := range slices.Sorted(maps.Keys(tags)) {
		entry.WriteString(name + "=" + tags[name] + " ")
	}
	entry.WriteString("key=" + truncatedText(c.key, maxListedKeyBytes))
	return entry.String()
}

// listedAttributeComparisons returns the entries of the first maxListedComparisons
// comparisons, for the span attribute and the debug line.
func listedAttributeComparisons(comparisons []attributeComparison) []string {
	listedComparisons := comparisons[:min(len(comparisons), maxListedComparisons)]
	entries := make([]string, 0, len(listedComparisons))
	for _, comparison := range listedComparisons {
		entries = append(entries, comparison.String())
	}
	return entries
}
