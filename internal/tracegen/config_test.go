// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracegen

import (
	"context"
	"errors"
	"flag"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

func Test_Run(t *testing.T) {
	logger := zap.NewNop()
	tp := sdktrace.NewTracerProvider()

	tests := []struct {
		name        string
		config      *Config
		expectedErr error
	}{
		{
			name:        "Empty config",
			config:      &Config{},
			expectedErr: errors.New("either `traces` or `duration` must be greater than 0"),
		},
		{
			name: "Non-empty config",
			config: &Config{
				Workers:    2,
				Traces:     10,
				ChildSpans: 5,
				Attributes: 20,
				AttrKeys:   50,
				AttrValues: 100,
			},
			expectedErr: nil,
		},
		{
			name: "Negative traces, positive duration",
			config: &Config{
				Workers:    1,
				Traces:     -7,
				Duration:   7,
				AttrKeys:   97,
				AttrValues: 1000,
			},
			expectedErr: nil,
		},
		{
			name: "Zero workers",
			config: &Config{
				Workers:    0,
				Traces:     10,
				AttrKeys:   97,
				AttrValues: 1000,
			},
			expectedErr: errors.New("`workers` must be greater than 0"),
		},
		{
			name: "Negative workers",
			config: &Config{
				Workers:    -1,
				Traces:     10,
				AttrKeys:   97,
				AttrValues: 1000,
			},
			expectedErr: errors.New("`workers` must be greater than 0"),
		},
		{
			name: "Negative spans",
			config: &Config{
				Workers:    1,
				Traces:     10,
				ChildSpans: -1,
				AttrKeys:   97,
				AttrValues: 1000,
			},
			expectedErr: errors.New("`spans` must be non-negative"),
		},
		{
			name: "Negative attrs",
			config: &Config{
				Workers:    1,
				Traces:     10,
				Attributes: -1,
				AttrKeys:   97,
				AttrValues: 1000,
			},
			expectedErr: errors.New("`attrs` must be non-negative"),
		},
		{
			name: "Zero spans and attrs",
			config: &Config{
				Workers:    1,
				Traces:     1,
				ChildSpans: 0,
				Attributes: 0,
				AttrKeys:   97,
				AttrValues: 1000,
			},
			expectedErr: nil,
		},
		{
			name: "Zero attr-keys",
			config: &Config{
				Workers:    1,
				Traces:     10,
				AttrKeys:   0,
				AttrValues: 1000,
			},
			expectedErr: errors.New("`attr-keys` must be greater than 0"),
		},
		{
			name: "Zero attr-values",
			config: &Config{
				Workers:    1,
				Traces:     10,
				AttrKeys:   97,
				AttrValues: 0,
			},
			expectedErr: errors.New("`attr-values` must be greater than 0"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracers := []trace.Tracer{tp.Tracer("Test-Tracer")}
			err := Run(tt.config, tracers, logger)
			assert.Equal(t, tt.expectedErr, err)
		})
	}
}

func Test_Flags(t *testing.T) {
	fs := &flag.FlagSet{}
	config := &Config{}
	expectedConfig := &Config{
		Workers:       1,
		Traces:        1,
		ChildSpans:    1,
		Attributes:    11,
		AttrKeys:      97,
		AttrValues:    1000,
		Debug:         false,
		Firehose:      false,
		Pause:         1000,
		Duration:      0,
		Service:       "tracegen",
		Services:      1,
		TraceExporter: "otlp-http",
	}

	config.Flags(fs)
	assert.Equal(t, expectedConfig, config)
}

func Test_Run_ServiceDistribution(t *testing.T) {
	tests := []struct {
		name     string
		workers  int
		services int
		traces   int
		expected []int
	}{
		{
			name:     "single worker across four services",
			workers:  1,
			services: 4,
			traces:   4,
			expected: []int{1, 1, 1, 1},
		},
		{
			name:     "four workers one trace each across four services",
			workers:  4,
			services: 4,
			traces:   1,
			expected: []int{1, 1, 1, 1},
		},
		{
			name:     "two workers two traces each across four services",
			workers:  2,
			services: 4,
			traces:   2,
			expected: []int{1, 1, 1, 1},
		},
		{
			name:     "three workers two traces each across four services",
			workers:  3,
			services: 4,
			traces:   2,
			expected: []int{2, 2, 1, 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exporters := make([]*tracetest.InMemoryExporter, tt.services)
			tracers := make([]trace.Tracer, tt.services)
			for i := 0; i < tt.services; i++ {
				exp := tracetest.NewInMemoryExporter()
				tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
				t.Cleanup(func() {
					assert.NoError(t, tp.Shutdown(context.Background()))
				})
				exporters[i] = exp
				tracers[i] = tp.Tracer("tracegen")
			}

			cfg := &Config{
				Workers:    tt.workers,
				Services:   tt.services,
				Traces:     tt.traces,
				ChildSpans: 0,
				Attributes: 0,
				AttrKeys:   1,
				AttrValues: 1,
				Pause:      0,
			}
			require.NoError(t, Run(cfg, tracers, zap.NewNop()))

			counts := make([]int, tt.services)
			for i, exp := range exporters {
				counts[i] = len(exp.GetSpans())
			}
			assert.ElementsMatch(t, tt.expected, counts)
		})
	}
}
