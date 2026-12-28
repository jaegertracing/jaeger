// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
)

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

	run := func(code int) (int, string) {
		status.Store(int32(code))
		cmd := exec.Command(binary, "-trace-exporter", "otlp-http", "-traces", "1")
		cmd.Env = append(os.Environ(), "OTEL_EXPORTER_OTLP_ENDPOINT="+server.URL)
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
}
