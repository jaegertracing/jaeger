// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package promcfg

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/asaskevich/govalidator"
	"go.opentelemetry.io/collector/config/configtls"

	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
)

// dimensionNameRegex limits dimension names to OTel-style attribute identifiers.
// After dot→underscore conversion, the result also satisfies the Prometheus
// label-name regex `^[A-Za-z_][A-Za-z0-9_]*$`.
var dimensionNameRegex = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*$`)

// Configuration describes the options to customize the storage behavior.
type Configuration struct {
	ServerURL      string        `valid:"required" mapstructure:"endpoint"`
	ConnectTimeout time.Duration `mapstructure:"connect_timeout"`
	// TLS contains the TLS configuration for the connection to the Prometheus clusters.
	TLS configtls.ClientConfig `mapstructure:"tls"`

	TokenFilePath            string `mapstructure:"token_file_path"`
	TokenOverrideFromContext bool   `mapstructure:"token_override_from_context"`

	MetricNamespace string `mapstructure:"metric_namespace"`
	// LatencyUnit is the unit of the span metrics latency histogram stored in
	// Prometheus, "ms" (default) or "s". The reader reports it as the unit of the
	// latency values it returns, whatever NormalizeDuration is. With
	// NormalizeDuration it also selects the metric name suffix. Set it to "s"
	// when the span metrics are recorded in seconds.
	LatencyUnit       string `mapstructure:"latency_unit"`
	NormalizeCalls    bool   `mapstructure:"normalize_calls"`
	NormalizeDuration bool   `mapstructure:"normalize_duration"`
	// ExtraQueryParams is used to provide extra parameters to be appended
	// to the URL of queries going out to the metrics backend.
	ExtraQueryParams map[string]string `mapstructure:"extra_query_parameters"`
	// ExtraDimensions declares a fixed, pre-configured set of additional
	// Prometheus labels that the SPM API will accept as filters and inject
	// into PromQL queries. Names must match dimensions declared in the
	// spanmetrics connector config (so the labels exist on the stored time
	// series). Stored label names must use underscore translation: dots in
	// dimension names become underscores in selectors. Preserved dotted labels
	// are not supported. Attributes discarded during aggregation cannot be filtered.
	ExtraDimensions []metricstore.Dimension `mapstructure:"extra_dimensions" valid:"-"`
}

func (c *Configuration) Validate() error {
	if _, err := govalidator.ValidateStruct(c); err != nil {
		return err
	}
	if u := c.LatencyUnit; u != "" && u != metricstore.UnitMilliseconds && u != metricstore.UnitSeconds {
		return fmt.Errorf(`latency_unit must be "ms" or "s", not %q`, u)
	}
	seen := make(map[string]struct{}, len(c.ExtraDimensions))
	for i, d := range c.ExtraDimensions {
		if !dimensionNameRegex.MatchString(d.Name) {
			return fmt.Errorf("extra_dimensions[%d]: invalid name %q (must match %s)",
				i, d.Name, dimensionNameRegex.String())
		}
		label := strings.ReplaceAll(d.Name, ".", "_")
		switch label {
		case "service_name", "span_kind", "status_code", "span_name", "job", "instance", "le", "__name__":
			return fmt.Errorf("extra_dimensions[%d]: name %q maps to reserved label %q", i, d.Name, label)
		}
		// Exporter sanitization can collapse underscores or prefix a leading one.
		// Restrict names so dot-to-underscore translation matches either mode.
		if strings.Contains(label, "__") || strings.HasPrefix(label, "_") || strings.HasSuffix(label, "_") {
			return fmt.Errorf("extra_dimensions[%d]: invalid name %q (leading, trailing, or repeated dots/underscores are not supported)", i, d.Name)
		}
		if _, dup := seen[label]; dup {
			return fmt.Errorf("extra_dimensions[%d]: duplicate name %q after translation to %q", i, d.Name, label)
		}
		seen[label] = struct{}{}
		for j, value := range d.Values {
			if value == "" {
				return fmt.Errorf("extra_dimensions[%d].values[%d]: empty value", i, j)
			}
		}
	}
	return nil
}
