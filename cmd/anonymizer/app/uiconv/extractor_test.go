// Copyright (c) 2020 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package uiconv

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/uimodel"
)

type UITrace struct {
	Data []model.Trace
}

func TestExtractorTraceSuccess(t *testing.T) {
	const shortID = "2be38093ead7a083"
	const fullID = "00000000000000002be38093ead7a083"

	for _, inputID := range []string{shortID, fullID} {
		t.Run(inputID, func(t *testing.T) {
			outputFile := filepath.Join(t.TempDir(), "trace.json")
			err := Extract(Config{
				CapturedFile: "fixtures/trace_success.json",
				UIFile:       outputFile,
				TraceID:      inputID,
			}, zap.NewNop())
			require.NoError(t, err)

			var result struct {
				Data []uimodel.Trace `json:"data"`
			}
			loadJSON(t, outputFile, &result)
			require.Len(t, result.Data, 1)
			trace := result.Data[0]
			require.Len(t, trace.Spans, 2)
			assert.Equal(t, uimodel.TraceID(fullID), trace.TraceID)

			for _, span := range trace.Spans {
				assert.Equal(t, uimodel.TraceID(fullID), span.TraceID)
				require.Len(t, span.References, 1)
				assert.Equal(t, uimodel.TraceID(fullID), span.References[0].TraceID)
				require.NotEmpty(t, span.Tags)
				assert.Equal(t, model.SpanKindKey, span.Tags[0].Key)
			}
		})
	}
}

func TestExtractorInvalidTraceID(t *testing.T) {
	outputFile := filepath.Join(t.TempDir(), "trace.json")
	err := Extract(Config{
		CapturedFile: "fixtures/trace_success.json",
		UIFile:       outputFile,
		TraceID:      "xyz",
	}, zap.NewNop())
	require.ErrorContains(t, err, "invalid trace ID")
	require.NoFileExists(t, outputFile)
}

func TestExtractorTraceOutputFileError(t *testing.T) {
	inputFile := "fixtures/trace_success.json"
	outputFile := "fixtures/trace_success_ui_anonymized.json"
	defer os.Remove(outputFile)

	reader, err := newSpanReader(inputFile, zap.NewNop())
	require.NoError(t, err)

	err = os.Chmod("fixtures", 0o000)
	require.NoError(t, err)
	defer os.Chmod("fixtures", 0o755)

	_, err = newExtractor(
		outputFile,
		"2be38093ead7a083",
		reader,
		zap.NewNop(),
	)
	require.ErrorContains(t, err, "cannot create output file")
}

func TestExtractorTraceScanError(t *testing.T) {
	inputFile := "fixtures/trace_scan_error.json"
	outputFile := "fixtures/trace_scan_error_ui_anonymized.json"
	defer os.Remove(outputFile)

	reader, err := newSpanReader(inputFile, zap.NewNop())
	require.NoError(t, err)

	extractor, err := newExtractor(
		outputFile,
		"2be38093ead7a083",
		reader,
		zap.NewNop(),
	)
	require.NoError(t, err)

	err = extractor.Run()
	require.ErrorContains(t, err, "failed when scanning the file")
}

func loadJSON(t *testing.T, fileName string, i any) {
	b, err := os.ReadFile(fileName)
	require.NoError(t, err)
	err = json.Unmarshal(b, i)
	require.NoError(t, err, "Failed to parse json fixture file %s", fileName)
}
