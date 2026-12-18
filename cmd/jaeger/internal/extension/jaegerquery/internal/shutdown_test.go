// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/confignet"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap/zaptest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	depsmocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

// blockingServer is a query server whose GetServices call blocks until release
// is closed, so a test can hold a request in flight while shutting down.
type blockingServer struct {
	*Server
	started     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func newBlockingServer(t *testing.T) *blockingServer {
	t.Helper()

	traceReader := &tracestoremocks.Reader{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	traceReader.On("GetServices", mock.Anything).
		Run(func(mock.Arguments) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		}).
		Return([]string{"test"}, nil)

	qs := querysvc.NewQueryService(traceReader, &depsmocks.Reader{}, querysvc.QueryServiceOptions{})
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	server, err := NewServer(context.Background(), qs, nil,
		&QueryOptions{
			HTTP: confighttp.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  "127.0.0.1:0",
					Transport: confignet.TransportTypeTCP,
				},
			},
			GRPC: configgrpc.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  "127.0.0.1:0",
					Transport: confignet.TransportTypeTCP,
				},
			},
		},
		noBackendCaps, noopTenancyMgr(), telset)
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))

	bs := &blockingServer{
		Server:  server,
		started: started,
		release: release,
	}
	t.Cleanup(func() {
		bs.releaseAll()
		_ = bs.Close()
	})
	return bs
}

func (bs *blockingServer) releaseAll() {
	bs.releaseOnce.Do(func() {
		close(bs.release)
	})
}

func (bs *blockingServer) waitForRequest(t *testing.T) {
	t.Helper()
	select {
	case <-bs.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for request to reach storage")
	}
}

func (bs *blockingServer) startHTTPRequest(t *testing.T) <-chan error {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + bs.HTTPAddr() + "/api/v3/services")
		if err != nil {
			result <- err
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			result <- fmt.Errorf("unexpected status code %d", resp.StatusCode)
			return
		}
		result <- nil
	}()
	return result
}

func (bs *blockingServer) startGRPCRequest(t *testing.T) <-chan error {
	t.Helper()
	conn, err := grpc.NewClient(bs.GRPCAddr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
	})
	client := api_v2.NewQueryServiceClient(conn)

	result := make(chan error, 1)
	go func() {
		_, err := client.GetServices(context.Background(), &api_v2.GetServicesRequest{})
		result <- err
	}()
	return result
}

// TestServerShutdownDrainsInFlightRequests verifies that Shutdown lets active
// HTTP and gRPC requests finish before the servers stop.
func TestServerShutdownDrainsInFlightRequests(t *testing.T) {
	t.Run("HTTP", func(t *testing.T) {
		bs := newBlockingServer(t)
		result := bs.startHTTPRequest(t)
		bs.waitForRequest(t)

		shutdown := make(chan error, 1)
		go func() {
			shutdown <- bs.Shutdown(context.Background())
		}()

		select {
		case err := <-result:
			t.Fatalf("in-flight HTTP request was aborted by shutdown: %v", err)
		case <-time.After(100 * time.Millisecond):
		}

		bs.releaseAll()
		require.NoError(t, <-result)
		require.NoError(t, <-shutdown)
	})

	t.Run("gRPC", func(t *testing.T) {
		bs := newBlockingServer(t)
		result := bs.startGRPCRequest(t)
		bs.waitForRequest(t)

		shutdown := make(chan error, 1)
		go func() {
			shutdown <- bs.Shutdown(context.Background())
		}()

		select {
		case err := <-result:
			t.Fatalf("in-flight gRPC request was aborted by shutdown: %v", err)
		case <-time.After(100 * time.Millisecond):
		}

		bs.releaseAll()
		require.NoError(t, <-result)
		require.NoError(t, <-shutdown)
	})
}

// TestServerShutdownQuiescesGRPCWhileHTTPDrains verifies that gRPC stops
// accepting new RPCs as soon as shutdown begins, even while an HTTP request is
// still draining.
func TestServerShutdownQuiescesGRPCWhileHTTPDrains(t *testing.T) {
	bs := newBlockingServer(t)
	httpResult := bs.startHTTPRequest(t)
	bs.waitForRequest(t)

	shutdown := make(chan error, 1)
	go func() {
		shutdown <- bs.Shutdown(context.Background())
	}()

	// Let Shutdown start draining HTTP before attempting a new gRPC request.
	time.Sleep(100 * time.Millisecond)
	rpcResult := bs.startGRPCRequest(t)

	var rpcErr error
	rpcRejected := false
	select {
	case rpcErr = <-rpcResult:
		rpcRejected = true
	case <-time.After(time.Second):
	}

	bs.releaseAll()
	require.NoError(t, <-httpResult)
	require.NoError(t, <-shutdown)

	if !rpcRejected {
		require.NoError(t, <-rpcResult)
		t.Fatal("new gRPC request was accepted while HTTP was draining")
	}
	require.Error(t, rpcErr, "new gRPC request should be rejected once shutdown starts")
}

// TestServerShutdownForceClosesWhenContextExpires verifies that Shutdown
// stops waiting once the context expires and forcefully closes the servers.
func TestServerShutdownForceClosesWhenContextExpires(t *testing.T) {
	bs := newBlockingServer(t)
	result := bs.startHTTPRequest(t)
	bs.waitForRequest(t)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	err := bs.Shutdown(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	select {
	case <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the forcefully closed request to return")
	}

	bs.releaseAll()
}
