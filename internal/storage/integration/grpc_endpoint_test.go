// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"fmt"
	"net"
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

func TestExternalGRPCCapabilities(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	server := StartNewRemoteMemoryStorage(t, port)
	defer server.Close(t)
	purger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer purger.Close()

	t.Setenv(remoteStorageEndpointEnv, fmt.Sprintf("localhost:%d", port))
	t.Setenv(remoteStorageWriterEndpointEnv, "")
	t.Setenv(purgerEndpointEnv, purger.URL)
	for _, tc := range []struct {
		backend            string
		includesUpperBound bool
	}{
		{backend: "", includesUpperBound: false},
		{backend: "memory", includesUpperBound: true},
	} {
		t.Setenv(remoteStorageBackendEnv, tc.backend)
		s := &GRPCStorageIntegrationTestSuite{}
		s.initialize(t)
		assert.Equal(t, tc.includesUpperBound, s.Capabilities.SearchIncludesUpperBound(), "backend %q", tc.backend)
		s.close(t)
	}
}
