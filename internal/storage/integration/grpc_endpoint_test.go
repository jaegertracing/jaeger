// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/ports"
)

func TestGRPCEndpointsDefaultToInProcessServer(t *testing.T) {
	t.Setenv(remoteStorageEndpointEnv, "")
	t.Setenv(remoteStorageWriterEndpointEnv, "localhost:9999")
	reader, writer, external := grpcEndpoints()
	assert.False(t, external)
	assert.Equal(t, fmt.Sprintf("localhost:%d", ports.RemoteStorageGRPC), reader)
	assert.Empty(t, writer)
}

func TestGRPCEndpointsUseExternalReader(t *testing.T) {
	t.Setenv(remoteStorageEndpointEnv, "storage.example:17271")
	t.Setenv(remoteStorageWriterEndpointEnv, "")
	reader, writer, external := grpcEndpoints()
	assert.True(t, external)
	assert.Equal(t, "storage.example:17271", reader)
	assert.Empty(t, writer)
}

func TestGRPCEndpointsUseSeparateWriter(t *testing.T) {
	t.Setenv(remoteStorageEndpointEnv, "reader.example:17271")
	t.Setenv(remoteStorageWriterEndpointEnv, "writer.example:4316")
	reader, writer, external := grpcEndpoints()
	assert.True(t, external)
	assert.Equal(t, "reader.example:17271", reader)
	assert.Equal(t, "writer.example:4316", writer)
}

func TestPurgeExternalStoragePostsToPurger(t *testing.T) {
	var method string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Setenv(purgerEndpointEnv, srv.URL)
	purgeExternalStorage(t)
	require.Equal(t, http.MethodPost, method)
}
