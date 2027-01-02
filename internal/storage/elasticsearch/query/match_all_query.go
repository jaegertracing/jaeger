// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package query

// MatchAllQuery matches every document. It renders to {"match_all": {}}.
type MatchAllQuery struct{}

// NewMatchAllQuery creates a MatchAllQuery.
func NewMatchAllQuery() *MatchAllQuery {
	return &MatchAllQuery{}
}

func (*MatchAllQuery) Source() (any, error) {
	return map[string]any{"match_all": map[string]any{}}, nil
}
