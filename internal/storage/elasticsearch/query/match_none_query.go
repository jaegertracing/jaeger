// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package query

// MatchNoneQuery matches no document.
type MatchNoneQuery struct{}

// NewMatchNoneQuery creates a MatchNoneQuery.
func NewMatchNoneQuery() *MatchNoneQuery {
	return &MatchNoneQuery{}
}

func (*MatchNoneQuery) Source() (any, error) {
	return map[string]any{"match_none": map[string]any{}}, nil
}
