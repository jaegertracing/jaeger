// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package query

// NestedQuery runs an inner query against a nested-field path. It renders to
// {"nested": {"path": path, "query": <inner>}}, optionally with
// "ignore_unmapped": true when the caller sets it via IgnoreUnmapped.
type NestedQuery struct {
	path           string
	query          Query
	ignoreUnmapped *bool
}

// NewNestedQuery creates a NestedQuery over path running the given inner query.
// Callers that may query an index without a nested mapping at path MUST chain
// .IgnoreUnmapped(true) to avoid HTTP 400 errors from Elasticsearch/OpenSearch;
// see IgnoreUnmapped for details.
func NewNestedQuery(path string, query Query) *NestedQuery {
	return &NestedQuery{path: path, query: query}
}

// IgnoreUnmapped sets whether Elasticsearch/OpenSearch should silently return
// no hits (instead of HTTP 400) when the nested path has no mapping in the index.
// Set this to true at any call site that may query an index without a nested
// mapping at the given path — for example, an index created with
// tags-as-fields.all=true, which has no nested mapping at "tags" or
// "process.tags".
func (q *NestedQuery) IgnoreUnmapped(v bool) *NestedQuery {
	q.ignoreUnmapped = &v
	return q
}

func (q *NestedQuery) Source() (any, error) {
	inner, err := q.query.Source()
	if err != nil {
		return nil, err
	}
	innerMap := map[string]any{
		"path":  q.path,
		"query": inner,
	}
	if q.ignoreUnmapped != nil {
		innerMap["ignore_unmapped"] = *q.ignoreUnmapped
	}
	return map[string]any{"nested": innerMap}, nil
}
