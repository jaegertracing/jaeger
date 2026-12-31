// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

// Package fixtures holds the test fixtures of RFC 0023. A fixture is a YAML
// file that people edit, and two files generated from it that implementations
// in any language read: the trace in OTLP JSON and the expected output in JSON.
package fixtures

import (
	"bytes"
	"cmp"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.yaml.in/yaml/v3"

	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

//go:generate go run ./materialize

const (
	specSuffix     = ".yaml"
	tracesSuffix   = ".otlp.json"
	expectedSuffix = ".expected.json"
)

//go:embed *.yaml *.json
var files embed.FS

// traceStart is the time at which the trace of every fixture starts.
var traceStart = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

// spanKinds maps the kind of a span in a trace spec to the OTLP span kind.
var spanKinds = map[string]ptrace.SpanKind{
	"":         ptrace.SpanKindUnspecified,
	"internal": ptrace.SpanKindInternal,
	"server":   ptrace.SpanKindServer,
	"client":   ptrace.SpanKindClient,
	"producer": ptrace.SpanKindProducer,
	"consumer": ptrace.SpanKindConsumer,
}

// spec is the content of the YAML file of a fixture.
type spec struct {
	Trace  []spanSpec `yaml:"trace"`
	Expect Expected   `yaml:"expect"`
}

// spanSpec is one span of a trace spec. It has only the fields that the rules
// of RFC 0023 read.
type spanSpec struct {
	// ID is a short readable string, from which derivedSpanID derives the OTLP span ID.
	ID       string `yaml:"id"`
	Parent   string `yaml:"parent"`
	Service  string `yaml:"service"`
	Instance string `yaml:"instance"`
	// Kind is empty for a span of unspecified kind.
	Kind string `yaml:"kind"`
	// Start is the start time in milliseconds from the start of the trace. The
	// first span starts at zero by default, and each later span
	// one millisecond after the start of the span listed before it.
	Start *int `yaml:"start"`
	// Duration is the duration in milliseconds. It defaults to zero.
	Duration int `yaml:"duration"`
	// Error reports whether the span has an error status.
	Error bool `yaml:"error"`
	// Name defaults to the ID.
	Name string `yaml:"name"`
	// Attributes holds the string attributes of the span.
	Attributes map[string]string `yaml:"attributes"`
}

// Expected is the expected output of the derivations that a fixture states.
// In the YAML file its span IDs are readable IDs. In the generated file and in
// the value that ReadExpected returns they are OTLP span IDs in hex.
type Expected struct {
	// SpanIDs maps each readable span ID to its OTLP span ID in hex, so that a
	// failure can be traced back to a line of the YAML file.
	SpanIDs map[string]string `yaml:"-" json:"spanIds"`
	// Nodes holds the service nodes in the order that RFC 0023, section 5.3
	// gives. The YAML file states them in that order.
	Nodes []ServiceNode `yaml:"nodes" json:"nodes"`
	// Links is sorted by caller and then by callee.
	Links []Link `yaml:"links" json:"links,omitempty"`
	// Graphs holds the expected output of the graph derivations that the
	// fixture states, by derivation name.
	Graphs map[string][]MergedNode `yaml:"graphs" json:"graphs,omitempty"`
	// Paths holds the expected output of the paths derivation: each path is a
	// list of node keys, and a node key is a list of values.
	Paths [][][]string `yaml:"paths" json:"paths,omitempty"`
}

// ServiceNode is the expected output of the nodes derivation for one service node.
type ServiceNode struct {
	// EntrySpan is empty for a synthetic service node.
	EntrySpan string `yaml:"entry" json:"entry,omitempty"`
	// Spans holds every span of the service node, the entry span included,
	// sorted by start time and then by ID. The YAML file states the spans in
	// that order.
	Spans []string `yaml:"spans" json:"spans,omitempty"`
	// Parent is the entry span of the parent service node.
	Parent     string `yaml:"parent" json:"parent,omitempty"`
	CallerSpan string `yaml:"caller" json:"caller,omitempty"`
	// IsSynthetic reports whether the service node stands for a callee that
	// reported no spans. The YAML file states the service of such a service node.
	IsSynthetic bool `yaml:"synthetic" json:"synthetic,omitempty"`
	// For a service node with an entry span, Service, Instance and Endpoint are
	// copied from the entry span when the fixture is materialized, and the YAML
	// file does not state them. For a synthetic service node, the YAML file
	// states Service, and Endpoint is copied from the caller span.
	Service  string `yaml:"service" json:"service"`
	Instance string `yaml:"-" json:"instance,omitempty"`
	Endpoint string `yaml:"-" json:"endpoint"`
}

// MergedNode is the expected output of a graph derivation for one merged node.
type MergedNode struct {
	// Key is the node key, which is a list of values.
	Key []string `yaml:"key" json:"key"`
	// ParentIndex is the position of the parent merged node in the list,
	// counted from zero. It is absent for a merged node without a parent.
	ParentIndex *int `yaml:"parent" json:"parent,omitempty"`
	Count       int  `yaml:"count" json:"count"`
	IsSynthetic bool `yaml:"synthetic" json:"synthetic,omitempty"`
	// Duration and SelfTime are in milliseconds in the YAML file and in
	// nanoseconds in the generated file.
	Duration int64 `yaml:"duration" json:"durationNanos,omitempty"`
	SelfTime int64 `yaml:"selfTime" json:"selfTimeNanos,omitempty"`
	Errors   int   `yaml:"errors" json:"errors,omitempty"`
}

// Link is the expected output of the links derivation for one pair of node keys.
type Link struct {
	// Caller and Callee are node keys, which are lists of values.
	Caller []string `yaml:"caller" json:"caller"`
	Callee []string `yaml:"callee" json:"callee"`
	Hops   int      `yaml:"hops" json:"hops"`
}

// Names returns the identifiers of all fixtures, sorted.
func Names() []string {
	var names []string
	entries, _ := fs.ReadDir(files, ".") // the root of an embed.FS can always be read
	for _, entry := range entries {
		if name, ok := strings.CutSuffix(entry.Name(), specSuffix); ok {
			names = append(names, name)
		}
	}
	return names
}

// ReadTraces returns the trace of a fixture from its generated OTLP JSON file.
func ReadTraces(name string) (ptrace.Traces, error) {
	data, err := files.ReadFile(name + tracesSuffix)
	if err != nil {
		return ptrace.Traces{}, err
	}
	return (&ptrace.JSONUnmarshaler{}).UnmarshalTraces(data)
}

// ReadExpected returns the expected output of a fixture from its generated JSON file.
func ReadExpected(name string) (Expected, error) {
	var expected Expected
	data, err := files.ReadFile(name + expectedSuffix)
	if err != nil {
		return expected, err
	}
	err = json.Unmarshal(data, &expected)
	return expected, err
}

// derivedSpanID derives an OTLP span ID from the readable span ID of a trace spec.
func derivedSpanID(readableID string) pcommon.SpanID {
	idHash := fnv.New64a()
	_, _ = idHash.Write([]byte(readableID)) // a hash.Hash never returns an error
	return pcommon.SpanID(idHash.Sum(nil))
}

// GeneratedFiles materializes the YAML file of every fixture and returns the content
// of the generated files by file name.
func GeneratedFiles() (map[string][]byte, error) {
	generated := make(map[string][]byte)
	for _, name := range Names() {
		data, err := files.ReadFile(name + specSuffix)
		if err != nil {
			return nil, err
		}
		traces, expected, err := materialize(name, data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		generated[name+tracesSuffix] = traces
		generated[name+expectedSuffix] = expected
	}
	return generated, nil
}

// materialize turns the YAML file of one fixture into the content of its two
// generated files.
func materialize(name string, specYAML []byte) (tracesJSON []byte, expectedJSON []byte, err error) {
	var fixtureSpec spec
	decoder := yaml.NewDecoder(bytes.NewReader(specYAML))
	decoder.KnownFields(true)
	if err := decoder.Decode(&fixtureSpec); err != nil {
		return nil, nil, err
	}
	traces, err := fixtureSpec.traces(name)
	if err != nil {
		return nil, nil, err
	}
	compactJSON, err := (&ptrace.JSONMarshaler{}).MarshalTraces(traces)
	if err != nil {
		return nil, nil, err
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, compactJSON, "", "  "); err != nil {
		return nil, nil, err
	}
	indented.WriteByte('\n')

	expectedJSON, err = json.MarshalIndent(fixtureSpec.expected(), "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return indented.Bytes(), append(expectedJSON, '\n'), nil
}

// traces renders the trace spec as OTLP, with one resource for each service
// instance in the order of first appearance.
func (s spec) traces(fixtureName string) (ptrace.Traces, error) {
	idHash := fnv.New128a()
	_, _ = idHash.Write([]byte(fixtureName)) // a hash.Hash never returns an error
	traceID := pcommon.TraceID(idHash.Sum(nil))

	type instanceKey struct{ service, instance string }
	traces := ptrace.NewTraces()
	spansByInstance := make(map[instanceKey]ptrace.SpanSlice)
	// startMillis is the start time of the span listed before, so the first
	// span starts at zero by default.
	startMillis := -1
	for i := range s.Trace {
		spanSpec := &s.Trace[i]
		kind, ok := spanKinds[spanSpec.Kind]
		if !ok {
			return traces, fmt.Errorf("span %s has unknown kind %q", spanSpec.ID, spanSpec.Kind)
		}
		key := instanceKey{
			service:  spanSpec.Service,
			instance: spanSpec.Instance,
		}
		spans, ok := spansByInstance[key]
		if !ok {
			resourceSpans := traces.ResourceSpans().AppendEmpty()
			attributes := resourceSpans.Resource().Attributes()
			attributes.PutStr(otelsemconv.ServiceNameKey, spanSpec.Service)
			if spanSpec.Instance != "" {
				attributes.PutStr(otelsemconv.ServiceInstanceIDKey, spanSpec.Instance)
			}
			spans = resourceSpans.ScopeSpans().AppendEmpty().Spans()
			spansByInstance[key] = spans
		}
		span := spans.AppendEmpty()
		span.SetTraceID(traceID)
		span.SetSpanID(derivedSpanID(spanSpec.ID))
		if spanSpec.Parent != "" {
			span.SetParentSpanID(derivedSpanID(spanSpec.Parent))
		}
		span.SetKind(kind)
		span.SetName(spanSpec.name())
		for _, key := range slices.Sorted(maps.Keys(spanSpec.Attributes)) {
			span.Attributes().PutStr(key, spanSpec.Attributes[key])
		}
		startMillis++
		if spanSpec.Start != nil {
			startMillis = *spanSpec.Start
		}
		start := traceStart.Add(time.Duration(startMillis) * time.Millisecond)
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		end := start.Add(time.Duration(spanSpec.Duration) * time.Millisecond)
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(end))
		if spanSpec.Error {
			span.Status().SetCode(ptrace.StatusCodeError)
		}
	}
	return traces, nil
}

func (s spanSpec) name() string {
	if s.Name == "" {
		return s.ID
	}
	return s.Name
}

// expected returns the expected output of the spec with every readable span ID
// replaced by its OTLP span ID, and in the order that Expected documents.
func (s spec) expected() Expected {
	derivedID := func(readableID string) string {
		if readableID == "" {
			return ""
		}
		spanID := derivedSpanID(readableID)
		return hex.EncodeToString(spanID[:])
	}
	spansByID := make(map[string]spanSpec)
	expected := Expected{SpanIDs: make(map[string]string)}
	for i := range s.Trace {
		spanSpec := &s.Trace[i]
		spansByID[spanSpec.ID] = *spanSpec
		expected.SpanIDs[spanSpec.ID] = derivedID(spanSpec.ID)
	}
	for i := range s.Expect.Nodes {
		serviceNode := &s.Expect.Nodes[i]
		derivedServiceNode := ServiceNode{
			EntrySpan:   derivedID(serviceNode.EntrySpan),
			Parent:      derivedID(serviceNode.Parent),
			CallerSpan:  derivedID(serviceNode.CallerSpan),
			IsSynthetic: serviceNode.IsSynthetic,
		}
		if serviceNode.IsSynthetic {
			derivedServiceNode.Service = serviceNode.Service
			derivedServiceNode.Endpoint = spansByID[serviceNode.CallerSpan].name()
		} else {
			entry := spansByID[serviceNode.EntrySpan]
			derivedServiceNode.Service = entry.Service
			derivedServiceNode.Instance = entry.Instance
			derivedServiceNode.Endpoint = entry.name()
		}
		for _, readableID := range serviceNode.Spans {
			derivedServiceNode.Spans = append(derivedServiceNode.Spans, derivedID(readableID))
		}
		expected.Nodes = append(expected.Nodes, derivedServiceNode)
	}
	expected.Links = append(expected.Links, s.Expect.Links...)
	slices.SortFunc(expected.Links, func(a, b Link) int {
		return cmp.Or(slices.Compare(a.Caller, b.Caller), slices.Compare(a.Callee, b.Callee))
	})
	for name, mergedNodes := range s.Expect.Graphs {
		if expected.Graphs == nil {
			expected.Graphs = make(map[string][]MergedNode)
		}
		// The YAML file states durations in milliseconds.
		derivedMergedNodes := slices.Clone(mergedNodes)
		for i := range derivedMergedNodes {
			derivedMergedNodes[i].Duration *= int64(time.Millisecond)
			derivedMergedNodes[i].SelfTime *= int64(time.Millisecond)
		}
		expected.Graphs[name] = derivedMergedNodes
	}
	expected.Paths = s.Expect.Paths
	return expected
}
