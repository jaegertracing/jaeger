// Copyright (c) 2022 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/configauth"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/config/configtls"
	"go.opentelemetry.io/collector/extension/extensionauth"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/grpctest"
	"github.com/jaegertracing/jaeger/internal/otlp/traceguard"
	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

var testCertKeyLocation = "../../../internal/config/tlscfg/testdata"

func TestNewServer_CreateStorageErrors(t *testing.T) {
	createServer := func(factory *fakeFactory) (*Server, error) {
		return NewServer(
			context.Background(),
			configgrpc.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint: ":0",
				},
			},
			factory,
			factory,
			tenancy.NewManager(&tenancy.Options{}),
			telemetry.NoopSettings(),
		)
	}

	factory := &fakeFactory{readerErr: errors.New("no reader")}
	_, err := createServer(factory)
	require.ErrorContains(t, err, "no reader")

	factory = &fakeFactory{writerErr: errors.New("no writer")}
	_, err = createServer(factory)
	require.ErrorContains(t, err, "no writer")

	factory = &fakeFactory{depReaderErr: errors.New("no deps")}
	_, err = createServer(factory)
	require.ErrorContains(t, err, "no deps")

	factory = &fakeFactory{}
	s, err := createServer(factory)
	require.NoError(t, err)
	require.NoError(t, s.Start(context.Background()))
	validateGRPCServer(t, s.GRPCAddr())
	require.NoError(t, s.grpcConn.Close())
}

func TestServerOTLPTraceGuardFollowsFeatureGate(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			testutils.SetFeatureGate(t, traceguard.FeatureGate, enabled)
			writer := tracestoremocks.NewWriter(t)
			writes := 1
			if !enabled {
				writes = 2
			}
			writer.On("WriteTraces", mock.Anything, mock.Anything).Return(nil).Times(writes)
			server := startTraceServer(t, configgrpc.ServerConfig{}, writer, tenancy.Options{}, telemetry.NoopSettings())

			require.NoError(t, exportResourceSpans(t, server, traceguard.DefaultMaxResourceSpans))
			err := exportResourceSpans(t, server, traceguard.DefaultMaxResourceSpans+1)
			if enabled {
				require.Equal(t, codes.InvalidArgument, status.Code(err))
				require.ErrorContains(t, err, "OTLP trace request exceeds the resource spans budget")
			} else {
				require.NoError(t, err)
			}
			validateGRPCServer(t, server.GRPCAddr())
		})
	}
}

// The server must authenticate the client and check its tenant before the guard examines the
// request.
func TestServerChecksClientBeforeOTLPTraceGuard(t *testing.T) {
	testutils.SetFeatureGate(t, traceguard.FeatureGate, true)
	authenticatorID := component.MustNewID("rejecting")
	telset := telemetry.NoopSettings()
	telset.Host = traceGuardTestHost{authenticatorID: struct {
		component.StartFunc
		component.ShutdownFunc
		extensionauth.ServerAuthenticateFunc
	}{ServerAuthenticateFunc: func(ctx context.Context, _ map[string][]string) (context.Context, error) {
		return ctx, errors.New("no credentials")
	}}}
	tests := []struct {
		name    string
		cfg     configgrpc.ServerConfig
		tenancy tenancy.Options
		message string
	}{
		{
			name:    "authenticator",
			cfg:     configgrpc.ServerConfig{Auth: configoptional.Some(configauth.Config{AuthenticatorID: authenticatorID})},
			message: "no credentials",
		},
		{
			name:    "tenancy",
			tenancy: tenancy.Options{Enabled: true},
			message: "missing tenant header",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := startTraceServer(t, test.cfg, tracestoremocks.NewWriter(t), test.tenancy, telset)
			err := exportResourceSpans(t, server, traceguard.DefaultMaxResourceSpans+1)
			require.Equal(t, codes.Unauthenticated, status.Code(err))
			require.ErrorContains(t, err, test.message)
		})
	}
}

// traceGuardTestHost is a component.Host that offers the extensions it holds.
type traceGuardTestHost map[component.ID]component.Component

func (h traceGuardTestHost) GetExtensions() map[component.ID]component.Component {
	return h
}

func startTraceServer(
	t *testing.T,
	cfg configgrpc.ServerConfig,
	writer tracestore.Writer,
	tenancyOptions tenancy.Options,
	telset telemetry.Settings,
) *Server {
	cfg.NetAddr.Endpoint = "localhost:0"
	server, err := NewServer(
		t.Context(),
		cfg,
		&fakeFactory{writer: writer},
		&fakeFactory{},
		tenancy.NewManager(&tenancyOptions),
		telset,
	)
	require.NoError(t, err)
	require.NoError(t, server.Start(t.Context()))
	t.Cleanup(func() {
		require.NoError(t, server.Close())
	})
	return server
}

func exportResourceSpans(t *testing.T, server *Server, count int) error {
	conn, err := grpc.NewClient(server.GRPCAddr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	traces := ptrace.NewTraces()
	for range count {
		traces.ResourceSpans().AppendEmpty()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = ptraceotlp.NewGRPCClient(conn).Export(ctx, ptraceotlp.NewExportRequestFromTraces(traces))
	return err
}

func TestServerStart_BadPortErrors(t *testing.T) {
	srv := &Server{
		grpcCfg: configgrpc.ServerConfig{
			NetAddr: confignet.AddrConfig{
				Endpoint: ":-1",
			},
		},
	}
	require.Error(t, srv.Start(context.Background()))
}

type fakeFactory struct {
	reader    tracestore.Reader
	writer    tracestore.Writer
	depReader depstore.Reader

	readerErr    error
	writerErr    error
	depReaderErr error
}

func (f *fakeFactory) CreateTraceReader() (tracestore.Reader, error) {
	if f.readerErr != nil {
		return nil, f.readerErr
	}
	return f.reader, nil
}

func (f *fakeFactory) CreateTraceWriter() (tracestore.Writer, error) {
	if f.writerErr != nil {
		return nil, f.writerErr
	}
	return f.writer, nil
}

func (f *fakeFactory) CreateDependencyReader() (depstore.Reader, error) {
	if f.depReaderErr != nil {
		return nil, f.depReaderErr
	}
	return f.depReader, nil
}

func (*fakeFactory) InitArchiveStorage(*zap.Logger) (spanstore.Reader, spanstore.Writer) {
	return nil, nil
}

func TestNewServer_TLSConfigError(t *testing.T) {
	tlsCfg := configtls.ServerConfig{
		ClientCAFile: "invalid/path",
		Config: configtls.Config{
			CertFile: "invalid/path",
			KeyFile:  "invalid/path",
		},
	}
	telset := telemetry.NoopSettings()
	telset.Logger = zap.NewNop()

	_, err := NewServer(
		context.Background(),
		configgrpc.ServerConfig{
			NetAddr: confignet.AddrConfig{
				Endpoint: ":8081",
			},
			TLS: configoptional.Some(tlsCfg),
		},
		&fakeFactory{},
		&fakeFactory{},
		tenancy.NewManager(&tenancy.Options{}),
		telset,
	)
	assert.ErrorContains(t, err, "failed to load TLS config")
}

var testCases = []struct {
	name              string
	TLS               *configtls.ServerConfig
	clientTLS         *configtls.ClientConfig
	expectError       bool
	expectClientError bool
	expectServerFail  bool
}{
	{
		name: "should pass with insecure connection",
		TLS:  nil,
		clientTLS: &configtls.ClientConfig{
			Insecure: true,
		},
		expectError:       false,
		expectClientError: false,
		expectServerFail:  false,
	},
	{
		name: "should fail with TLS client to untrusted TLS server",
		TLS: &configtls.ServerConfig{
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
		},
		clientTLS: &configtls.ClientConfig{
			ServerName: "example.com",
		},
		expectError:       true,
		expectClientError: true,
		expectServerFail:  false,
	},
	{
		name: "should fail with TLS client to trusted TLS server with incorrect hostname",
		TLS: &configtls.ServerConfig{
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
		},
		clientTLS: &configtls.ClientConfig{
			Config: configtls.Config{
				CAFile: testCertKeyLocation + "/example-CA-cert.pem",
			},
			ServerName: "nonEmpty",
		},
		expectError:       true,
		expectClientError: true,
		expectServerFail:  false,
	},
	{
		name: "should pass with TLS client to trusted TLS server with correct hostname",
		TLS: &configtls.ServerConfig{
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
		},
		clientTLS: &configtls.ClientConfig{
			Config: configtls.Config{
				CAFile: testCertKeyLocation + "/example-CA-cert.pem",
			},
			ServerName: "example.com",
		},
		expectError:       false,
		expectClientError: false,
		expectServerFail:  false,
	},
	{
		name: "should fail with TLS client without cert to trusted TLS server requiring cert",
		TLS: &configtls.ServerConfig{
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
			ClientCAFile: testCertKeyLocation + "/example-CA-cert.pem",
		},
		clientTLS: &configtls.ClientConfig{
			Config: configtls.Config{
				CAFile: testCertKeyLocation + "/example-CA-cert.pem",
			},
			ServerName: "example.com",
		},
		expectError:       false,
		expectServerFail:  false,
		expectClientError: true,
	},
	{
		name: "should pass with TLS client with cert to trusted TLS server requiring cert",
		TLS: &configtls.ServerConfig{
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
			ClientCAFile: testCertKeyLocation + "/example-CA-cert.pem",
		},
		clientTLS: &configtls.ClientConfig{
			Config: configtls.Config{
				CAFile:   testCertKeyLocation + "/example-CA-cert.pem",
				CertFile: testCertKeyLocation + "/example-client-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-client-key.pem",
			},
			ServerName: "example.com",
		},
		expectError:       false,
		expectServerFail:  false,
		expectClientError: false,
	},
	{
		name: "should fail with TLS client without cert to trusted TLS server requiring cert from a different CA",
		TLS: &configtls.ServerConfig{
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
			ClientCAFile: testCertKeyLocation + "/wrong-CA-cert.pem",
		},
		clientTLS: &configtls.ClientConfig{
			Config: configtls.Config{
				CAFile:   testCertKeyLocation + "/example-CA-cert.pem",
				CertFile: testCertKeyLocation + "/example-client-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-client-key.pem",
			},
			ServerName: "example.com",
		},
		expectError:       false,
		expectServerFail:  false,
		expectClientError: true,
	},
}

type grpcClient struct {
	storage.TraceReaderClient

	conn *grpc.ClientConn
}

func newGRPCClient(t *testing.T, addr string, creds credentials.TransportCredentials, tm *tenancy.Manager) *grpcClient {
	dialOpts := []grpc.DialOption{
		grpc.WithUnaryInterceptor(tenancy.NewClientUnaryInterceptor(tm)),
		grpc.WithStreamInterceptor(tenancy.NewClientStreamInterceptor(tm)),
	}
	if creds != nil {
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(creds))
	} else {
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	conn, err := grpc.NewClient(addr, dialOpts...)
	require.NoError(t, err)

	return &grpcClient{
		TraceReaderClient: storage.NewTraceReaderClient(conn),
		conn:              conn,
	}
}

func TestServerGRPCTLS(t *testing.T) {
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			tls := configoptional.None[configtls.ServerConfig]()
			if test.TLS != nil {
				tls = configoptional.Some(*test.TLS)
			}
			serverOptions := configgrpc.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint: ":0",
				},
				TLS: tls,
			}

			reader := new(tracestoremocks.Reader)
			f := &fakeFactory{
				reader: reader,
			}
			expectedServices := []string{"test"}
			reader.On("GetServices", mock.AnythingOfType("*context.valueCtx")).Return(expectedServices, nil)

			tm := tenancy.NewManager(&tenancy.Options{Enabled: true})
			telset := telemetry.NoopSettings()
			telset.Logger = zap.NewNop()
			server, err := NewServer(
				context.Background(),
				serverOptions,
				f,
				f,
				tm,
				telset,
			)
			require.NoError(t, err)
			require.NoError(t, server.Start(context.Background()))

			var clientError error
			var client *grpcClient

			if serverOptions.TLS.HasValue() {
				clientTLSCfg, err0 := test.clientTLS.LoadTLSConfig(context.Background())
				require.NoError(t, err0)
				creds := credentials.NewTLS(clientTLSCfg)
				client = newGRPCClient(t, server.GRPCAddr(), creds, tm)
			} else {
				client = newGRPCClient(t, server.GRPCAddr(), nil, tm)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			ctx = tenancy.WithTenant(ctx, "foo")
			res, clientError := client.GetServices(ctx, &storage.GetServicesRequest{})

			if test.expectClientError {
				require.Error(t, clientError)
			} else {
				require.NoError(t, clientError)
				assert.Equal(t, expectedServices, res.Services)
			}
			require.NoError(t, client.conn.Close())
			server.Close()
		})
	}
}

func TestServerRejectsUnlistedTenantReadsBeforeMemoryStoreAccess(t *testing.T) {
	tenancyOptions := tenancy.Options{Enabled: true, Tenants: []string{"allowed"}}
	factory, err := memory.NewFactory(memory.Configuration{MaxTraces: 10}, telemetry.NoopSettings(), tenancyOptions)
	require.NoError(t, err)

	server, err := NewServer(
		t.Context(),
		configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0"}},
		factory,
		factory,
		tenancy.NewManager(&tenancyOptions),
		telemetry.NoopSettings(),
	)
	require.NoError(t, err)
	require.NoError(t, server.Start(t.Context()))
	t.Cleanup(func() {
		require.NoError(t, server.Close())
	})

	client := newGRPCClient(t, server.GRPCAddr(), nil, tenancy.NewManager(&tenancyOptions))
	t.Cleanup(func() {
		require.NoError(t, client.conn.Close())
	})

	for _, tenant := range []string{"outside-a", "outside-b"} {
		t.Run(tenant, func(t *testing.T) {
			ctx := tenancy.WithTenant(t.Context(), tenant)
			_, err := client.GetServices(ctx, &storage.GetServicesRequest{})
			require.Equal(t, codes.PermissionDenied, status.Code(err))

			stream, err := client.FindTraces(ctx, &storage.FindTracesRequest{})
			require.NoError(t, err)
			_, err = stream.Recv()
			require.Equal(t, codes.PermissionDenied, status.Code(err))
		})
	}
}

func TestServerHandlesPortZero(t *testing.T) {
	zapCore, logs := observer.New(zap.InfoLevel)
	logger := zap.New(zapCore)
	telset := telemetry.NoopSettings()
	telset.Logger = logger
	server, err := NewServer(
		context.Background(),
		configgrpc.ServerConfig{
			NetAddr: confignet.AddrConfig{Endpoint: ":0"},
		},
		&fakeFactory{},
		&fakeFactory{},
		tenancy.NewManager(&tenancy.Options{}),
		telset,
	)
	require.NoError(t, err)

	require.NoError(t, server.Start(context.Background()))

	const line = "Starting GRPC server"
	message := logs.FilterMessage(line)
	require.Equal(t, 1, message.Len(), "Expected '%s' log message, actual logs: %+v", line, logs)

	onlyEntry := message.All()[0]
	hostPort := onlyEntry.ContextMap()["addr"].(string)
	validateGRPCServer(t, hostPort)

	server.Close()
}

func validateGRPCServer(t *testing.T, hostPort string) {
	grpctest.ReflectionServiceValidator{
		HostPort: hostPort,
		ExpectedServices: []string{
			// writer
			"opentelemetry.proto.collector.trace.v1.TraceService",
			// reader
			"jaeger.storage.v2.TraceReader",
			"jaeger.storage.v2.DependencyReader",
			// health
			"grpc.health.v1.Health",
		},
	}.Execute(t)
}
