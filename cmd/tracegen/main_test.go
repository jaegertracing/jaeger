// Copyright (c) 2018 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/testutils"
	"github.com/jaegertracing/jaeger/internal/tracegen"
)

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}

func TestCreateTracersDebugSampling(t *testing.T) {
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")

	tests := []struct {
		name        string
		debug       bool
		wantSampled bool
	}{
		{name: "debug enabled", debug: true, wantSampled: true},
		{name: "debug disabled", debug: false, wantSampled: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &tracegen.Config{
				Debug:         tt.debug,
				TraceExporter: "stdout",
			}
			tracers, shutdown := createTracers(cfg, zap.NewNop())
			t.Cleanup(func() {
				require.NoError(t, shutdown(context.Background()))
			})
			require.Len(t, tracers, 1)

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
