// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"fmt"
	"unicode/utf8"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
)

// maxDimensionNameLength and maxDimensionValueLength are the ignore_above limits of the
// attribute keys and values in the span index mapping. Anything longer is not indexed, so a
// filter on it would miss the attributes stored in the nested form.
const (
	maxDimensionNameLength  = 256
	maxDimensionValueLength = 256
)

// reservedDimensionNames are the attributes that cannot be dimensions: the service name is
// not stored as an attribute, and the metrics queries already select on the other two.
var reservedDimensionNames = []string{"service.name", model.SpanKindKey, errorTag}

// Configuration describes an Elasticsearch/OpenSearch metric backend. It extends the
// configuration shared with the trace backend with the settings that only metrics have.
type Configuration struct {
	config.Configuration `mapstructure:",squash"`
	// ExtraDimensions declares the span and resource attributes that the SPM API accepts as
	// filters. Every dimension has to list its allowed values.
	ExtraDimensions []metricstore.Dimension `mapstructure:"extra_dimensions"`
}

// Validate checks the shared Elasticsearch configuration and the dimensions.
func (c *Configuration) Validate() error {
	if err := c.Configuration.Validate(); err != nil {
		return err
	}
	return c.validateDimensions()
}

func (c *Configuration) validateDimensions() error {
	// Two names that become equal once their dots are replaced share one object field, so a
	// filter on either would match the values of both.
	dotReplacement := c.ResolvedTagsAsFields().DotReplacement
	reserved := make(map[string]string, len(reservedDimensionNames))
	for _, name := range reservedDimensionNames {
		reserved[objectKey(name, dotReplacement)] = name
	}
	seen := make(map[string]string, len(c.ExtraDimensions))
	for i, d := range c.ExtraDimensions {
		if !metricstore.DimensionNameRegex.MatchString(d.Name) {
			return fmt.Errorf("extra_dimensions[%d]: invalid name %q (must match %s)",
				i, d.Name, metricstore.DimensionNameRegex.String())
		}
		// The regex allows ASCII only, so the length in bytes is the number of characters.
		if len(d.Name) > maxDimensionNameLength {
			return fmt.Errorf("extra_dimensions[%d]: name is longer than %d characters", i, maxDimensionNameLength)
		}
		key := objectKey(d.Name, dotReplacement)
		if name, ok := reserved[key]; ok {
			return fmt.Errorf("extra_dimensions[%d]: name %q maps to reserved attribute %q", i, d.Name, name)
		}
		if name, ok := seen[key]; ok {
			return fmt.Errorf("extra_dimensions[%d]: name %q collides with %q (both are stored as %q)", i, d.Name, name, key)
		}
		seen[key] = d.Name
		if len(d.Values) == 0 {
			return fmt.Errorf("extra_dimensions[%d]: name %q has no values; list the allowed ones", i, d.Name)
		}
		for j, value := range d.Values {
			if value == "" {
				return fmt.Errorf("extra_dimensions[%d].values[%d]: empty value", i, j)
			}
			if utf8.RuneCountInString(value) > maxDimensionValueLength {
				return fmt.Errorf("extra_dimensions[%d].values[%d]: value is longer than %d characters", i, j, maxDimensionValueLength)
			}
		}
	}
	return nil
}
