// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
)

func TestConfigurationValidate(t *testing.T) {
	values := []string{"a"}
	tests := []struct {
		name           string
		dotReplacement string
		dimensions     []metricstore.Dimension
		wantErr        string
	}{
		{name: "no dimensions"},
		{
			name: "valid",
			dimensions: []metricstore.Dimension{
				{Name: "deployment.environment", Values: []string{"prod", strings.Repeat("é", 256)}},
				{Name: "deployment_environment", Values: values},
			},
		},
		{
			name:       "empty name",
			dimensions: []metricstore.Dimension{{Values: values}},
			wantErr:    `extra_dimensions[0]: invalid name ""`,
		},
		{
			name:       "longest name that the index keeps",
			dimensions: []metricstore.Dimension{{Name: strings.Repeat("a", 256), Values: values}},
		},
		{
			name:       "name that the index ignores",
			dimensions: []metricstore.Dimension{{Name: strings.Repeat("a", 257), Values: values}},
			wantErr:    "extra_dimensions[0]: name is longer than 256 characters",
		},
		{
			name:       "name with a disallowed character",
			dimensions: []metricstore.Dimension{{Name: "a:b", Values: values}},
			wantErr:    `invalid name "a:b"`,
		},
		{
			name:       "service name",
			dimensions: []metricstore.Dimension{{Name: "service.name", Values: values}},
			wantErr:    `reserved attribute "service.name"`,
		},
		{
			name:       "error",
			dimensions: []metricstore.Dimension{{Name: "error", Values: values}},
			wantErr:    `reserved attribute "error"`,
		},
		{
			name:           "span kind after dot replacement",
			dotReplacement: "_",
			dimensions:     []metricstore.Dimension{{Name: "span_kind", Values: values}},
			wantErr:        `name "span_kind" maps to reserved attribute "span.kind"`,
		},
		{
			name:       "duplicate",
			dimensions: []metricstore.Dimension{{Name: "a", Values: values}, {Name: "a", Values: values}},
			wantErr:    `extra_dimensions[1]: name "a" collides with "a"`,
		},
		{
			name:           "collision after dot replacement",
			dotReplacement: "_",
			dimensions:     []metricstore.Dimension{{Name: "k8s.cluster", Values: values}, {Name: "k8s_cluster", Values: values}},
			wantErr:        `name "k8s_cluster" collides with "k8s.cluster"`,
		},
		{
			name:       "no values",
			dimensions: []metricstore.Dimension{{Name: "a"}},
			wantErr:    `name "a" has no values`,
		},
		{
			name:       "empty value",
			dimensions: []metricstore.Dimension{{Name: "a", Values: []string{"x", ""}}},
			wantErr:    "extra_dimensions[0].values[1]: empty value",
		},
		{
			name:       "value that the index ignores",
			dimensions: []metricstore.Dimension{{Name: "a", Values: []string{strings.Repeat("x", 257)}}},
			wantErr:    "longer than 256 characters",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newTestFactoryConfig("http://localhost:9200")
			cfg.Indices.Spans.Tags.DotReplacement = "@"
			if tt.dotReplacement != "" {
				cfg.Indices.Spans.Tags.DotReplacement = tt.dotReplacement
			}
			cfg.ExtraDimensions = tt.dimensions
			err := cfg.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
