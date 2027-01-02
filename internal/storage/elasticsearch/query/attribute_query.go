// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package query

// These fields hold the attributes of a span document. An attribute is stored either as a
// field of an object, whose name is the attribute key with its dots replaced, or as a
// key/value entry of a nested array.
const (
	ObjectTagsField        = "tag"
	ObjectProcessTagsField = "process.tag"
	NestedTagsField        = "tags"
	NestedProcessTagsField = "process.tags"
	NestedLogFieldsField   = "logs.fields"
	TagKeyField            = "key"
	TagValueField          = "value"
)

// AttributeLocations lists the fields of a span document to search for an attribute. Both
// forms are searched because which of the two the write path produced depends on the
// tags-as-fields setting in force when the span was indexed, and that setting can change
// over the life of an index.
type AttributeLocations struct {
	Object []string
	Nested []string
}

// SpanAndResourceAttributes returns the locations of the span and resource attributes. It
// leaves out the attributes of span events.
func SpanAndResourceAttributes() AttributeLocations {
	return AttributeLocations{
		Object: []string{ObjectTagsField, ObjectProcessTagsField},
		Nested: []string{NestedTagsField, NestedProcessTagsField},
	}
}

// ValueMatch builds the query matching a value held in one Elasticsearch field. An
// attribute lives in several fields at once, so the comparison is chosen once and then
// applied to each of them.
type ValueMatch func(field string) Query

// TermMatch matches a value exactly.
func TermMatch(value string) ValueMatch {
	return func(field string) Query { return NewTermQuery(field, value) }
}

// NewAttributeQuery matches an attribute in any of the given locations. The key is the
// attribute key as the nested form stores it, and objectKey is the same key with its dots
// replaced, as the object form stores it.
func NewAttributeQuery(locations AttributeLocations, key, objectKey string, match ValueMatch) Query {
	queries := make([]Query, 0, len(locations.Object)+len(locations.Nested))
	for _, field := range locations.Object {
		queries = append(queries, match(field+"."+objectKey))
	}
	for _, path := range locations.Nested {
		queries = append(queries, NewNestedQuery(path, NewBoolQuery().Must(
			NewTermQuery(path+"."+TagKeyField, key),
			match(path+"."+TagValueField),
		)))
	}
	return AnyOf(queries)
}

// AnyOf matches a document that at least one of the queries matches. It returns a single
// query as it is, because a bool query around it would mean the same thing.
func AnyOf(queries []Query) Query {
	if len(queries) == 1 {
		return queries[0]
	}
	return NewBoolQuery().Should(queries...)
}
