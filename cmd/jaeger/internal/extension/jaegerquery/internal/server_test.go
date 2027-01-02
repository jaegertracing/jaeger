// Copyright (c) 2019,2020 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/configauth"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/config/configopaque"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/config/configtls"
	"go.opentelemetry.io/collector/pdata/ptrace"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	traceapi "go.opentelemetry.io/otel/trace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/jaegerai"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/grpctest"
	"github.com/jaegertracing/jaeger/internal/headerforwarding"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	depsmocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

var testCertKeyLocation = "../../../../../../internal/config/tlscfg/testdata"

// findTraceSummariesQueryString is a well-formed search request against the api_v3 HTTP
// gateway, used by the tests below that exercise TLS and tenancy plumbing
// through the real HTTP server rather than the search behavior itself.
const findTraceSummariesQueryString = "/api/v3/trace-summaries?query.serviceName=service" +
	"&query.startTimeMin=1970-01-01T00:00:00Z&query.startTimeMax=1970-01-02T00:00:00Z"

func initTelSet(logger *zap.Logger, tracerProvider traceapi.TracerProvider) telemetry.Settings {
	telset := telemetry.NoopSettings()
	telset.Logger = logger
	telset.TracerProvider = tracerProvider
	return telset
}

// noBackendCaps stands in for the extension's provider in tests that do not care
// what the UI is offered.
var noBackendCaps BackendCapabilityProvider = func(*http.Request) BackendCapabilities { return BackendCapabilities{} }

// noopTenancyMgr returns a manager with multi-tenancy disabled.
func noopTenancyMgr() *tenancy.Manager {
	return tenancy.NewManager(&tenancy.Options{})
}

func TestServerError(t *testing.T) {
	srv := &Server{
		queryOptions: &QueryOptions{
			HTTP: confighttp.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  ":-1",
					Transport: confignet.TransportTypeTCP,
				},
			},
		},
	}
	require.Error(t, srv.Start(context.Background()))
}

func TestCreateTLSServerSinglePortError(t *testing.T) {
	// When TLS is enabled, and the host-port of both servers are the same, this leads to error, as TLS-enabled server is required to run on dedicated port.
	tlsCfg := configtls.ServerConfig{
		ClientCAFile: testCertKeyLocation + "/example-CA-cert.pem",
		Config: configtls.Config{
			CertFile: testCertKeyLocation + "/example-server-cert.pem",
			KeyFile:  testCertKeyLocation + "/example-server-key.pem",
		},
	}
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	_, err := NewServer(context.Background(), &querysvc.QueryService{}, nil,
		&QueryOptions{
			RequestTimeout: DefaultRequestTimeout,
			HTTP: confighttp.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  ":8080",
					Transport: confignet.TransportTypeTCP,
				},
				TLS: configoptional.Some(tlsCfg),
			},
			GRPC: configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":8080", Transport: confignet.TransportTypeTCP}, TLS: configoptional.Some(tlsCfg)},
		},
		noBackendCaps, noopTenancyMgr(), telset)
	require.Error(t, err)
}

func TestCreateTLSGrpcServerError(t *testing.T) {
	tlsCfg := configtls.ServerConfig{
		ClientCAFile: "invalid/path",
		Config: configtls.Config{
			CertFile: "invalid/path",
			KeyFile:  "invalid/path",
		},
	}
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	_, err := NewServer(context.Background(), &querysvc.QueryService{}, nil,
		&QueryOptions{
			RequestTimeout: DefaultRequestTimeout,
			HTTP: confighttp.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  ":8080",
					Transport: confignet.TransportTypeTCP,
				},
			},
			GRPC: configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":8081", Transport: confignet.TransportTypeTCP}, TLS: configoptional.Some(tlsCfg)},
		},
		noBackendCaps, noopTenancyMgr(), telset)
	require.Error(t, err)
}

func TestStartTLSHttpServerError(t *testing.T) {
	tlsCfg := configtls.ServerConfig{
		ClientCAFile: "invalid/path",
		Config: configtls.Config{
			CertFile: "invalid/path",
			KeyFile:  "invalid/path",
		},
	}
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	s, err := NewServer(context.Background(), &querysvc.QueryService{}, nil,
		&QueryOptions{
			RequestTimeout: DefaultRequestTimeout,
			HTTP: confighttp.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  ":8080",
					Transport: confignet.TransportTypeTCP,
				},
				TLS: configoptional.Some(tlsCfg),
			},
			GRPC: configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":8081", Transport: confignet.TransportTypeTCP}},
		},
		noBackendCaps, noopTenancyMgr(), telset)
	require.NoError(t, err)
	require.Error(t, s.Start(context.Background()))
	t.Cleanup(func() {
		require.NoError(t, s.Close())
	})
}

var testCases = []struct {
	name              string
	TLS               *configtls.ServerConfig
	HTTPTLSEnabled    bool
	GRPCTLSEnabled    bool
	clientTLS         configtls.ClientConfig
	expectClientError bool
	expectServerFail  bool
}{
	{
		// this is a cross test for the "dedicated ports" use case without TLS
		name:           "Should pass with insecure connection",
		HTTPTLSEnabled: false,
		GRPCTLSEnabled: false,
		clientTLS: configtls.ClientConfig{
			Insecure: true,
		},
		expectClientError: false,
		expectServerFail:  false,
	},
	{
		name:           "should fail with TLS client to untrusted TLS server",
		HTTPTLSEnabled: true,
		GRPCTLSEnabled: true,
		TLS: &configtls.ServerConfig{
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
		},
		clientTLS: configtls.ClientConfig{
			Insecure:   true,
			ServerName: "example.com",
		},
		expectClientError: true,
		expectServerFail:  false,
	},
	{
		name:           "should fail with TLS client to trusted TLS server with incorrect hostname",
		HTTPTLSEnabled: true,
		GRPCTLSEnabled: true,
		TLS: &configtls.ServerConfig{
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
		},
		clientTLS: configtls.ClientConfig{
			Insecure:   false,
			ServerName: "nonEmpty",
			Config: configtls.Config{
				CAFile: testCertKeyLocation + "/example-CA-cert.pem",
			},
		},
		expectClientError: true,
		expectServerFail:  false,
	},
	{
		name:           "should pass with TLS client to trusted TLS server with correct hostname",
		HTTPTLSEnabled: true,
		GRPCTLSEnabled: true,
		TLS: &configtls.ServerConfig{
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
		},
		clientTLS: configtls.ClientConfig{
			Insecure:   false,
			ServerName: "example.com",
			Config: configtls.Config{
				CAFile: testCertKeyLocation + "/example-CA-cert.pem",
			},
		},
		expectClientError: false,
		expectServerFail:  false,
	},
	{
		name:           "should fail with TLS client without cert to trusted TLS server requiring cert",
		HTTPTLSEnabled: true,
		GRPCTLSEnabled: true,
		TLS: &configtls.ServerConfig{
			ClientCAFile: testCertKeyLocation + "/example-CA-cert.pem",
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
		},
		clientTLS: configtls.ClientConfig{
			Insecure:   false,
			ServerName: "example.com",
			Config: configtls.Config{
				CAFile: testCertKeyLocation + "/example-CA-cert.pem",
			},
		},
		expectServerFail:  false,
		expectClientError: true,
	},
	{
		name:           "should pass with TLS client with cert to trusted TLS server requiring cert",
		HTTPTLSEnabled: true,
		GRPCTLSEnabled: true,
		TLS: &configtls.ServerConfig{
			ClientCAFile: testCertKeyLocation + "/example-CA-cert.pem",
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
		},
		clientTLS: configtls.ClientConfig{
			Insecure:   false,
			ServerName: "example.com",
			Config: configtls.Config{
				CAFile:   testCertKeyLocation + "/example-CA-cert.pem",
				CertFile: testCertKeyLocation + "/example-client-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-client-key.pem",
			},
		},
		expectServerFail:  false,
		expectClientError: false,
	},
	{
		name:           "should fail with TLS client without cert to trusted TLS server requiring cert from a different CA",
		HTTPTLSEnabled: true,
		GRPCTLSEnabled: true,
		TLS: &configtls.ServerConfig{
			ClientCAFile: testCertKeyLocation + "/wrong-CA-cert.pem", // NB: wrong CA
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
		},

		clientTLS: configtls.ClientConfig{
			Insecure:   false,
			ServerName: "example.com",
			Config: configtls.Config{
				CAFile:   testCertKeyLocation + "/example-CA-cert.pem",
				CertFile: testCertKeyLocation + "/example-client-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-client-key.pem",
			},
		},
		expectServerFail:  false,
		expectClientError: true,
	},
	{
		name:           "should pass with TLS client with cert to trusted TLS HTTP server requiring cert and insecure GRPC server",
		HTTPTLSEnabled: true,
		GRPCTLSEnabled: false,
		TLS: &configtls.ServerConfig{
			ClientCAFile: testCertKeyLocation + "/example-CA-cert.pem",
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
		},
		clientTLS: configtls.ClientConfig{
			Insecure:   false,
			ServerName: "example.com",
			Config: configtls.Config{
				CAFile:   testCertKeyLocation + "/example-CA-cert.pem",
				CertFile: testCertKeyLocation + "/example-client-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-client-key.pem",
			},
		},
		expectServerFail:  false,
		expectClientError: false,
	},
	{
		name:           "should pass with TLS client with cert to trusted GRPC TLS server requiring cert and insecure HTTP server",
		HTTPTLSEnabled: false,
		GRPCTLSEnabled: true,
		TLS: &configtls.ServerConfig{
			ClientCAFile: testCertKeyLocation + "/example-CA-cert.pem",
			Config: configtls.Config{
				CertFile: testCertKeyLocation + "/example-server-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-server-key.pem",
			},
		},
		clientTLS: configtls.ClientConfig{
			Insecure:   false,
			ServerName: "example.com",
			Config: configtls.Config{
				CAFile:   testCertKeyLocation + "/example-CA-cert.pem",
				CertFile: testCertKeyLocation + "/example-client-cert.pem",
				KeyFile:  testCertKeyLocation + "/example-client-key.pem",
			},
		},
		expectServerFail:  false,
		expectClientError: false,
	},
}

type fakeQueryService struct {
	qs               *querysvc.QueryService
	traceReader      *tracestoremocks.Reader
	dependencyReader *depsmocks.Reader
	expectedServices []string
}

func makeQuerySvc() *fakeQueryService {
	traceReader := &tracestoremocks.Reader{}
	dependencyReader := &depsmocks.Reader{}
	expectedServices := []string{"test"}
	traceReader.On("GetServices", mock.Anything).Return(expectedServices, nil)
	// Serving index.html asks what to inject into the capability blob.
	traceReader.On("SearchCapabilities", mock.Anything).
		Return(tracestore.SearchCapabilities{}, nil).Maybe()
	qs := querysvc.NewQueryService(traceReader, dependencyReader, querysvc.QueryServiceOptions{})
	return &fakeQueryService{
		qs:               qs,
		traceReader:      traceReader,
		dependencyReader: dependencyReader,
		expectedServices: expectedServices,
	}
}

// mockTraceSummarySearch expects one search for trace summaries, which finds one trace.
func mockTraceSummarySearch(reader *tracestoremocks.Reader) {
	reader.On("FindTraceSummaries", mock.Anything, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{
				Results: []tracestore.TraceSummary{{TraceID: v1adapter.FromV1TraceID(mockTraceID)}},
			}, nil)
		})).Once()
}

func makeMockPTrace() ptrace.Traces {
	trace := ptrace.NewTraces()
	resources := trace.ResourceSpans().AppendEmpty()
	resources.Resource().Attributes().PutStr("service.name", "service")
	scopes := resources.ScopeSpans().AppendEmpty()

	span1 := scopes.Spans().AppendEmpty()
	span1.SetTraceID(v1adapter.FromV1TraceID(model.NewTraceID(0, 0x123456abc)))
	span1.SetSpanID(v1adapter.FromV1SpanID(model.NewSpanID(1)))

	span2 := scopes.Spans().AppendEmpty()
	span2.SetTraceID(v1adapter.FromV1TraceID(model.NewTraceID(0, 0x123456abc)))
	span2.SetSpanID(v1adapter.FromV1SpanID(model.NewSpanID(2)))

	return trace
}

func optionalFromPtr[T any](ptr *T) configoptional.Optional[T] {
	if ptr == nil {
		return configoptional.None[T]()
	}
	return configoptional.Some(*ptr)
}

func TestServerHTTPTLS(t *testing.T) {
	testlen := len(testCases)

	tests := make([]struct {
		name              string
		TLS               *configtls.ServerConfig
		HTTPTLSEnabled    bool
		GRPCTLSEnabled    bool
		clientTLS         configtls.ClientConfig
		expectClientError bool
		expectServerFail  bool
	}, testlen)
	copy(tests, testCases)

	tests[testlen-1].clientTLS = configtls.ClientConfig{Insecure: true}
	tests[testlen-1].name = "Should pass with insecure HTTP Client and insecure HTTP server with secure GRPC Server"
	tests[testlen-1].TLS = nil

	var disabledTLSCfg *configtls.ServerConfig
	enabledTLSCfg := &configtls.ServerConfig{
		ClientCAFile: testCertKeyLocation + "/example-CA-cert.pem",
		Config: configtls.Config{
			CertFile: testCertKeyLocation + "/example-server-cert.pem",
			KeyFile:  testCertKeyLocation + "/example-server-key.pem",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tlsGrpc := disabledTLSCfg
			if test.GRPCTLSEnabled {
				tlsGrpc = enabledTLSCfg
			}
			serverOptions := &QueryOptions{
				RequestTimeout:         DefaultRequestTimeout,
				BearerTokenPropagation: true,
				HTTP: confighttp.ServerConfig{
					NetAddr: confignet.AddrConfig{
						Endpoint:  ":0",
						Transport: confignet.TransportTypeTCP,
					},
					TLS: optionalFromPtr(test.TLS),
				},
				GRPC: configgrpc.ServerConfig{
					NetAddr: confignet.AddrConfig{
						Endpoint:  ":0",
						Transport: confignet.TransportTypeTCP,
					},
					TLS: optionalFromPtr(tlsGrpc),
				},
			}
			logger := zaptest.NewLogger(t)
			telset := initTelSet(logger, nooptrace.NewTracerProvider())
			querySvc := makeQuerySvc()

			server, err := NewServer(context.Background(), querySvc.qs, nil,
				serverOptions, noBackendCaps, noopTenancyMgr(), telset)
			require.NoError(t, err)
			require.NoError(t, server.Start(context.Background()))
			t.Cleanup(func() {
				require.NoError(t, server.Close())
			})

			if test.HTTPTLSEnabled {
				clientTLSCfg, err := test.clientTLS.LoadTLSConfig(context.Background())
				require.NoError(t, err)
				client := &http.Client{
					Transport: &http.Transport{
						TLSClientConfig: clientTLSCfg,
					},
				}
				mockTraceSummarySearch(querySvc.traceReader)
				queryString := findTraceSummariesQueryString
				req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://%s/%s", server.HTTPAddr(), queryString), http.NoBody)
				require.NoError(t, err)
				req.Header.Add("Accept", "application/json")

				resp, err := client.Do(req)
				t.Cleanup(func() {
					if err == nil {
						resp.Body.Close()
					}
				})

				if test.expectClientError {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
					require.Equal(t, http.StatusOK, resp.StatusCode)
				}
			}
		})
	}
}

func newGRPCClientWithTLS(t *testing.T, addr string, creds credentials.TransportCredentials) *grpcClient {
	var conn *grpc.ClientConn
	var err error

	if creds != nil {
		conn, err = grpc.NewClient(addr, grpc.WithTransportCredentials(creds))
	} else {
		conn, err = grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	require.NoError(t, err)
	return &grpcClient{
		QueryServiceClient: api_v2.NewQueryServiceClient(conn),
		conn:               conn,
	}
}

func TestServerGRPCTLS(t *testing.T) {
	serveAPIV2QueryService(t)
	testlen := len(testCases)

	tests := make([]struct {
		name              string
		TLS               *configtls.ServerConfig
		HTTPTLSEnabled    bool
		GRPCTLSEnabled    bool
		clientTLS         configtls.ClientConfig
		expectClientError bool
		expectServerFail  bool
	}, testlen)
	copy(tests, testCases)
	tests[testlen-2].clientTLS = configtls.ClientConfig{Insecure: false}
	tests[testlen-2].name = "should pass with insecure GRPC Client and insecure GRPC server with secure HTTP Server"
	tests[testlen-2].TLS = nil

	var disabledTLSCfg *configtls.ServerConfig
	enabledTLSCfg := &configtls.ServerConfig{
		ClientCAFile: testCertKeyLocation + "/example-CA-cert.pem",
		Config: configtls.Config{
			CertFile: testCertKeyLocation + "/example-server-cert.pem",
			KeyFile:  testCertKeyLocation + "/example-server-key.pem",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tlsHttp := disabledTLSCfg
			if test.HTTPTLSEnabled {
				tlsHttp = enabledTLSCfg
			}
			serverOptions := &QueryOptions{
				RequestTimeout:         DefaultRequestTimeout,
				BearerTokenPropagation: true,
				HTTP: confighttp.ServerConfig{
					NetAddr: confignet.AddrConfig{
						Endpoint:  ":0",
						Transport: confignet.TransportTypeTCP,
					},
					TLS: optionalFromPtr(tlsHttp),
				},
				GRPC: configgrpc.ServerConfig{
					NetAddr: confignet.AddrConfig{
						Endpoint:  ":0",
						Transport: confignet.TransportTypeTCP,
					},
					TLS: optionalFromPtr(test.TLS),
				},
			}
			logger := zaptest.NewLogger(t)

			querySvc := makeQuerySvc()
			telset := initTelSet(logger, nooptrace.NewTracerProvider())
			server, err := NewServer(context.Background(), querySvc.qs,
				nil, serverOptions, noBackendCaps, noopTenancyMgr(),
				telset)
			require.NoError(t, err)
			require.NoError(t, server.Start(context.Background()))
			t.Cleanup(func() {
				require.NoError(t, server.Close())
			})

			var client *grpcClient
			if serverOptions.GRPC.TLS.HasValue() {
				clientTLSCfg, err0 := test.clientTLS.LoadTLSConfig(context.Background())
				require.NoError(t, err0)
				creds := credentials.NewTLS(clientTLSCfg)
				client = newGRPCClientWithTLS(t, server.GRPCAddr(), creds)
			} else {
				client = newGRPCClientWithTLS(t, server.GRPCAddr(), nil)
			}
			t.Cleanup(func() {
				require.NoError(t, client.conn.Close())
			})

			// using generous timeout since grpc.NewClient no longer does a handshake.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			logger.Info("calling client.GetServices()")
			res, clientError := client.GetServices(ctx, &api_v2.GetServicesRequest{})
			logger.Info("returned from GetServices()")

			if test.expectClientError {
				require.Error(t, clientError)
			} else {
				require.NoError(t, clientError)
				assert.Equal(t, querySvc.expectedServices, res.Services)
			}
		})
	}
}

func TestServerBadHostPort(t *testing.T) {
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	_, err := NewServer(context.Background(), &querysvc.QueryService{}, nil,
		&QueryOptions{
			RequestTimeout:         DefaultRequestTimeout,
			BearerTokenPropagation: true,
			HTTP: confighttp.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  "8080", // bad string, not :port
					Transport: confignet.TransportTypeTCP,
				},
			},
			GRPC: configgrpc.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  "127.0.0.1:8081",
					Transport: confignet.TransportTypeTCP,
				},
			},
		},
		noBackendCaps, noopTenancyMgr(),
		telset)
	require.Error(t, err)

	_, err = NewServer(context.Background(), &querysvc.QueryService{}, nil,
		&QueryOptions{
			RequestTimeout:         DefaultRequestTimeout,
			BearerTokenPropagation: true,
			HTTP: confighttp.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  "127.0.0.1:8081",
					Transport: confignet.TransportTypeTCP,
				},
			},
			GRPC: configgrpc.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  "9123", // bad string, not :port
					Transport: confignet.TransportTypeTCP,
				},
			},
		},
		noBackendCaps, noopTenancyMgr(),
		telset)

	require.Error(t, err)
}

func TestServerInUseHostPort(t *testing.T) {
	const availableHostPort = "127.0.0.1:0"
	conn, err := net.Listen("tcp", availableHostPort)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	testCases := []struct {
		name         string
		httpHostPort string
		grpcHostPort string
	}{
		{"HTTP host port clash", conn.Addr().String(), availableHostPort},
		{"GRPC host port clash", availableHostPort, conn.Addr().String()},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server, err := NewServer(
				context.Background(),
				&querysvc.QueryService{},
				nil,
				&QueryOptions{
					RequestTimeout:         DefaultRequestTimeout,
					BearerTokenPropagation: true,
					HTTP: confighttp.ServerConfig{
						NetAddr: confignet.AddrConfig{
							Endpoint:  tc.httpHostPort,
							Transport: confignet.TransportTypeTCP,
						},
					},
					GRPC: configgrpc.ServerConfig{
						NetAddr: confignet.AddrConfig{
							Endpoint:  tc.grpcHostPort,
							Transport: confignet.TransportTypeTCP,
						},
					},
				},
				noBackendCaps, noopTenancyMgr(),
				telset,
			)
			require.NoError(t, err)
			require.Error(t, server.Start(context.Background()))
			server.Close()
		})
	}
}

// TestServerReportsServeErrors makes both Serve calls fail by closing their
// listeners before the servers accept on them, so the error branches of the two
// serving goroutines run every time instead of only when Close happens to race
// ahead of Serve.
func TestServerReportsServeErrors(t *testing.T) {
	zapCore, logs := observer.New(zap.ErrorLevel)
	telset := initTelSet(zap.New(zapCore), nooptrace.NewTracerProvider())
	server, err := NewServer(context.Background(), &querysvc.QueryService{}, nil,
		&QueryOptions{
			RequestTimeout: DefaultRequestTimeout,
			HTTP:           confighttp.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: "127.0.0.1:0", Transport: confignet.TransportTypeTCP}},
			GRPC:           configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: "127.0.0.1:0", Transport: confignet.TransportTypeTCP}},
		},
		noBackendCaps, noopTenancyMgr(), telset)
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))

	// A closed listener fails Accept with a permanent error, which both Serve
	// calls report, whether or not they had started accepting yet. The reports
	// are awaited before Close, because a running gRPC Serve that observes Stop
	// while it handles the Accept error returns nil instead.
	require.NoError(t, server.httpConn.Close())
	require.NoError(t, server.grpcConn.Close())
	logged := func(message string) bool {
		return logs.FilterMessage(message).Len() == 1
	}
	assert.Eventually(t, func() bool { return logged("Could not start HTTP server") }, 5*time.Second, 10*time.Millisecond)
	assert.Eventually(t, func() bool { return logged("Could not start GRPC server") }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, server.Close())
}

// serveAPIV2QueryService makes the servers of a test serve jaeger.api_v2.QueryService,
// for a test that reaches the gRPC server through the api_v2 client.
func serveAPIV2QueryService(t *testing.T) {
	testutils.SetFeatureGate(t, disableAPIV2QueryServiceGate, false)
}

func TestServerGRPC_APIV2QueryServiceGate(t *testing.T) {
	const deprecationWarning = "The gRPC service jaeger.api_v2.QueryService is deprecated and will be removed. Please move its clients to jaeger.api_v3.QueryService and then stop disabling the feature gate jaeger.query.disableApiV2QueryService."
	tests := []struct {
		name               string
		gateEnabled        bool
		expectedCallCode   codes.Code
		expectedHealthCode codes.Code
		expectedWarnings   int
	}{
		{
			name:               "gate enabled",
			gateEnabled:        true,
			expectedCallCode:   codes.Unimplemented,
			expectedHealthCode: codes.NotFound,
			expectedWarnings:   0,
		},
		{
			name:               "gate disabled",
			gateEnabled:        false,
			expectedCallCode:   codes.OK,
			expectedHealthCode: codes.OK,
			expectedWarnings:   1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testutils.SetFeatureGate(t, disableAPIV2QueryServiceGate, test.gateEnabled)

			traceReader := &tracestoremocks.Reader{}
			traceReader.On("GetServices", mock.Anything).Return([]string{"svc"}, nil)
			querySvc := querysvc.NewQueryService(traceReader, &depsmocks.Reader{}, querysvc.QueryServiceOptions{})
			opts := &QueryOptions{
				RequestTimeout: DefaultRequestTimeout,
				HTTP:           confighttp.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0", Transport: confignet.TransportTypeTCP}},
				GRPC:           configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0", Transport: confignet.TransportTypeTCP}},
			}
			core, logs := observer.New(zap.WarnLevel)
			telset := initTelSet(zap.New(core), nooptrace.NewTracerProvider())
			server, err := NewServer(context.Background(), querySvc, nil, opts, noBackendCaps, noopTenancyMgr(), telset)
			require.NoError(t, err)
			require.NoError(t, server.Start(context.Background()))
			t.Cleanup(func() { require.NoError(t, server.Close()) })

			client := newGRPCClient(t, server.GRPCAddr())
			t.Cleanup(func() { require.NoError(t, client.conn.Close()) })
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			_, err = client.GetServices(ctx, &api_v2.GetServicesRequest{})
			assert.Equal(t, test.expectedCallCode, status.Code(err), "api_v2 call")

			healthClient := grpc_health_v1.NewHealthClient(client.conn)
			_, err = healthClient.Check(ctx, &grpc_health_v1.HealthCheckRequest{Service: "jaeger.api_v2.QueryService"})
			assert.Equal(t, test.expectedHealthCode, status.Code(err), "health check of api_v2")

			res, err := api_v3.NewQueryServiceClient(client.conn).GetServices(ctx, &api_v3.GetServicesRequest{})
			require.NoError(t, err, "api_v3 is served in both states of the gate")
			assert.Equal(t, []string{"svc"}, res.Services)

			warnings := logs.FilterMessage(deprecationWarning)
			require.Equal(t, test.expectedWarnings, warnings.Len())
		})
	}
}

func TestServerGracefulExit(t *testing.T) {
	serveAPIV2QueryService(t)
	zapCore, logs := observer.New(zap.ErrorLevel)
	assert.Equal(t, 0, logs.Len(), "Expected initial ObservedLogs to have zero length.")

	logger := zap.New(zapCore)
	telset := initTelSet(logger, nooptrace.NewTracerProvider())
	traceReader := &tracestoremocks.Reader{}
	traceReader.On("GetServices", mock.Anything).Return([]string{"test"}, nil)
	qs := querysvc.NewQueryService(traceReader, &depsmocks.Reader{}, querysvc.QueryServiceOptions{})
	server, err := NewServer(context.Background(), qs, nil,
		&QueryOptions{
			RequestTimeout: DefaultRequestTimeout,
			HTTP: confighttp.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  ":0",
					Transport: confignet.TransportTypeTCP,
				},
			},
			GRPC: configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0", Transport: confignet.TransportTypeTCP}},
		},
		noBackendCaps, noopTenancyMgr(), telset)
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))

	// Wait for servers to come up before we can call .Close()
	{
		client := newGRPCClient(t, server.GRPCAddr())
		t.Cleanup(func() {
			require.NoError(t, client.conn.Close())
		})
		// using generous timeout since grpc.NewClient no longer does a handshake.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := client.GetServices(ctx, &api_v2.GetServicesRequest{})
		require.NoError(t, err)
	}

	server.Close()
	for _, logEntry := range logs.All() {
		assert.NotEqual(t, zap.ErrorLevel, logEntry.Level,
			"Error log found on server exit: %v", logEntry)
	}
}

func TestServerGRPCServeError(t *testing.T) {
	zapCore, logs := observer.New(zap.ErrorLevel)
	telset := initTelSet(zap.New(zapCore), nooptrace.NewTracerProvider())
	server, err := NewServer(context.Background(), &querysvc.QueryService{}, nil,
		&QueryOptions{
			RequestTimeout: DefaultRequestTimeout,
			HTTP: confighttp.ServerConfig{
				NetAddr: confignet.AddrConfig{Endpoint: ":0", Transport: confignet.TransportTypeTCP},
			},
			GRPC: configgrpc.ServerConfig{
				NetAddr: confignet.AddrConfig{Endpoint: ":0", Transport: confignet.TransportTypeTCP},
			},
		},
		noBackendCaps, noopTenancyMgr(), telset)
	require.NoError(t, err)

	// Serve returns ErrServerStopped when the server is stopped before it starts.
	server.grpcServer.Stop()
	require.NoError(t, server.Start(context.Background()))
	require.NoError(t, server.Close())

	entries := logs.FilterMessage("Could not start GRPC server").All()
	require.Len(t, entries, 1)
	assert.Equal(t, grpc.ErrServerStopped.Error(), entries[0].ContextMap()["error"])
}

func TestServerHandlesPortZero(t *testing.T) {
	zapCore, logs := observer.New(zap.InfoLevel)
	logger := zap.New(zapCore)

	v2QuerySvc := &querysvc.QueryService{}
	telset := initTelSet(logger, nooptrace.NewTracerProvider())
	server, err := NewServer(context.Background(), v2QuerySvc, nil,
		&QueryOptions{
			RequestTimeout: DefaultRequestTimeout,
			HTTP: confighttp.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  ":0",
					Transport: confignet.TransportTypeTCP,
				},
			},
			GRPC: configgrpc.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  ":0",
					Transport: confignet.TransportTypeTCP,
				},
			},
		},
		noBackendCaps, noopTenancyMgr(),
		telset)
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))
	defer server.Close()

	message := logs.FilterMessage("Query server started")
	assert.Equal(t, 1, message.Len(), "Expected 'Query server started' log message.")

	grpctest.ReflectionServiceValidator{
		HostPort: server.GRPCAddr(),
		ExpectedServices: []string{
			"jaeger.api_v3.QueryService",
			"jaeger.api_v3.Capabilities",
			"grpc.health.v1.Health",
		},
	}.Execute(t)
}

func TestServerHTTPTenancy(t *testing.T) {
	testCases := []struct {
		name   string
		tenant string
		errMsg string
		status int
	}{
		{
			name: "no tenant",
			// no value for tenant header
			status: http.StatusUnauthorized,
		},
		{
			name:   "tenant",
			tenant: "acme",
			status: http.StatusOK,
		},
	}

	serverOptions := &QueryOptions{
		RequestTimeout: DefaultRequestTimeout,
		TenancyLegacy: tenancy.Options{
			Enabled: true,
		}, HTTP: confighttp.ServerConfig{
			NetAddr: confignet.AddrConfig{
				Endpoint:  ":0",
				Transport: confignet.TransportTypeTCP,
			},
		},
		GRPC: configgrpc.ServerConfig{
			NetAddr: confignet.AddrConfig{
				Endpoint:  ":0",
				Transport: confignet.TransportTypeTCP,
			},
		},
	}
	tenancyMgr := tenancy.NewManager(&serverOptions.TenancyLegacy)
	querySvc := makeQuerySvc()
	mockTraceSummarySearch(querySvc.traceReader)
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	server, err := NewServer(context.Background(), querySvc.qs,
		nil, serverOptions, noBackendCaps, tenancyMgr, telset)
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))
	t.Cleanup(func() {
		require.NoError(t, server.Close())
	})

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			conn, clientError := net.DialTimeout("tcp", server.HTTPAddr(), 2*time.Second)
			require.NoError(t, clientError)

			queryString := findTraceSummariesQueryString
			req, err := http.NewRequest(http.MethodGet, "http://"+server.HTTPAddr()+queryString, http.NoBody)
			if test.tenant != "" {
				req.Header.Add(tenancyMgr.Header, test.tenant)
			}
			require.NoError(t, err)
			req.Header.Add("Accept", "application/json")

			client := &http.Client{}
			resp, err2 := client.Do(req)
			if test.errMsg == "" {
				require.NoError(t, err2)
			} else {
				require.Error(t, err2)
				if err != nil {
					assert.Equal(t, test.errMsg, err2.Error())
				}
			}
			assert.Equal(t, test.status, resp.StatusCode)
			if err2 == nil {
				resp.Body.Close()
			}
			if conn != nil {
				require.NoError(t, conn.Close())
			}
		})
	}
}

func TestServerHTTP_TracesRequest(t *testing.T) {
	tests := []struct {
		name          string
		httpEndpoint  string
		grpcEndpoint  string
		queryString   string
		expectedTrace string
	}{
		{
			name:          "api v1/v2",
			httpEndpoint:  ":8080",
			grpcEndpoint:  ":8081",
			queryString:   "/api/quality-metrics",
			expectedTrace: "/api/quality-metrics",
		},
		{
			name:          "api v3",
			httpEndpoint:  ":8080",
			grpcEndpoint:  ":8081",
			queryString:   "/api/v3/traces/123456aBC",
			expectedTrace: "/api/v3/traces/{trace_id}",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			serverOptions := &QueryOptions{
				RequestTimeout: DefaultRequestTimeout,
				HTTP: confighttp.ServerConfig{
					NetAddr: confignet.AddrConfig{
						Endpoint:  ":0",
						Transport: confignet.TransportTypeTCP,
					},
				},
				GRPC: configgrpc.ServerConfig{
					NetAddr: confignet.AddrConfig{
						Endpoint:  ":0",
						Transport: confignet.TransportTypeTCP,
					},
				},
			}

			exporter := tracetest.NewInMemoryExporter()
			tracerProvider := tracesdk.NewTracerProvider(
				tracesdk.WithSyncer(exporter),
				tracesdk.WithSampler(tracesdk.AlwaysSample()),
			)
			t.Cleanup(func() {
				require.NoError(t, tracerProvider.Shutdown(context.Background()))
			})
			tenancyMgr := tenancy.NewManager(&serverOptions.TenancyLegacy)
			querySvc := makeQuerySvc()
			querySvc.traceReader.On("GetTraces", mock.Anything, mock.MatchedBy(func(params []tracestore.GetTraceParams) bool {
				return len(params) == 1 && params[0].TraceID == v1adapter.FromV1TraceID(model.NewTraceID(0, 0x123456abc))
			})).Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
				yield([]ptrace.Traces{makeMockPTrace()}, nil)
			})).Once()
			telset := initTelSet(zaptest.NewLogger(t), tracerProvider)

			server, err := NewServer(context.Background(), querySvc.qs,
				nil, serverOptions, noBackendCaps, tenancyMgr, telset)
			require.NoError(t, err)
			require.NoError(t, server.Start(context.Background()))
			t.Cleanup(func() {
				require.NoError(t, server.Close())
			})

			req, err := http.NewRequest(http.MethodGet, "http://"+server.HTTPAddr()+test.queryString, http.NoBody)
			require.NoError(t, err)

			client := &http.Client{}
			resp, err := client.Do(req)
			require.NoError(t, err)

			if test.expectedTrace != "" {
				assert.Len(t, exporter.GetSpans(), 1, "HTTP request was traced and span reported")
				assert.Equal(t, test.expectedTrace, exporter.GetSpans()[0].Name)
			} else {
				assert.Empty(t, exporter.GetSpans(), "HTTP request was not traced")
			}
			require.NoError(t, resp.Body.Close())
		})
	}
}

func TestServerAPINotFound(t *testing.T) {
	querySvc := makeQuerySvc()

	for _, basePath := range []string{"", "/jaeger"} {
		t.Run("basePath="+basePath, func(t *testing.T) {
			serverOptions := &QueryOptions{
				RequestTimeout: DefaultRequestTimeout,
				HTTP: confighttp.ServerConfig{
					NetAddr: confignet.AddrConfig{
						Endpoint:  ":0",
						Transport: confignet.TransportTypeTCP,
					},
				},
				GRPC: configgrpc.ServerConfig{
					NetAddr: confignet.AddrConfig{
						Endpoint:  ":0",
						Transport: confignet.TransportTypeTCP,
					},
				},
				BasePath: basePath,
			}
			tenancyMgr := tenancy.NewManager(&serverOptions.TenancyLegacy)
			telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())

			server, err := NewServer(context.Background(), querySvc.qs, nil, serverOptions, noBackendCaps, tenancyMgr, telset)
			require.NoError(t, err)
			require.NoError(t, server.Start(context.Background()))
			t.Cleanup(func() {
				require.NoError(t, server.Close())
			})

			tests := []struct {
				name           string
				path           string
				expectedStatus int
			}{
				{
					name:           "existing API endpoint returns 200",
					path:           basePath + "/api/v3/services",
					expectedStatus: http.StatusOK,
				},
				{
					name:           "non-existent API endpoint returns 404",
					path:           basePath + "/api/nonexistent",
					expectedStatus: http.StatusNotFound,
				},
				{
					name:           "root returns 200 (index.html)",
					path:           basePath + "/",
					expectedStatus: http.StatusOK,
				},
			}

			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					req, err := http.NewRequest(http.MethodGet, "http://"+server.HTTPAddr()+test.path, http.NoBody)
					require.NoError(t, err)

					client := &http.Client{}
					resp, err := client.Do(req)
					require.NoError(t, err)
					defer resp.Body.Close()

					assert.Equal(t, test.expectedStatus, resp.StatusCode)
				})
			}
		})
	}
}

func TestServerGRPC_HeaderForwarding(t *testing.T) {
	serveAPIV2QueryService(t)
	traceReader := &tracestoremocks.Reader{}
	dependencyReader := &depsmocks.Reader{}

	var capturedCtx context.Context
	traceReader.On("GetServices", mock.Anything).
		Run(func(args mock.Arguments) { capturedCtx = args.Get(0).(context.Context) }).
		Return([]string{"svc"}, nil)
	qs := querysvc.NewQueryService(traceReader, dependencyReader, querysvc.QueryServiceOptions{})

	opts := &QueryOptions{
		RequestTimeout: DefaultRequestTimeout,
		HeaderForwarding: []headerforwarding.ForwardedHeader{
			{HTTPName: "x-user", GRPCName: "x-grpc-user", Role: headerforwarding.RoleUsername},
		},
		HTTP: confighttp.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0", Transport: confignet.TransportTypeTCP}},
		GRPC: configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0", Transport: confignet.TransportTypeTCP}},
	}
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	server, err := NewServer(context.Background(), qs, nil, opts, noBackendCaps, noopTenancyMgr(), telset)
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("x-grpc-user", "alice"))

	client := newGRPCClient(t, server.GRPCAddr())
	t.Cleanup(func() { require.NoError(t, client.conn.Close()) })

	_, err = client.GetServices(ctx, &api_v2.GetServicesRequest{})
	require.NoError(t, err)

	require.NotNil(t, capturedCtx, "GetServices was not called")
	var gotUser []string
	for _, c := range headerforwarding.CapturedFromContext(capturedCtx) {
		if c.Header.HTTPName == "x-user" {
			gotUser = c.Values
		}
	}
	assert.Equal(t, []string{"alice"}, gotUser)
}

func TestServerGRPC_GetTracesLimits(t *testing.T) {
	traceReader := &tracestoremocks.Reader{}
	traceReader.On("GetTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{makeMockPTrace()}, nil)
		}))
	qs := querysvc.NewQueryService(traceReader, &depsmocks.Reader{}, querysvc.QueryServiceOptions{
		MaxSpansPerTrace:    2,
		MaxTraceIDsPerQuery: 2,
	})
	opts := DefaultQueryOptions()
	opts.HTTP.NetAddr.Endpoint = "127.0.0.1:0"
	opts.GRPC.NetAddr.Endpoint = "127.0.0.1:0"
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	server, err := NewServer(t.Context(), qs, nil, &opts, noBackendCaps, noopTenancyMgr(), telset)
	require.NoError(t, err)
	require.NoError(t, server.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	client := newGRPCClient(t, server.GRPCAddr())
	t.Cleanup(func() { require.NoError(t, client.conn.Close()) })

	tests := []struct {
		name             string
		traceIDs         []*api_v3.GetTraceParams
		maxSpansPerTrace uint32
		wantTruncated    bool
		wantErr          string
	}{
		{
			name:     "at both limits",
			traceIDs: []*api_v3.GetTraceParams{{TraceId: "123456abc"}, {TraceId: "2"}},
		},
		{
			name:             "a lower limit of the request",
			traceIDs:         []*api_v3.GetTraceParams{{TraceId: "123456abc"}},
			maxSpansPerTrace: 1,
			wantTruncated:    true,
		},
		{
			name:             "a higher limit of the request",
			traceIDs:         []*api_v3.GetTraceParams{{TraceId: "123456abc"}},
			maxSpansPerTrace: 3,
			wantErr:          "max_spans_per_trace is above the limit of the server: requested 3, the limit is 2",
		},
		{
			name:     "too many trace IDs",
			traceIDs: []*api_v3.GetTraceParams{{TraceId: "123456abc"}, {TraceId: "2"}, {TraceId: "3"}},
			wantErr:  "the request contains 3 trace IDs, and the limit is 2",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream, err := api_v3.NewQueryServiceClient(client.conn).GetTraces(t.Context(), &api_v3.GetTracesRequest{
				TraceIds:         test.traceIDs,
				MaxSpansPerTrace: test.maxSpansPerTrace,
			})
			require.NoError(t, err)
			response, err := stream.Recv()
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				assert.Equal(t, codes.InvalidArgument, status.Code(err))
				return
			}
			require.NoError(t, err)
			require.Len(t, response.Chunks, 1)
			assert.Equal(t, test.wantTruncated, response.Chunks[0].Truncated)
		})
	}
}

// TestServerGRPC_RecoversFromPanic checks that a panic while serving one call,
// unary or streaming, fails only that call: without recovery it would terminate
// the test binary. The tenancy interceptor, which runs after recovery, must still
// reject a call that carries no tenant.
func TestServerGRPC_RecoversFromPanic(t *testing.T) {
	serveAPIV2QueryService(t)
	traceReader := &tracestoremocks.Reader{}
	traceReader.On("GetServices", mock.Anything).Run(func(mock.Arguments) { panic("storage failed") }).Once()
	traceReader.On("GetServices", mock.Anything).Return([]string{"svc"}, nil)
	traceReader.On("GetTraces", mock.Anything, mock.Anything).Run(func(mock.Arguments) { panic("storage failed") })
	qs := querysvc.NewQueryService(traceReader, &depsmocks.Reader{}, querysvc.QueryServiceOptions{})

	opts := &QueryOptions{
		RequestTimeout: DefaultRequestTimeout,
		TenancyLegacy:  tenancy.Options{Enabled: true},
		HTTP:           confighttp.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0", Transport: confignet.TransportTypeTCP}},
		GRPC:           configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0", Transport: confignet.TransportTypeTCP}},
	}
	tenancyMgr := tenancy.NewManager(&opts.TenancyLegacy)
	core, logs := observer.New(zap.ErrorLevel)
	telset := initTelSet(zap.New(core), nooptrace.NewTracerProvider())
	server, err := NewServer(context.Background(), qs, nil, opts, noBackendCaps, tenancyMgr, telset)
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	client := newGRPCClient(t, server.GRPCAddr())
	t.Cleanup(func() { require.NoError(t, client.conn.Close()) })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tenantCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(tenancyMgr.Header, "acme"))

	_, err = client.GetServices(tenantCtx, &api_v2.GetServicesRequest{})
	assert.Equal(t, codes.Internal, status.Code(err), "unary call that panicked")

	stream, err := client.GetTrace(tenantCtx, &api_v2.GetTraceRequest{TraceID: model.NewTraceID(0, 1)})
	require.NoError(t, err)
	_, err = stream.Recv()
	assert.Equal(t, codes.Internal, status.Code(err), "streaming call that panicked")

	res, err := client.GetServices(tenantCtx, &api_v2.GetServicesRequest{})
	require.NoError(t, err, "the server must keep serving after a panic")
	assert.Equal(t, []string{"svc"}, res.Services)

	_, err = client.GetServices(ctx, &api_v2.GetServicesRequest{})
	assert.Equal(t, codes.Unauthenticated, status.Code(err), "tenancy must still be enforced")

	assert.Equal(t, 2, logs.FilterMessage("Recovered from panic in gRPC handler").Len())
}

func TestInitRouter_HeaderForwarding(t *testing.T) {
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	traceReader := &tracestoremocks.Reader{}
	dependencyReader := &depsmocks.Reader{}

	// Capture the context that reaches GetServices so we can assert the middleware injected the header.
	var capturedCtx context.Context
	traceReader.On("GetServices", mock.Anything).
		Run(func(args mock.Arguments) { capturedCtx = args.Get(0).(context.Context) }).
		Return([]string{"svc"}, nil)
	qs := querysvc.NewQueryService(traceReader, dependencyReader, querysvc.QueryServiceOptions{})

	tenancyMgr := noopTenancyMgr()
	opts := DefaultQueryOptions()
	opts.HeaderForwarding = []headerforwarding.ForwardedHeader{
		{HTTPName: "x-user", Role: headerforwarding.RoleUsername},
	}

	handler, cs, err := initRouter(context.Background(), qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cs.Close()) })

	req := httptest.NewRequest(http.MethodGet, "/api/v3/services", http.NoBody)
	req.Header.Set("x-user", "alice")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	require.NotNil(t, capturedCtx, "GetServices was not called")
	var gotUser []string
	for _, c := range headerforwarding.CapturedFromContext(capturedCtx) {
		if c.Header.HTTPName == "x-user" {
			gotUser = c.Values
		}
	}
	assert.Equal(t, []string{"alice"}, gotUser)
}

// A header named in header_forwarding reaches the agent on each turn's WebSocket
// handshake, beside the static agent_headers and under its outbound name, and a
// forwarded value replaces a static header of the same name. The agent here
// only records the upgrade and speaks no ACP, so the chat request fails after
// the handshake; the handshake is what this test is about.
func TestInitRouter_HeaderForwardingReachesAgentHandshake(t *testing.T) {
	gotHeaders := make(chan http.Header, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders <- r.Header.Clone()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		conn.Close()
	}))
	t.Cleanup(agent.Close)

	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	querySvc := makeQuerySvc()
	opts := DefaultQueryOptions()
	opts.HeaderForwarding = []headerforwarding.ForwardedHeader{
		{HTTPName: "X-Identity-Token"},
		{HTTPName: "X-User", HTTPOutboundName: "X-Forwarded-User"},
		{HTTPName: "X-Caller"},
		{HTTPName: "X-Never-Sent"},
	}
	opts.AI = configoptional.Some(jaegerai.Config{
		AgentURL: "ws" + strings.TrimPrefix(agent.URL, "http"),
		AgentHeaders: configopaque.MapList{
			{Name: "X-Secret-Key", Value: "s3cret"},
			{Name: "X-Caller", Value: "gateway"},
		},
		MaxRequestBodySize: 1 << 20,
	})
	handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, noopTenancyMgr(), telset)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cs.Close()) })

	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("X-Identity-Token", "tok-123")
	req.Header.Set("X-User", "alice")
	req.Header.Set("X-Caller", "alice")
	req.Header.Set("X-Unlisted", "private")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	var got http.Header
	select {
	case got = <-gotHeaders:
	default:
		t.Fatal("the gateway did not dial the agent")
	}
	assert.Equal(t, "s3cret", got.Get("X-Secret-Key"), "static agent headers still go on the handshake")
	assert.Equal(t, "tok-123", got.Get("X-Identity-Token"))
	assert.Equal(t, "alice", got.Get("X-Forwarded-User"), "a forwarded header is sent under its outbound name")
	assert.Empty(t, got.Values("X-User"), "the inbound name is not sent when an outbound name is configured")
	assert.Equal(t, "alice", got.Get("X-Caller"), "a forwarded header replaces a static header of the same name")
	assert.Empty(t, got.Values("X-Never-Sent"), "a listed header the request did not carry is not sent")
	assert.Empty(t, got.Values("X-Unlisted"), "a request header that is not listed stays with the gateway")
}

func TestInitRouterAIHandlerRegistration(t *testing.T) {
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	querySvc := makeQuerySvc()
	tenancyMgr := noopTenancyMgr()

	t.Run("ai handler disabled when sidecar url empty", func(t *testing.T) {
		opts := DefaultQueryOptions()
		opts.AI = configoptional.Some(jaegerai.Config{AgentURL: ""})

		handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, cs.Close())
		})

		req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		require.Equal(t, http.StatusNotFound, rr.Code)
	})

	t.Run("ai handler registered without base path", func(t *testing.T) {
		opts := DefaultQueryOptions()
		opts.AI = configoptional.Some(jaegerai.Config{AgentURL: "ws://127.0.0.1:1", MaxRequestBodySize: 1 << 20})

		handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, cs.Close())
		})

		req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		require.Equal(t, http.StatusBadGateway, rr.Code)
	})

	// The chat endpoint trusts the origins the query server's CORS config already
	// allows, and refuses other cross-origin browser requests before dialing the agent.
	t.Run("ai chat trusts cors allowed origins", func(t *testing.T) {
		opts := DefaultQueryOptions()
		opts.HTTP.CORS = configoptional.Some(confighttp.CORSConfig{AllowedOrigins: []string{"https://ui.example.com"}})
		opts.AI = configoptional.Some(jaegerai.Config{AgentURL: "ws://127.0.0.1:1", MaxRequestBodySize: 1 << 20})

		handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, cs.Close())
		})

		post := func(origin string) int {
			req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
			req.Header.Set("Origin", origin)
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			return rr.Code
		}

		// Bad gateway means the request passed the check and the gateway tried the agent.
		assert.Equal(t, http.StatusBadGateway, post("https://ui.example.com"))
		assert.Equal(t, http.StatusForbidden, post("https://attacker.example"))
	})

	t.Run("ai handler registered with base path", func(t *testing.T) {
		opts := DefaultQueryOptions()
		opts.BasePath = "/jaeger"
		opts.AI = configoptional.Some(jaegerai.Config{AgentURL: "ws://127.0.0.1:1", MaxRequestBodySize: 1 << 20})

		handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, cs.Close())
		})

		req := httptest.NewRequest(http.MethodPost, "/jaeger/api/ai/chat", strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		require.Equal(t, http.StatusBadGateway, rr.Code)
	})

	// An unusable skills_dir is broken configuration, so it has to stop the
	// server coming up rather than degrade to serving no custom skills.
	t.Run("unusable skills_dir aborts startup", func(t *testing.T) {
		opts := DefaultQueryOptions()
		opts.AI = configoptional.Some(jaegerai.Config{
			MCP:                configoptional.Some(jaegerai.MCPConfig{SkillsDir: filepath.Join(t.TempDir(), "no-such-dir")}),
			MaxRequestBodySize: 1 << 20,
		})

		_, _, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.ErrorContains(t, err, "cannot open skills_dir")
	})

	// skills_dir stays open for as long as it is served, so the server has to
	// hand it back as a closer rather than leave it to process exit.
	t.Run("skills_dir is closed with the server", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("catalog"), 0o600))
		opts := DefaultQueryOptions()
		opts.AI = configoptional.Some(jaegerai.Config{
			MCP:                configoptional.Some(jaegerai.MCPConfig{SkillsDir: dir}),
			MaxRequestBodySize: 1 << 20,
		})

		_, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		require.NoError(t, cs.Close())
	})

	t.Run("mcp endpoint mounted in MCP-only mode", func(t *testing.T) {
		opts := DefaultQueryOptions()
		opts.AI = configoptional.Some(jaegerai.Config{MCP: configoptional.Some(jaegerai.MCPConfig{}), MaxRequestBodySize: 1 << 20})

		handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, cs.Close())
		})

		// The telemetry MCP route is mounted (not 404); chat is not, since
		// AgentURL is empty.
		mcpReq := httptest.NewRequest(http.MethodGet, "/api/ai/mcp/", http.NoBody)
		mcpRR := httptest.NewRecorder()
		handler.ServeHTTP(mcpRR, mcpReq)
		require.NotEqual(t, http.StatusNotFound, mcpRR.Code)

		chatReq := httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(`{}`))
		chatRR := httptest.NewRecorder()
		handler.ServeHTTP(chatRR, chatReq)
		require.Equal(t, http.StatusNotFound, chatRR.Code)
	})

	t.Run("ai auth gates the chat and shared MCP endpoints but not the REST API", func(t *testing.T) {
		authID := component.MustNewID("testauth")
		opts := DefaultQueryOptions()
		aiCfg := jaegerai.Config{
			AgentURL:           "ws://localhost:1",
			MCP:                configoptional.Some(jaegerai.MCPConfig{}),
			MaxRequestBodySize: 1 << 20,
		}
		aiCfg.Auth = configoptional.Some(confighttp.AuthConfig{
			Config:            configauth.Config{AuthenticatorID: authID},
			RequestParameters: []string{"user"},
		})
		opts.AI = configoptional.Some(aiCfg)
		authTelset := telset
		authTelset.Host = &hostWithExtensions{extensions: map[component.ID]component.Component{
			authID: &userHeaderAuthenticator{header: "X-Test-User", param: "user"},
		}}

		assistantUp := func(*http.Request) BackendCapabilities { return BackendCapabilities{AIAssistant: true} }
		handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, assistantUp, tenancyMgr, authTelset)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, cs.Close())
		})

		serve := func(method, path string, header http.Header) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
			req.Header = header
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			return rr
		}
		alice := http.Header{"X-Test-User": {"alice"}}

		// An admitted request reaches the handler behind the gate, and both handlers
		// judge the probe for themselves: the MCP transport answers a GET with 405,
		// because it has no standing event stream, and the chat gateway rejects the
		// empty `{}` body because it wants a prompt. Either answer proves the gate
		// let the request through.
		for _, route := range []struct {
			method, path string
			admitted     int
		}{
			{http.MethodGet, "/api/ai/mcp/", http.StatusMethodNotAllowed},
			{http.MethodPost, "/api/ai/chat", http.StatusBadRequest},
		} {
			anonymous := serve(route.method, route.path, http.Header{})
			require.Equal(t, http.StatusUnauthorized, anonymous.Code, route.path)
			require.Contains(t, anonymous.Body.String(), "no user")

			require.Equal(t, route.admitted, serve(route.method, route.path, alice).Code, route.path)
			require.Equal(t, route.admitted, serve(route.method, route.path+"?user=alice", http.Header{}).Code, route.path)
		}

		// The REST API on the same port is not behind the authenticator.
		rest := serve(http.MethodGet, "/api/v3/services", http.Header{})
		require.Equal(t, http.StatusOK, rest.Code)

		// The UI is served to everyone, and only an admitted caller is told
		// that the AI assistant is available.
		page := serve(http.MethodGet, "/", http.Header{})
		require.Equal(t, http.StatusOK, page.Code)
		require.Contains(t, page.Body.String(), `"aiAssistant":false`)
		require.Contains(t, serve(http.MethodGet, "/", alice).Body.String(), `"aiAssistant":true`)
	})

	t.Run("ai auth naming an unusable authenticator aborts startup", func(t *testing.T) {
		opts := DefaultQueryOptions()
		aiCfg := jaegerai.Config{MCP: configoptional.Some(jaegerai.MCPConfig{}), MaxRequestBodySize: 1 << 20}
		aiCfg.Auth = configoptional.Some(confighttp.AuthConfig{
			Config: configauth.Config{AuthenticatorID: component.MustNewID("missing")},
		})
		opts.AI = configoptional.Some(aiCfg)
		hostTelset := telset
		hostTelset.Host = &hostWithExtensions{}

		_, _, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, hostTelset)
		require.ErrorContains(t, err, "ai.auth")
		require.ErrorContains(t, err, "authenticator not found")
	})

	t.Run("mcp disable_localhost_protection reaches the SDK handler", func(t *testing.T) {
		// httptest.NewServer listens on 127.0.0.1, and a non-loopback Host header on
		// that connection is what the SDK guard rejects, so the option is observable
		// only over a real listener; a Recorder never sets the local address.
		initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
		for _, tc := range []struct {
			disable bool
			want    int
		}{{disable: false, want: http.StatusForbidden}, {disable: true, want: http.StatusOK}} {
			opts := DefaultQueryOptions()
			opts.AI = configoptional.Some(jaegerai.Config{MCP: configoptional.Some(jaegerai.MCPConfig{StreamableHTTP: mcptools.StreamableHTTPConfig{DisableLocalhostProtection: tc.disable}}), MaxRequestBodySize: 1 << 20})
			handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
			require.NoError(t, err)
			ts := httptest.NewServer(handler)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/api/ai/mcp/", strings.NewReader(initialize))
			require.NoError(t, err)
			req.Host = "jaeger.example.com"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := ts.Client().Do(req)
			require.NoError(t, err)
			assert.Equal(t, tc.want, resp.StatusCode, "disable_localhost_protection=%v", tc.disable)
			require.NoError(t, resp.Body.Close())
			ts.Close()
			require.NoError(t, cs.Close())
		}
	})

	t.Run("mcp endpoint serves a client from any replica", func(t *testing.T) {
		// Two routers stand in for two jaeger-query replicas behind a load
		// balancer without session affinity: nothing from the initialize one
		// replica answered is needed by the tools/list the other one receives.
		initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
		listTools := `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
		post := func(handler http.Handler, body, sessionID string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/api/ai/mcp/", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if sessionID != "" {
				req.Header.Set("Mcp-Session-Id", sessionID)
			}
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			return rr
		}
		opts := DefaultQueryOptions()
		opts.AI = configoptional.Some(jaegerai.Config{MCP: configoptional.Some(jaegerai.MCPConfig{}), MaxRequestBodySize: 1 << 20})
		first, cs1, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cs1.Close()) })
		second, cs2, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cs2.Close()) })
		rr := post(first, initialize, "")
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Empty(t, rr.Header().Get("Mcp-Session-Id"), "the endpoint issues no session id")
		rr = post(second, listTools, "")
		assert.Equal(t, http.StatusOK, rr.Code)
	})

	t.Run("mcp endpoint mounted with base path", func(t *testing.T) {
		opts := DefaultQueryOptions()
		opts.BasePath = "/jaeger"
		opts.AI = configoptional.Some(jaegerai.Config{MCP: configoptional.Some(jaegerai.MCPConfig{}), MaxRequestBodySize: 1 << 20})

		handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, cs.Close())
		})

		req := httptest.NewRequest(http.MethodGet, "/jaeger/api/ai/mcp/", http.NoBody)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		require.NotEqual(t, http.StatusNotFound, rr.Code)
	})

	t.Run("chat and MCP both enabled: session-free and session-scoped endpoints coexist", func(t *testing.T) {
		opts := DefaultQueryOptions()
		opts.AI = configoptional.Some(jaegerai.Config{AgentURL: "ws://127.0.0.1:1", MCP: configoptional.Some(jaegerai.MCPConfig{}), MaxRequestBodySize: 1 << 20})

		// initRouter registers both /api/ai/mcp/ (session-free, jaeger-query)
		// and /api/ai/mcp/{sessionID}/ (session-scoped, jaegerai) on the same
		// mux. ServeMux panics on conflicting patterns, so a clean return here
		// is itself the coexistence assertion.
		handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, cs.Close())
		})

		// Session-free endpoint is mounted.
		freeRR := httptest.NewRecorder()
		handler.ServeHTTP(freeRR, httptest.NewRequest(http.MethodGet, "/api/ai/mcp/", http.NoBody))
		require.NotEqual(t, http.StatusNotFound, freeRR.Code, "session-free endpoint must be mounted")

		// Session-scoped endpoint is mounted and takes precedence: an unknown
		// session id reaches the session-scoped handler and is rejected (404).
		// If it were NOT mounted, the session-free subtree pattern would match
		// this path and serve telemetry (not 404) instead. Both the slash and
		// no-slash forms must behave this way.
		for _, scopedPath := range []string{"/api/ai/mcp/ghost/mcp", "/api/ai/mcp/ghost"} {
			scopedRR := httptest.NewRecorder()
			handler.ServeHTTP(scopedRR, httptest.NewRequest(http.MethodGet, scopedPath, http.NoBody))
			require.Equal(t, http.StatusNotFound, scopedRR.Code,
				"session-scoped endpoint must be mounted and reject unknown session at %s", scopedPath)
		}
	})
}

func TestOTLPProxyPathPrefix(t *testing.T) {
	require.Equal(t, "/api/otlp", otlpProxyPathPrefix(""))
	require.Equal(t, "/api/otlp", otlpProxyPathPrefix("/"))
	require.Equal(t, "/jaeger/api/otlp", otlpProxyPathPrefix("/jaeger"))
}

func TestOtelFilterFunc(t *testing.T) {
	filter := otelFilterFunc("")
	tests := []struct {
		path string
		want bool
	}{
		{"/api/v3/services", true},
		{"/static/bundle.js", false},
		{"/api/otlp/v1/traces", false},
	}
	for _, tt := range tests {
		req := httptest.NewRequest(http.MethodGet, tt.path, http.NoBody)
		assert.Equal(t, tt.want, filter(req), "path: %s", tt.path)
	}
}

func TestInitRouterOTLPProxy(t *testing.T) {
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	querySvc := makeQuerySvc()
	tenancyMgr := noopTenancyMgr()

	t.Run("absent block does not register the route", func(t *testing.T) {
		opts := DefaultQueryOptions()
		require.False(t, opts.OTLPProxy.HasValue())

		handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cs.Close()) })

		req := httptest.NewRequest(http.MethodPost, "/api/otlp/v1/traces", strings.NewReader(`{}`))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		require.Equal(t, http.StatusNotFound, rr.Code)
	})

	// Spin up a stub upstream so we can verify the proxy forwards correctly.
	type captured struct {
		path        string
		body        string
		contentType string
	}
	stub := func() (*httptest.Server, *captured) {
		got := &captured{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got.path = r.URL.Path
			got.contentType = r.Header.Get("Content-Type")
			buf := make([]byte, r.ContentLength)
			n, _ := r.Body.Read(buf)
			got.body = string(buf[:n])
			w.WriteHeader(http.StatusOK)
		}))
		return srv, got
	}

	t.Run("forwards to upstream with prefix stripped", func(t *testing.T) {
		upstream, got := stub()
		t.Cleanup(upstream.Close)

		opts := DefaultQueryOptions()
		opts.OTLPProxy = configoptional.Some(OTLPProxyConfig{Target: upstream.URL})

		handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cs.Close()) })

		req := httptest.NewRequest(http.MethodPost, "/api/otlp/v1/traces", strings.NewReader("payload"))
		req.Header.Set("Content-Type", "application/x-protobuf")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		require.Equal(t, http.StatusOK, rr.Code)
		require.Equal(t, "/v1/traces", got.path, "the /api/otlp prefix must be stripped before forwarding")
		require.Equal(t, "application/x-protobuf", got.contentType)
		require.Equal(t, "payload", got.body)
	})

	t.Run("honors BasePath", func(t *testing.T) {
		upstream, got := stub()
		t.Cleanup(upstream.Close)

		opts := DefaultQueryOptions()
		opts.BasePath = "/jaeger"
		opts.OTLPProxy = configoptional.Some(OTLPProxyConfig{Target: upstream.URL})

		handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cs.Close()) })

		req := httptest.NewRequest(http.MethodPost, "/jaeger/api/otlp/v1/traces", strings.NewReader("payload"))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		require.Equal(t, http.StatusOK, rr.Code)
		require.Equal(t, "/v1/traces", got.path)

		// The same request without the BasePath should miss the proxy and 404
		// via the apiNotFoundPattern catch-all.
		got.path = ""
		req2 := httptest.NewRequest(http.MethodPost, "/api/otlp/v1/traces", strings.NewReader("payload"))
		rr2 := httptest.NewRecorder()
		handler.ServeHTTP(rr2, req2)
		require.Equal(t, http.StatusNotFound, rr2.Code)
		require.Empty(t, got.path, "request without BasePath must not reach the upstream")
	})

	t.Run("returns error when target is unparseable", func(t *testing.T) {
		opts := DefaultQueryOptions()
		opts.OTLPProxy = configoptional.Some(OTLPProxyConfig{Target: "://not a url"})

		_, _, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
		require.ErrorContains(t, err, "invalid OTLP proxy target")
	})
}

func TestInitRouterOTLPProxyEmitsMetrics(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, mp.Shutdown(context.Background())) })

	spanExporter := tracetest.NewInMemoryExporter()
	tp := tracesdk.NewTracerProvider(tracesdk.WithSyncer(spanExporter))
	t.Cleanup(func() { require.NoError(t, tp.Shutdown(context.Background())) })

	telset := initTelSet(zaptest.NewLogger(t), tp)
	telset.MeterProvider = mp

	opts := DefaultQueryOptions()
	opts.OTLPProxy = configoptional.Some(OTLPProxyConfig{Target: upstream.URL})

	querySvc := makeQuerySvc()
	tenancyMgr := noopTenancyMgr()
	handler, cs, err := initRouter(context.Background(), querySvc.qs, nil, &opts, noBackendCaps, tenancyMgr, telset)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cs.Close()) })

	for range 3 {
		req := httptest.NewRequest(http.MethodPost, "/api/otlp/v1/traces", strings.NewReader("payload"))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
	}

	require.Empty(t, spanExporter.GetSpans(),
		"OTLP proxy route must not produce server spans (uses noop tracer)")

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	var foundCount uint64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if !strings.HasPrefix(m.Name, "http.server.") {
				continue
			}
			switch agg := m.Data.(type) {
			case metricdata.Histogram[float64]:
				for _, dp := range agg.DataPoints {
					foundCount += dp.Count
				}
			case metricdata.Histogram[int64]:
				for _, dp := range agg.DataPoints {
					foundCount += dp.Count
				}
			default:
			}
		}
	}
	require.GreaterOrEqual(t, foundCount, uint64(3),
		"expected at least 3 HTTP server metric measurements (one per request) from the OTLP proxy")
}

// userHeaderAuthenticator is an extensionauth.Server that admits a request
// carrying the configured header or query parameter.
type userHeaderAuthenticator struct {
	component.StartFunc
	component.ShutdownFunc
	header string
	param  string
}

func (a *userHeaderAuthenticator) Authenticate(ctx context.Context, sources map[string][]string) (context.Context, error) {
	for _, key := range []string{a.header, a.param} {
		if len(sources[key]) > 0 {
			return ctx, nil
		}
	}
	return ctx, errors.New("no user")
}

// hostWithExtensions is a component.Host whose extensions the test chooses.
type hostWithExtensions struct {
	component.Host
	extensions map[component.ID]component.Component
}

func (h *hostWithExtensions) GetExtensions() map[component.ID]component.Component {
	return h.extensions
}
