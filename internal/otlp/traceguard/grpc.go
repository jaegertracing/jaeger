// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"context"
	"reflect"

	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	grpcproto "google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/status"
)

const (
	pdataInternalPackage = "go.opentelemetry.io/collector/pdata/internal"
	traceRequestTypeName = "ExportTraceServiceRequest"
)

// RegisterGRPCService registers srv as ptraceotlp.RegisterGRPCService does, but
// checks each request against the limits before pdata decodes it.
//
// A request over a limit, or one that cannot be decoded, fails with
// InvalidArgument, which tells the client not to retry it. The codec that
// GetGRPCServerOptions installs cannot do that, because grpc-go reports every
// error of a codec as Internal.
//
// The server's interceptors run before the request is read, so that they can
// authenticate the client and check its tenant before its request is examined.
// They receive a nil request.
func RegisterGRPCService(registrar grpc.ServiceRegistrar, srv ptraceotlp.GRPCServer) {
	ptraceotlp.RegisterGRPCService(guardRegistrar{registrar}, srv)
}

type guardRegistrar struct {
	grpc.ServiceRegistrar
}

func (r guardRegistrar) RegisterService(desc *grpc.ServiceDesc, srv any) {
	guarded := *desc
	guarded.Methods = make([]grpc.MethodDesc, len(desc.Methods))
	for i, method := range desc.Methods {
		guarded.Methods[i] = grpc.MethodDesc{
			MethodName: method.MethodName,
			Handler:    guardHandler("/"+desc.ServiceName+"/"+method.MethodName, method.Handler),
		}
	}
	r.ServiceRegistrar.RegisterService(&guarded, srv)
}

func guardHandler(fullMethod string, handler grpc.MethodHandler) grpc.MethodHandler {
	return func(srv any, ctx context.Context, receive func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
		handle := func(ctx context.Context, _ any) (any, error) {
			return handler(srv, ctx, func(request any) error {
				return receiveGuarded(receive, request)
			}, nil)
		}
		if interceptor == nil {
			return handle(ctx, nil)
		}
		return interceptor(ctx, nil, &grpc.UnaryServerInfo{Server: srv, FullMethod: fullMethod}, handle)
	}
}

// receiveGuarded receives one request message. If the message is rejected, the
// error is the status for the client.
func receiveGuarded(receive func(any) error, request any) error {
	message, ok := request.(pdataMessage)
	if !ok {
		return receive(request)
	}
	guarded := &guardedMessage{pdataMessage: message}
	if err := receive(guarded); err != nil {
		return err
	}
	return guarded.rejection
}

// pdataMessage has the methods by which pdata's codec recognizes the messages
// that it decodes.
type pdataMessage interface {
	SizeProto() int
	MarshalProto(destination []byte) int
	UnmarshalProto(data []byte) error
}

// guardedMessage takes the place of a message in the call to pdata's codec, to
// check the encoded request before the message decodes it.
type guardedMessage struct {
	pdataMessage
	// rejection is the status of a request that the check or pdata refuses.
	// UnmarshalProto does not return it, because grpc-go sends Internal to the
	// client as soon as a codec fails, whatever status the handler returns
	// afterwards.
	rejection error
}

func (m *guardedMessage) UnmarshalProto(data []byte) error {
	err := validateProtobuf(data, defaultLimits)
	if err == nil {
		err = m.pdataMessage.UnmarshalProto(data)
	}
	if err != nil {
		m.rejection = status.Error(codes.InvalidArgument, err.Error())
	}
	return nil
}

// GetGRPCServerOptions implements extensionmiddleware.GRPCServer. The option
// that it returns checks pdata OTLP trace requests before the registered proto
// codec decodes them.
//
// grpc.ForceServerCodecV2 makes the server use this codec for every method and
// content-subtype. Without it, the server looks up the codec registered under
// the request's content-subtype, falling back to "proto". Jaeger binaries
// register only "proto" codecs (grpc-go's, gogocodec and pdata's, each wrapping
// the previous one), so that lookup always finds the codec that is used here.
func (g *Guard) GetGRPCServerOptions(context.Context) ([]grpc.ServerOption, error) {
	return []grpc.ServerOption{grpc.ForceServerCodecV2(&guardCodec{
		CodecV2:     encoding.GetCodecV2(grpcproto.Name),
		limits:      g.limits,
		shouldGuard: isTraceExportRequest,
	})}, nil
}

type guardCodec struct {
	encoding.CodecV2
	limits      limits
	shouldGuard func(any) bool
}

func (c *guardCodec) Unmarshal(data mem.BufferSlice, value any) error {
	if c.shouldGuard(value) {
		buffer := data.MaterializeToBuffer(mem.DefaultBufferPool())
		err := validateProtobuf(buffer.ReadOnlyData(), c.limits)
		buffer.Free()
		if err != nil {
			return err
		}
	}
	return c.CodecV2.Unmarshal(data, value)
}

func isTraceExportRequest(value any) bool {
	typeOfValue := reflect.TypeOf(value)
	if typeOfValue == nil || typeOfValue.Kind() != reflect.Pointer {
		return false
	}
	element := typeOfValue.Elem()
	return element.PkgPath() == pdataInternalPackage && element.Name() == traceRequestTypeName
}
