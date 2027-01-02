// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package metricstore

import (
	"regexp"
	"slices"
)

// DimensionNameRegex limits the names of dimensions to OTel-style attribute identifiers.
var DimensionNameRegex = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*$`)

// Dimension declares an attribute that the SPM API can filter on via
// BaseQueryParameters.Filters. Dimensions are pre-configured by the operator.
// Free-form/arbitrary tag filtering is intentionally not supported.
type Dimension struct {
	// Name is the OTel attribute name (e.g. "deployment.environment"). For Prometheus it
	// is declared in the "dimensions" config of the spanmetrics connector as well, and its
	// dots are converted to underscores when constructing PromQL label selectors.
	Name string `json:"name" mapstructure:"name"`
	// DisplayName is the user-facing label shown in the UI dropdown.
	// Readers default it to Name when it is not configured.
	DisplayName string `json:"displayName,omitempty" mapstructure:"display_name"`
	// Values is the closed set of allowed values shown in the UI dropdown
	// and enforced by the API. With Prometheus it may be empty, which means that the UI
	// may render a free-text input; the API will still validate values against a small
	// set of PromQL-safe characters server-side. Elasticsearch/OpenSearch requires it.
	Values []string `json:"values,omitempty" mapstructure:"values"`
}

// CloneDimensions returns a deep copy of the dimensions, in which a missing DisplayName is
// set to Name. It returns nil when there are no dimensions.
func CloneDimensions(dimensions []Dimension) []Dimension {
	if len(dimensions) == 0 {
		return nil
	}
	out := slices.Clone(dimensions)
	for i := range out {
		out[i].Values = slices.Clone(out[i].Values)
		if out[i].DisplayName == "" {
			out[i].DisplayName = out[i].Name
		}
	}
	return out
}
