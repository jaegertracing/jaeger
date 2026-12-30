// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2018 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/configtls"

	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
	"github.com/jaegertracing/jaeger/internal/storage/v2/grpc"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
	"github.com/jaegertracing/jaeger/internal/testutils"
	"github.com/jaegertracing/jaeger/ports"
)

const (
	remoteStorageEndpointEnv       = "REMOTE_STORAGE_ENDPOINT"
	remoteStorageWriterEndpointEnv = "REMOTE_STORAGE_WRITER_ENDPOINT"
	remoteStorageBackendEnv        = "REMOTE_STORAGE_BACKEND"
	purgerEndpointEnv              = "PURGER_ENDPOINT"
)

type GRPCStorageIntegrationTestSuite struct {
	StorageIntegration
	factory       *grpc.Factory
	remoteStorage *RemoteMemoryStorage
	external      bool
}

// grpcEndpoints returns the reader and writer endpoints for the gRPC storage client.
// When REMOTE_STORAGE_ENDPOINT is unset, the suite starts its own in-process memory
// server on localhost:17271. When it is set, the suite talks to that external backend
// and does not start the in-process server. REMOTE_STORAGE_WRITER_ENDPOINT overrides
// the write endpoint; otherwise writes use the reader endpoint.
func grpcEndpoints() (reader, writer string, external bool) {
	reader = os.Getenv(remoteStorageEndpointEnv)
	if reader == "" {
		return fmt.Sprintf("localhost:%d", ports.RemoteStorageGRPC), "", false
	}
	writer = os.Getenv(remoteStorageWriterEndpointEnv)
	return reader, writer, true
}

func (s *GRPCStorageIntegrationTestSuite) initialize(t *testing.T) {
	reader, writer, external := grpcEndpoints()
	s.external = external
	if !external {
		s.remoteStorage = StartNewRemoteMemoryStorage(t, ports.RemoteStorageGRPC)
	} else {
		s.remoteStorage = nil
		t.Logf("Using external remote storage reader %s", reader)
		if writer != "" {
			t.Logf("Using external remote storage writer %s", writer)
		}
	}

	cfg := grpc.Config{
		ClientConfig: configgrpc.ClientConfig{
			Endpoint: reader,
			TLS: configtls.ClientConfig{
				Insecure: true,
			},
		},
	}
	if writer != "" {
		cfg.Writer = configgrpc.ClientConfig{
			Endpoint: writer,
			TLS: configtls.ClientConfig{
				Insecure: true,
			},
		}
	}

	f, err := grpc.NewFactory(
		context.Background(),
		cfg,
		telemetry.NoopSettings(),
		tenancy.Options{},
	)
	require.NoError(t, err)
	s.factory = f

	s.TraceWriter, err = f.CreateTraceWriter()
	require.NoError(t, err)
	s.TraceReader, err = f.CreateTraceReader()
	require.NoError(t, err)

	// The remote Memory store computes dependencies from its traces and has no DependencyWriter.
	s.DependencyReader, err = f.CreateDependencyReader()
	require.NoError(t, err)

	var caps capabilities.Capabilities
	if external {
		backend := os.Getenv(remoteStorageBackendEnv)
		switch backend {
		case "":
			caps = capabilities.ExternalGRPC()
		case "memory":
			caps = capabilities.GRPC()
		default:
			require.FailNow(t, "REMOTE_STORAGE_BACKEND must be empty or memory")
		}
	} else {
		caps = capabilities.GRPC()
	}
	s.Capabilities = caps.WithoutTraceSummaries()
	s.CleanUp = s.cleanUp
	if external {
		// Clear data left by an earlier run that stopped before cleanup.
		purgeExternalStorage(t)
	}
}

func (s *GRPCStorageIntegrationTestSuite) close(t *testing.T) {
	if s.factory != nil {
		require.NoError(t, s.factory.Close())
		s.factory = nil
	}
	if s.remoteStorage != nil {
		s.remoteStorage.Close(t)
		s.remoteStorage = nil
	}
}

func (s *GRPCStorageIntegrationTestSuite) cleanUp(t *testing.T) {
	if s.external {
		purgeExternalStorage(t)
		return
	}
	s.close(t)
	s.initialize(t)
}

func purgeExternalStorage(t *testing.T) {
	addr, ok := os.LookupEnv(purgerEndpointEnv)
	require.True(t, ok && addr != "", "PURGER_ENDPOINT must be set to an HTTP URL that purges the external backend when REMOTE_STORAGE_ENDPOINT is set")
	t.Logf("Purging external storage via %s", addr)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, addr, http.NoBody)
	require.NoError(t, err)
	// Use a dedicated transport so idle connections are closed before the leak check.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", string(body))
}

func TestGRPCRemoteStorage(t *testing.T) {
	SkipUnlessEnv(t, StorageGRPC)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	s := &GRPCStorageIntegrationTestSuite{}
	defer s.close(t)
	s.initialize(t)
	s.RunAll(t)
}
