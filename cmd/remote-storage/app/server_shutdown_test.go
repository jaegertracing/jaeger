// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// blockingWriter holds every write until release is closed or, unless
// ignoreCancel is set, the request is canceled.
type blockingWriter struct {
	started      chan struct{}
	release      chan struct{}
	ignoreCancel bool
}

func (w blockingWriter) WriteTraces(ctx context.Context, _ ptrace.Traces) error {
	close(w.started)
	if w.ignoreCancel {
		ctx = context.WithoutCancel(ctx)
	}
	select {
	case <-w.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type blockingFactory struct {
	*memory.Factory
	writer blockingWriter
}

func (f blockingFactory) CreateTraceWriter() (tracestore.Writer, error) {
	return f.writer, nil
}

// startServerWithPendingWrite starts a server and returns it once a write is in
// progress, together with the channel that receives the result of that write.
func startServerWithPendingWrite(t *testing.T, ignoreCancel bool) (*Server, blockingWriter, <-chan error) {
	telset := telemetry.NoopSettings()
	memoryFactory, err := memory.NewFactory(memory.Configuration{MaxTraces: 10}, telset, tenancy.Options{})
	require.NoError(t, err)
	factory := blockingFactory{
		Factory: memoryFactory,
		writer: blockingWriter{
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			ignoreCancel: ignoreCancel,
		},
	}

	server, err := NewServer(t.Context(), configgrpc.ServerConfig{
		NetAddr: confignet.AddrConfig{Endpoint: "localhost:0", Transport: confignet.TransportTypeTCP},
	}, factory, factory, tenancy.NewManager(&tenancy.Options{}), telset)
	require.NoError(t, err)
	require.NoError(t, server.Start(t.Context()))

	conn, err := grpc.NewClient(server.GRPCAddr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })

	result := make(chan error, 1)
	go func() {
		_, err := ptraceotlp.NewGRPCClient(conn).Export(
			context.WithoutCancel(t.Context()),
			ptraceotlp.NewExportRequestFromTraces(ptrace.NewTraces()),
		)
		result <- err
	}()
	<-factory.writer.started
	return server, factory.writer, result
}

// shutdownBound is how long a test waits for Close before giving up. It is far
// above any timeout used here, so that a slow runner does not cause a failure.
const shutdownBound = 5 * time.Second

// closeAndTime calls Close and returns how long it took, failing the test if it
// does not return within shutdownBound.
func closeAndTime(t *testing.T, server *Server) time.Duration {
	t.Helper()
	start := time.Now()
	closed := make(chan error, 1)
	go func() { closed <- server.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(shutdownBound):
		t.Fatal("Close did not return in bounded time")
	}
	return time.Since(start)
}

func TestServerCloseWaitsForInFlightWrite(t *testing.T) {
	server, writer, result := startServerWithPendingWrite(t, false)

	closed := make(chan error, 1)
	go func() { closed <- server.Close() }()

	// The listener closes once the server has started to stop.
	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", server.GRPCAddr())
		if err != nil {
			return true
		}
		assert.NoError(t, conn.Close())
		return false
	}, shutdownBound, 10*time.Millisecond)

	// Close must keep waiting for the write, which has not been released yet.
	select {
	case err := <-closed:
		t.Fatalf("Close returned while a write was in flight: %v", err)
	case err := <-result:
		t.Fatalf("the write ended before it was released: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(writer.release)

	require.NoError(t, <-result)
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(shutdownBound):
		t.Fatal("Close did not return after the write was released")
	}
}

func TestServerCloseStopsAfterTimeout(t *testing.T) {
	server, _, result := startServerWithPendingWrite(t, false)
	server.shutdownTimeout = 200 * time.Millisecond

	elapsed := closeAndTime(t, server)
	assert.GreaterOrEqual(t, elapsed, server.shutdownTimeout, "Close returned before the timeout")
	assert.Equal(t, codes.Unavailable, status.Code(<-result))
}

func TestServerCloseReturnsWhenWriteIgnoresCancellation(t *testing.T) {
	server, writer, result := startServerWithPendingWrite(t, true)
	t.Cleanup(func() { close(writer.release) })
	server.shutdownTimeout = 200 * time.Millisecond

	elapsed := closeAndTime(t, server)
	assert.GreaterOrEqual(t, elapsed, server.shutdownTimeout, "Close returned before the timeout")
	assert.Equal(t, codes.Unavailable, status.Code(<-result))
}

func TestServerCloseWithoutRequestsDoesNotWait(t *testing.T) {
	telset := telemetry.NoopSettings()
	factory, err := memory.NewFactory(memory.Configuration{MaxTraces: 10}, telset, tenancy.Options{})
	require.NoError(t, err)
	server, err := NewServer(t.Context(), configgrpc.ServerConfig{
		NetAddr: confignet.AddrConfig{Endpoint: "localhost:0", Transport: confignet.TransportTypeTCP},
	}, factory, factory, tenancy.NewManager(&tenancy.Options{}), telset)
	require.NoError(t, err)
	require.NoError(t, server.Start(t.Context()))

	start := time.Now()
	require.NoError(t, server.Close())
	assert.Less(t, time.Since(start), server.shutdownTimeout)
}
