// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"

	"go.opentelemetry.io/collector/extension/extensionmiddleware"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	protobufContentType = "application/x-protobuf"
	jsonContentType     = "application/json"
)

// GetHTTPHandler implements extensionmiddleware.HTTPServer.
func (g *Guard) GetHTTPHandler(context.Context) (extensionmiddleware.WrapHTTPHandlerFunc, error) {
	return func(_ context.Context, next http.Handler) (http.Handler, error) {
		return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			if request.Method != http.MethodPost || !g.matchesTracesRoute(request) {
				next.ServeHTTP(response, request)
				return
			}

			contentType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
			if err != nil || (contentType != protobufContentType && contentType != jsonContentType) {
				next.ServeHTTP(response, request)
				return
			}

			body, err := readAndRestoreBody(request)
			if err != nil {
				statusCode := http.StatusBadRequest
				message := "failed to read request body"
				var maxBytesError *http.MaxBytesError
				if errors.As(err, &maxBytesError) {
					statusCode = http.StatusRequestEntityTooLarge
					message = "request body too large"
				}
				writeHTTPError(response, contentType, statusCode, message)
				return
			}

			if contentType == protobufContentType {
				err = validateProtobuf(body, g.limits)
			} else {
				err = validateJSON(body, g.limits)
			}
			if err != nil {
				_ = request.Body.Close()
				statusCode := http.StatusBadRequest
				if isLimitError(err) {
					statusCode = http.StatusRequestEntityTooLarge
				}
				writeHTTPError(response, contentType, statusCode, err.Error())
				return
			}

			next.ServeHTTP(response, request)
		}), nil
	}, nil
}

func (g *Guard) matchesTracesRoute(request *http.Request) bool {
	_, pattern := g.tracesMux.Handler(request)
	return pattern == g.tracesURLPath
}

// readAndRestoreBody reads the request body and puts a copy in its place. The
// body is decompressed, and reading it fails at max_request_body_size, because
// confighttp does both before it runs any middleware.
func readAndRestoreBody(request *http.Request) ([]byte, error) {
	data, readErr := io.ReadAll(request.Body)
	closeErr := request.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	request.Body = &releasingBody{data: data}
	return data, nil
}

// releasingBody drops its reference to the guard's body copy as soon as the
// downstream OTLP handler has read it. pdata can then decode from its own copy
// without retaining both buffers for the duration of the request.
type releasingBody struct {
	data []byte
}

func (b *releasingBody) Read(destination []byte) (int, error) {
	if len(b.data) == 0 {
		b.data = nil
		return 0, io.EOF
	}
	written := copy(destination, b.data)
	b.data = b.data[written:]
	if len(b.data) == 0 {
		b.data = nil
		return written, io.EOF
	}
	return written, nil
}

func (b *releasingBody) Close() error {
	b.data = nil
	return nil
}

// writeHTTPError writes an OTLP status response. message must be short and must
// not repeat text of the request.
func writeHTTPError(response http.ResponseWriter, contentType string, statusCode int, message string) {
	grpcCode := codes.InvalidArgument
	if statusCode == http.StatusRequestEntityTooLarge {
		grpcCode = codes.ResourceExhausted
	}
	statusMessage := &spb.Status{Code: int32(grpcCode), Message: message}

	var body []byte
	if contentType == protobufContentType {
		body, _ = proto.Marshal(statusMessage)
	} else {
		body, _ = protojson.Marshal(statusMessage)
	}
	response.Header().Set("Content-Type", contentType)
	response.WriteHeader(statusCode)
	_, _ = response.Write(body)
}
