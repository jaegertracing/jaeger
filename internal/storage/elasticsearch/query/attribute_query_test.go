// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package query

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewAttributeQuery(t *testing.T) {
	tests := []struct {
		name      string
		locations AttributeLocations
		want      string
	}{
		{
			name:      "span and resource attributes",
			locations: SpanAndResourceAttributes(),
			want: `{"bool":{"should":[
				{"term":{"tag.a@b":"x.y"}},
				{"term":{"process.tag.a@b":"x.y"}},
				{"nested":{"path":"tags","query":{"bool":{"must":[
					{"term":{"tags.key":"a.b"}},{"term":{"tags.value":"x.y"}}]}}}},
				{"nested":{"path":"process.tags","query":{"bool":{"must":[
					{"term":{"process.tags.key":"a.b"}},{"term":{"process.tags.value":"x.y"}}]}}}}
			]}}`,
		},
		{
			name:      "a single object location is not wrapped",
			locations: AttributeLocations{Object: []string{ObjectTagsField}},
			want:      `{"term":{"tag.a@b":"x.y"}}`,
		},
		{
			name:      "a single nested location is not wrapped",
			locations: AttributeLocations{Nested: []string{NestedLogFieldsField}},
			want: `{"nested":{"path":"logs.fields","query":{"bool":{"must":[
				{"term":{"logs.fields.key":"a.b"}},{"term":{"logs.fields.value":"x.y"}}]}}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src, err := NewAttributeQuery(tt.locations, "a.b", "a@b", TermMatch("x.y")).Source()
			require.NoError(t, err)
			b, err := json.Marshal(src)
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(b))
		})
	}
}
