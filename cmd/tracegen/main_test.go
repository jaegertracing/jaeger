// Copyright (c) 2018 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/jaegertracing/jaeger/internal/testutils"
	"github.com/jaegertracing/jaeger/internal/tracegen"
)

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}

func TestCreateTracersDebugSampling(t *testing.T) {
	// The debug-disabled case relies on the SDK sampler dropping every span.
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")

	originalEndpoint := flagAdaptiveSamplingEndpoint
	t.Cleanup(func() {
		flagAdaptiveSamplingEndpoint = originalEndpoint
	})

	tests := []struct {
		name             string
		debug            bool
		adaptiveEndpoint string
		wantSampled      bool
	}{
		{name: "debug enabled", debug: true, wantSampled: true},
		{name: "debug disabled", debug: false, wantSampled: false},
		{
			name:             "debug overrides adaptive sampling",
			debug:            true,
			adaptiveEndpoint: "http://127.0.0.1:0/api/sampling",
			wantSampled:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flagAdaptiveSamplingEndpoint = tt.adaptiveEndpoint
			core, logs := observer.New(zap.InfoLevel)
			cfg := &tracegen.Config{
				Debug:         tt.debug,
				TraceExporter: "stdout",
			}
			tracers, shutdown := createTracers(cfg, zap.New(core))
			t.Cleanup(func() {
				require.NoError(t, shutdown(context.Background()))
			})
			require.Len(t, tracers, 1)
			assert.Empty(t, logs.FilterMessageSnippet("using adaptive sampling URL").All())

			tracer := tracers[0]
			ctx, root := tracer.Start(t.Context(), "root")
			_, child := tracer.Start(ctx, "child")
			child.End()
			root.End()

			assert.Equal(t, tt.wantSampled, root.SpanContext().IsSampled(), "root span")
			assert.Equal(t, tt.wantSampled, child.SpanContext().IsSampled(), "child span")
		})
	}
}
