// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// defaultTopologySpans is the number of spans the tool returns when the agent does not
// set max_spans. A topology entry is far smaller than a span detail, so this is set
// apart from max_span_details_per_request and covers most traces whole.
const defaultTopologySpans = 200

// getTraceTopologyHandler implements the get_trace_topology MCP tool.
// This tool returns the structural tree of a trace showing parent-child relationships,
// timing, and error locations WITHOUT returning attributes or logs to keep the response compact.
type getTraceTopologyHandler struct {
	queryService     queryServiceGetTracesInterface
	maxTopologySpans int
}

// NewGetTraceTopologyHandler creates a new get_trace_topology handler and returns the handler function.
func NewGetTraceTopologyHandler(
	queryService *querysvc.QueryService,
	maxTopologySpans int,
) mcp.ToolHandlerFor[types.GetTraceTopologyInput, types.GetTraceTopologyOutput] {
	h := &getTraceTopologyHandler{
		queryService:     queryService,
		maxTopologySpans: maxTopologySpans,
	}
	return h.handle
}

// rawSpan holds the raw data for a single span before path computation.
type rawSpan struct {
	spanID    string
	parentID  string // empty string if this is a root span
	startNano int64  // used for sorting children by start time
	// pos and span reference the source span so the detail fields (service,
	// name, timing, status) can be materialized lazily in toTopologySpan, only
	// for the spans that survive the per-request cap rather than for every span.
	pos  jptrace.SpanIterPos
	span ptrace.Span
}

// handle processes the get_trace_topology tool request.
func (h *getTraceTopologyHandler) handle(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input types.GetTraceTopologyInput,
) (*mcp.CallToolResult, types.GetTraceTopologyOutput, error) {
	// Build query parameters (includes validation)
	params, err := h.buildQuery(input)
	if err != nil {
		return nil, types.GetTraceTopologyOutput{}, err
	}

	tracesIter := h.queryService.GetTraces(ctx, params)

	// AggregateTraces reassembles the full trace so TotalSpanCount counts every span and
	// the tree is built from all of them. Capping here, in container order, would drop a
	// root stored after its children and promote them to roots. The per-request cap is
	// applied later in the DFS walk, which keeps a DFS prefix: later roots and later
	// sibling subtrees are omitted, and TruncatedChildren only reports the depth cut.
	aggregatedIter := jptrace.AggregateTraces(tracesIter)

	var spans []rawSpan
	traceFound := false

	for trace, err := range aggregatedIter {
		if err != nil {
			return nil, types.GetTraceTopologyOutput{}, fmt.Errorf("failed to get trace: %w", err)
		}

		traceFound = true

		for pos, span := range jptrace.SpanIter(trace) {
			spans = append(spans, extractRawSpan(pos, span))
		}
	}

	if !traceFound {
		return nil, types.GetTraceTopologyOutput{}, errors.New("trace not found")
	}

	totalSpans := len(spans)
	// Walk one span past the cap: the walk is a DFS prefix, so a span beyond maxSpans
	// exists exactly when the cap, and not the depth limit, cut the list.
	maxSpans := h.maxSpans(input.MaxSpans)
	topology := h.buildFlatTopology(spans, input.Depth, maxSpans+1)
	truncated := len(topology) > maxSpans
	if truncated {
		topology = topology[:maxSpans]
	}

	output := types.GetTraceTopologyOutput{
		TraceID:        input.TraceID,
		TotalSpanCount: totalSpans,
		Truncated:      truncated,
		Spans:          topology,
	}

	return nil, output, nil
}

// maxSpans applies the tool's default and the server's cap to the max_spans the agent
// asks for; zero means the agent did not set it. A zero server cap means no cap, as in
// findTracesHandler.searchDepth; the config keeps its default when the setting is 0.
func (h *getTraceTopologyHandler) maxSpans(requested int) int {
	if requested == 0 {
		requested = defaultTopologySpans
	}
	if h.maxTopologySpans > 0 && requested > h.maxTopologySpans {
		requested = h.maxTopologySpans
	}
	return requested
}

// buildQuery converts GetTraceTopologyInput to querysvc.GetTraceParams.
func (*getTraceTopologyHandler) buildQuery(input types.GetTraceTopologyInput) (querysvc.GetTraceParams, error) {
	// Validate input
	if input.TraceID == "" {
		return querysvc.GetTraceParams{}, errors.New("trace_id is required")
	}
	if input.MaxSpans < 0 {
		return querysvc.GetTraceParams{}, errors.New("max_spans must not be negative")
	}

	traceID, err := jptrace.TraceIDFromString(input.TraceID)
	if err != nil {
		return querysvc.GetTraceParams{}, fmt.Errorf("invalid trace_id: %w", err)
	}

	return querysvc.GetTraceParams{
		TraceIDs: []tracestore.GetTraceParams{
			{TraceID: traceID},
		},
		RawTraces: false, // We want adjusted traces
	}, nil
}

// extractRawSpan captures the structural fields needed to build the topology
// tree and keeps a reference to the source span so its detail fields can be
// materialized later, only for the spans that are actually emitted.
func extractRawSpan(pos jptrace.SpanIterPos, span ptrace.Span) rawSpan {
	parentSpanID := ""
	if !span.ParentSpanID().IsEmpty() {
		parentSpanID = span.ParentSpanID().String()
	}

	return rawSpan{
		spanID:    span.SpanID().String(),
		parentID:  parentSpanID,
		startNano: span.StartTimestamp().AsTime().UnixNano(),
		pos:       pos,
		span:      span,
	}
}

// toTopologySpan materializes the detail fields for a span being emitted into
// the topology output. This is deliberately deferred from extractRawSpan so the
// work is only done for spans that survive the per-request cap.
func toTopologySpan(rs *rawSpan, path string, truncatedChildren int) types.TopologySpan {
	serviceName := ""
	if svc, ok := rs.pos.Resource.Resource().Attributes().Get("service.name"); ok {
		serviceName = svc.Str()
	}
	duration := rs.span.EndTimestamp().AsTime().Sub(rs.span.StartTimestamp().AsTime())
	return types.TopologySpan{
		Path:              path,
		Service:           serviceName,
		SpanName:          rs.span.Name(),
		SpanKind:          jptrace.SpanKindToString(rs.span.Kind()),
		StartTime:         rs.span.StartTimestamp().AsTime().Format(time.RFC3339Nano),
		DurationUs:        duration.Microseconds(),
		Status:            rs.span.Status().Code().String(),
		TruncatedChildren: truncatedChildren,
	}
}

// buildFlatTopology converts a flat slice of rawSpans into a depth-first ordered
// slice of TopologySpan where each span's Path encodes its ancestry as a
// slash-delimited sequence of span IDs from the root down to that span.
// Orphan spans (whose parent is absent from the trace) have their missing parent ID
// prepended to the path so the caller can identify the attachment point.
// When maxDepth > 0, spans beyond that depth are omitted and the last included
// ancestor records the count of excluded direct children in TruncatedChildren.
// Spans that no root reaches (a parent cycle, or a span that is its own parent) are
// walked in a second pass, earliest start time first, with the same parentID/spanID
// path as an orphan. A span that hangs off a cycle and starts before the cycle's own
// spans is therefore listed first, as its own parentID/spanID entry. Spans that the
// first pass left out because of maxDepth or maxSpans are not pulled back in.
func (h *getTraceTopologyHandler) buildFlatTopology(spans []rawSpan, maxDepth, maxSpans int) []types.TopologySpan {
	// Create a map of span ID to span pointer for quick lookup. Only the first span
	// with a given ID is kept, so each kept span is the child of at most one other
	// span and no cycle can be reached from a root.
	byID := make(map[string]*rawSpan, len(spans))
	unique := make([]*rawSpan, 0, len(spans))
	for i := range spans {
		if _, ok := byID[spans[i].spanID]; ok {
			continue
		}
		byID[spans[i].spanID] = &spans[i]
		unique = append(unique, &spans[i])
	}

	// Build parent-child relationships; collect roots (parent absent from trace)
	childrenOf := make(map[string][]*rawSpan)
	var roots []*rawSpan
	for _, s := range unique {
		if s.parentID != "" && byID[s.parentID] != nil {
			childrenOf[s.parentID] = append(childrenOf[s.parentID], s)
		} else {
			roots = append(roots, s)
		}
	}

	// Sort roots and children by start time for a deterministic, meaningful order
	sortByStartNano(roots)
	for k := range childrenOf {
		sortByStartNano(childrenOf[k])
	}

	// DFS from each root to produce the flat list. The output is capped at
	// maxSpans, so do not preallocate for the whole trace when it is set.
	capacity := len(unique)
	if maxSpans > 0 && maxSpans < capacity {
		capacity = maxSpans
	}
	result := make([]types.TopologySpan, 0, capacity)
	visited := make(map[string]struct{}, len(unique))
	for _, root := range roots {
		if maxSpans > 0 && len(result) >= maxSpans {
			break
		}
		// For orphans (has a parentID but parent not in trace), prepend the missing
		// parent ID to the path so the caller can identify the attachment point.
		var rootPath string
		if root.parentID != "" {
			rootPath = root.parentID + "/" + root.spanID
		} else {
			rootPath = root.spanID
		}
		h.dfs(root, rootPath, 1, maxDepth, maxSpans, childrenOf, visited, &result)
	}
	if maxSpans > 0 && len(result) >= maxSpans {
		return result
	}

	// Spans in a parent cycle, or that list themselves as their parent, have no root
	// above them, so the walk above never reaches them although TotalSpanCount counts
	// them. Walk them too, starting from the earliest unreached span, with the same
	// parentID/spanID path as an orphan. Spans the walk above left out because of
	// maxDepth or maxSpans are reachable from a root, so they are not pulled back in.
	reached := make(map[string]struct{}, len(unique))
	for _, root := range roots {
		markReachable(root, childrenOf, reached)
	}
	var unreached []*rawSpan
	for _, s := range unique {
		if _, ok := reached[s.spanID]; !ok {
			unreached = append(unreached, s)
		}
	}
	sortByStartNano(unreached)
	for _, s := range unreached {
		if maxSpans > 0 && len(result) >= maxSpans {
			break
		}
		if _, ok := reached[s.spanID]; ok {
			continue
		}
		markReachable(s, childrenOf, reached)
		h.dfs(s, s.parentID+"/"+s.spanID, 1, maxDepth, maxSpans, childrenOf, visited, &result)
	}
	return result
}

// markReachable adds span and every span below it to reached, ignoring maxDepth and
// maxSpans. It is iterative and expands each span ID once, so cycles and long
// chains are fine.
func markReachable(span *rawSpan, childrenOf map[string][]*rawSpan, reached map[string]struct{}) {
	stack := []*rawSpan{span}
	for len(stack) > 0 {
		s := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, ok := reached[s.spanID]; ok {
			continue
		}
		reached[s.spanID] = struct{}{}
		stack = append(stack, childrenOf[s.spanID]...)
	}
}

// dfs appends the current span to result and then recurses into its children.
// When maxDepth > 0 and the current span is at the depth limit, its children
// are counted but not visited, and TruncatedChildren is set on the emitted span.
// When maxSpans > 0, callers stop the walk once result holds that many spans, so the
// output is a DFS prefix: later roots and later sibling subtrees are omitted, while
// TruncatedChildren stays the depth signal.
// A span ID already in visited is skipped, so a cycle in childrenOf cannot
// make the walk loop.
func (h *getTraceTopologyHandler) dfs(
	span *rawSpan,
	path string,
	depth int,
	maxDepth int,
	maxSpans int,
	childrenOf map[string][]*rawSpan,
	visited map[string]struct{},
	result *[]types.TopologySpan,
) {
	if maxDepth > 0 && depth > maxDepth {
		return
	}
	if _, ok := visited[span.spanID]; ok {
		return
	}
	visited[span.spanID] = struct{}{}

	// Count the children that will not be visited because of maxDepth, so the
	// caller can tell a leaf from a subtree that was cut off here. A child that
	// closes a cycle is already in the output and is not counted.
	truncated := 0
	if maxDepth > 0 && depth >= maxDepth {
		for _, child := range childrenOf[span.spanID] {
			if _, ok := visited[child.spanID]; !ok {
				truncated++
			}
		}
	}

	*result = append(*result, toTopologySpan(span, path, truncated))

	// Recursively process children if above the depth limit
	if truncated == 0 {
		for _, child := range childrenOf[span.spanID] {
			if maxSpans > 0 && len(*result) >= maxSpans {
				break
			}
			h.dfs(child, path+"/"+child.spanID, depth+1, maxDepth, maxSpans, childrenOf, visited, result)
		}
	}
}

// sortByStartNano sorts a slice of rawSpan pointers by ascending start timestamp.
// Spans with equal timestamps are further ordered by span ID to make the sort
// deterministic regardless of the original collection order.
func sortByStartNano(spans []*rawSpan) {
	slices.SortStableFunc(spans, func(a, b *rawSpan) int {
		if a.startNano != b.startNano {
			return cmp.Compare(a.startNano, b.startNano)
		}
		return cmp.Compare(a.spanID, b.spanID)
	})
}
