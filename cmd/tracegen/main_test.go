// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func TestTracegenExitCodeOnExportResult(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "tracegen")
	build := exec.Command("go", "build", "-o", binary, ".")
	build.Env = os.Environ()
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build tracegen: %v\n%s", err, out)
	}

	var status atomic.Int32
	status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(int(status.Load()))
	}))
	t.Cleanup(server.Close)

	// Drop inherited OpenTelemetry settings so the parent environment cannot
	// change sampling or redirect exports away from the test server.
	var baseEnv []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "OTEL_") {
			baseEnv = append(baseEnv, kv)
		}
	}

	run := func(code int, extraEnv ...string) (int, string) {
		status.Store(int32(code))
		cmd := exec.Command(binary, "-trace-exporter", "otlp-http", "-traces", "1")
		cmd.Env = append(append([]string{}, baseEnv...), "OTEL_EXPORTER_OTLP_ENDPOINT="+server.URL)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0, string(out)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), string(out)
		}
		t.Fatalf("run tracegen: %v\n%s", err, out)
		return -1, string(out)
	}

	if code, out := run(http.StatusOK); code != 0 {
		t.Fatalf("successful export exit code = %d, want 0\n%s", code, out)
	}
	if code, out := run(http.StatusNotFound); code == 0 {
		t.Fatalf("rejected export exit code = 0, want nonzero\n%s", out)
	}
	// The SDK reports an unsupported sampler and falls back to its default, so
	// spans are still exported and the exit code must stay 0.
	if code, out := run(http.StatusOK, "OTEL_TRACES_SAMPLER=unsupported_sampler"); code != 0 {
		t.Fatalf("unsupported sampler exit code = %d, want 0\n%s", code, out)
	}
}

func TestExportFailuresKeepFirstErrorAndCount(t *testing.T) {
	failures := &exportFailures{}
	require.NoError(t, failures.Err())

	first := errors.New("first export failure")
	failures.record(first)
	require.EqualError(t, failures.Err(), "first export failure")

	failures.record(errors.New("second export failure"))
	failures.record(errors.New("third export failure"))
	require.EqualError(t, failures.Err(), "first export failure (3 failed exports)")
	assert.ErrorIs(t, failures.Err(), first)
}
