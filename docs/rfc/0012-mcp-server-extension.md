# RFC 0012: MCP Server Extension for Jaeger

- **Status:** Implemented — graduated into [ADR-002](../adr/002-mcp-server.md); tool routing superseded by [RFC 0008](./0008-ai-gateway-mcp-tool-routing.md)
- **Author:** Yuri Shkuro
- **Created:** 2026-01-03 (header date in ADR-002: 2026-01-23)
- **Last Updated:** 2026-07-25
- **Delivered by:** [#8423](https://github.com/jaegertracing/jaeger/pull/8423)
- **Provenance:** Extracted from [ADR-002](../adr/002-mcp-server.md) on 2026-07-25. It was originally written as that ADR in commit `e91d0282d`, before `docs/rfc/` existed, and is a proposal rather than a decision record. The design below is preserved as written in January 2026 — including its present tense and the standalone `jaeger_mcp` extension it proposes, which no longer exists. ADR-002 records which of its decisions still hold; [RFC 0008](./0008-ai-gateway-mcp-tool-routing.md) owns tool routing.

---

## Abstract

Distributed traces are too large to load into an LLM's context window: a single trace may carry thousands of spans, and dumping one wholesale is both impractical and counterproductive. This RFC proposes exposing Jaeger's query capabilities to LLM agents through a Model Context Protocol server, built as an OpenTelemetry Collector extension, whose tools implement *progressive disclosure* — search, then map topology, then find the critical path, then inspect individual spans — so an agent can reason its way to the relevant span without ever holding a whole trace.

## 1. Motivation
Large Language Models (LLMs) are increasingly being used as assistants for debugging and analyzing distributed systems. Jaeger, as a distributed tracing platform, contains rich observability data that could help LLMs diagnose issues in microservice architectures. However, distributed traces can be massive—a single trace might contain hundreds or thousands of spans—and loading full trace data directly into an LLM's context window is impractical and often counterproductive.

The [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) is an open standard that facilitates integration between LLM applications and external data sources. MCP defines a structured way for AI agents to discover and invoke tools, access resources, and receive responses in a format optimized for LLM consumption.

### Progressive Disclosure Architecture

The key insight driving this design is **progressive disclosure**: rather than dumping entire traces into an LLM context, we provide tools that allow the LLM to follow a guided "drill-down" workflow:

1. **Search** → Find candidate traces matching specific criteria (service, time range, attributes, duration)
2. **Map** → Visualize trace structure (topology) without loading attribute data
3. **Diagnose** → Identify the critical execution path that contributed to latency
4. **Inspect** → Load full details only for specific, suspicious spans

This approach prevents context-window exhaustion and forces structured reasoning.

### Dependencies

The official MCP Go SDK is available at [`github.com/modelcontextprotocol/go-sdk`](https://pkg.go.dev/github.com/modelcontextprotocol/go-sdk/mcp), maintained in collaboration with Google. This SDK supports:
- Tool registration with JSON schema validation
- StdIO and HTTP transports (including Streamable HTTP)
- Server-Sent Events (SSE) for real-time updates
- Concurrent session management

### Existing Infrastructure

Jaeger already provides most of the backend functionality needed:

| MCP Tool | Existing Jaeger Component | Notes |
|----------|---------------------------|-------|
| `get_services` | `QueryService.GetServices()` | Direct mapping |
| `search_traces` | `QueryService.FindTraces()` | Returns metadata; needs filtering |
| `get_trace_topology` | `QueryService.GetTrace()` | Needs post-processing to strip attributes |
| `get_span_details` | `QueryService.GetTrace()` | Needs span-level filtering |
| `get_trace_errors` | `QueryService.GetTrace()` | Needs error status filtering |
| `get_critical_path` | **Not available in backend** | Only exists in UI (TypeScript) |

> [!IMPORTANT]
> The critical path algorithm currently exists only in the Jaeger UI codebase ([`jaeger-ui/packages/jaeger-ui/src/components/TracePage/CriticalPath/index.tsx`](../../jaeger-ui/packages/jaeger-ui/src/components/TracePage/CriticalPath/index.tsx)). This algorithm must be re-implemented in Go for the MCP server.

### Extension Architecture

Following the pattern established by `jaegerquery`, the MCP server will be implemented as an OpenTelemetry Collector extension. This provides:
- Lifecycle management (Start/Shutdown)
- Configuration validation
- Dependency injection via `jaegerquery` extension
- Separate HTTP/SSE endpoint for MCP protocol

> [!NOTE]
> The MCP extension retrieves the `QueryService` instance from the `jaegerquery` extension via the `jaegerquery.Extension` interface and `GetExtension()` helper (see `cmd/jaeger/internal/extension/jaegerquery/extension.go`).

## 2. Design

### MCP Tools Specification

```yaml
tools:
  - name: get_services
    description: List available service names. Use this first to discover valid service names for search_traces.
    input_schema:
      pattern: string (optional) - Filter services by pattern (substring match). Future: may support regex or semantic search.
      limit: integer (optional, default: 100) - Maximum number of services to return
    output: List of service names (strings)

  - name: get_span_names
    description: List available span names for a service. Useful for discovering valid span names before using search_traces.
    input_schema:
      service_name: string (required) - Filter by service name. Use get_services to discover valid names.
      pattern: string (optional) - Optional regex pattern to filter span names
      span_kind: string (optional) - Optional span kind filter (e.g., SERVER, CLIENT, PRODUCER, CONSUMER, INTERNAL)
      limit: integer (optional, default: 100) - Maximum number of span names to return
    output: List of span names with span kind information

  - name: search_traces
    description: Find traces matching service, time, attributes, and duration criteria. Returns metadata only.
    input_schema:
      start_time_min: string (optional, default: "-1h") - Start of time interval. Supports RFC3339 or relative (e.g., "-1h", "-30m")
      start_time_max: string (optional) - End of time interval. Supports RFC3339 or relative (e.g., "now", "-1m"). Default: now
      service_name: string (required) - Filter by service name. Use get_services to discover valid names.
      span_name: string (optional) - Filter by span name. Use get_span_names to discover valid names.
      attributes: object (optional) - Key-value pairs to match against span/resource attributes (e.g., {"http.status_code": "500"})
      with_errors: boolean (optional) - If true, only return traces containing error spans
      duration_min: duration string (optional, e.g., "2s", "100ms")
      duration_max: duration string (optional)
      search_depth: integer (optional, default: 10, max: server-configured via MaxSearchResults) - Maximum search depth. Depending on the storage backend, this may behave like a limit, but it is not guaranteed to be an exact SQL-style LIMIT.
    output: List of trace summaries (trace_id, service_count, span_count, duration, has_errors)

  - name: get_trace_topology
    description: Get the structural overview of a trace as a flat, depth-first span list. Each span includes a 'path' field encoding ancestry as slash-delimited span IDs. Does NOT return attributes or logs.
    input_schema:
      trace_id: string (required)
      depth: integer (optional, default: 0) - Maximum depth of the tree. 0 for full tree.
    output: Flat list of spans with path, service, span_name, start_time, duration_us, status

  - name: get_critical_path
    description: Identify the sequence of spans forming the critical latency path (the blocking execution path).
    input_schema:
      trace_id: string (required)
    output: Ordered list of spans on the critical path with timing information

  - name: get_span_details
    description: Fetch full details (attributes, events, links, status) for specific spans.
    input_schema:
      trace_id: string (required)
      span_ids: string[] (required, max 20)
    output: Full OTLP span data for requested spans

  - name: get_trace_errors
    description: List spans with error status. Use get_span_details for attributes, events, and links.
    input_schema:
      trace_id: string (required)
    output: Compact listing of error spans (span id, parent span id, service, span name, start time, status message)
```

### Sample Tool Outputs

#### get_services

Returns available service names for use in `search_traces`.

**Input:**
```json
{
  "pattern": "payment",        // optional: substring filter
  "limit": 100                 // optional: max results (default: 100)
}
```

**Output:**
```json
{
  "services": ["payment-service", "payment-gateway", "payment-processor"]
}
```

---

#### search_traces

Find traces matching criteria. Returns lightweight metadata only (no attributes/events).

**Input:**
```json
{
  "start_time_min": "-1h",           // required: RFC3339 or relative
  "start_time_max": "now",           // optional: default "now"
  "service_name": "frontend",        // required
  "span_name": "/api/checkout",      // optional
  "attributes": {                    // optional: match span/resource attributes
    "http.status_code": "500",
    "user.id": "12345"
  },
  "with_errors": true,               // optional: filter to error traces
  "duration_min": "2s",              // optional
  "duration_max": "10s",             // optional
  "search_depth": 10                 // optional: default 10, max server-configured MaxSearchResults
}
```

> [!NOTE]
> The MCP `search_traces` tool uses `search_depth`. Jaeger parameter names vary by API: some HTTP query examples use `limit`, while the v3 `/api/v3/traces` endpoint uses `query.num_traces`, which maps to MCP `search_depth`. Examples from Jaeger APIs are therefore not directly interchangeable with MCP tool inputs without adjusting parameter names.

**Output:**
```json
{
  "traces": [
    {
      "trace_id": "1a2b3c4d5e6f7890",
      "root_service": "frontend",
      "root_span_name": "/api/checkout",
      "start_time": "2024-01-15T10:30:00Z",
      "duration_us": 2450000,
      "span_count": 47,
      "service_count": 8,
      "has_errors": true
    }
  ]
}
```

---

#### get_trace_topology

Returns the structural skeleton of a trace as a flat, depth-first ordered list of spans. The `path` field on each span encodes parent-child relationships as a slash-delimited sequence of span IDs from the root to that span. Does **not** include attributes or events, keeping the response small for LLM context.

**Input:**
```json
{
  "trace_id": "1a2b3c4d5e6f7890"
}
```

**Output:**
```json
{
  "trace_id": "1a2b3c4d5e6f7890",
  "spans": [
    {
      "path": "span_A",
      "service": "frontend",
      "span_name": "/api/checkout",
      "start_time": "2024-01-15T10:30:00Z",
      "duration_us": 2450000,
      "status": "OK"
    },
    {
      "path": "span_A/span_B",
      "service": "cart-service",
      "span_name": "getCart",
      "start_time": "2024-01-15T10:30:00.050Z",
      "duration_us": 120000,
      "status": "OK"
    },
    {
      "path": "span_A/span_C",
      "service": "payment-service",
      "span_name": "processPayment",
      "start_time": "2024-01-15T10:30:00.200Z",
      "duration_us": 2200000,
      "status": "ERROR"
    },
    {
      "path": "span_A/span_C/span_D",
      "service": "payment-gateway",
      "span_name": "chargeCard",
      "start_time": "2024-01-15T10:30:00.250Z",
      "duration_us": 2100000,
      "status": "ERROR"
    }
  ]
}
```

---

#### get_critical_path

Returns the sequence of spans that form the critical latency path—the "blocking" execution path that directly contributed to total trace duration.

**Input:**
```json
{
  "trace_id": "1a2b3c4d5e6f7890"
}
```

**Output:**
```json
{
  "trace_id": "1a2b3c4d5e6f7890",
  "total_duration_us": 2450000,
  "critical_path_duration_us": 2450000,
  "segments": [
    {
      "span_id": "span_A",
      "service": "frontend",
      "span_name": "/api/checkout",
      "self_time_us": 50000,
      "start_offset_us": 0,
      "end_offset_us": 50000
    },
    {
      "span_id": "span_C",
      "service": "payment-service",
      "span_name": "processPayment",
      "self_time_us": 100000,
      "start_offset_us": 50000,
      "end_offset_us": 150000
    },
    {
      "span_id": "span_D",
      "service": "payment-gateway",
      "span_name": "chargeCard",
      "self_time_us": 2100000,
      "start_offset_us": 150000,
      "end_offset_us": 2250000
    },
    {
      "span_id": "span_A",
      "service": "frontend",
      "span_name": "/api/checkout",
      "self_time_us": 200000,
      "start_offset_us": 2250000,
      "end_offset_us": 2450000
    }
  ]
}
```

> [!NOTE]
> A span may appear multiple times on the critical path (e.g., `span_A` above) if it has work both before and after its children execute.

---

#### get_span_details

Fetch full OTLP span data for specific spans. Use this only after identifying suspicious spans via topology or critical path.

**Input:**
```json
{
  "trace_id": "1a2b3c4d5e6f7890",
  "span_ids": ["span_C", "span_D"]   // max 20 spans
}
```

**Output:**
```json
{
  "trace_id": "1a2b3c4d5e6f7890",
  "spans": [
    {
      "span_id": "span_C",
      "trace_id": "1a2b3c4d5e6f7890",
      "parent_span_id": "span_A",
      "service": "payment-service",
      "span_name": "processPayment",
      "start_time": "2024-01-15T10:30:00.200Z",
      "duration_us": 2200000,
      "status": {
        "code": "ERROR",
        "message": "Upstream service timeout"
      },
      "attributes": {
        "http.method": "POST",
        "http.url": "http://payment-gateway/charge",
        "http.status_code": "504",
        "retry.count": "3"
      },
      "events": [
        {
          "name": "retry_attempt",
          "timestamp": "2024-01-15T10:30:00.700Z",
          "attributes": {"attempt": "1"}
        },
        {
          "name": "retry_attempt",
          "timestamp": "2024-01-15T10:30:01.200Z",
          "attributes": {"attempt": "2"}
        }
      ],
      "links": []
    },
    {
      "span_id": "span_D",
      "trace_id": "1a2b3c4d5e6f7890",
      "parent_span_id": "span_C",
      "service": "payment-gateway",
      "span_name": "chargeCard",
      "start_time": "2024-01-15T10:30:00.250Z",
      "duration_us": 2100000,
      "status": {
        "code": "ERROR",
        "message": "Connection timeout to payment processor"
      },
      "attributes": {
        "db.system": "postgresql",
        "db.statement": "SELECT * FROM transactions WHERE...",
        "net.peer.name": "payment-db.internal",
        "net.peer.port": "5432"
      },
      "events": [],
      "links": []
    }
  ]
}
```

---

#### get_trace_errors

Lists the error spans in a trace. Call `get_span_details` with the returned span IDs for attributes, events, and links.

**Input:**
```json
{
  "trace_id": "1a2b3c4d5e6f7890"
}
```

**Output:**
```json
{
  "trace_id": "1a2b3c4d5e6f7890",
  "total_error_count": 2,
  "spans": [
    {
      "span_id": "span_C",
      "parent_span_id": "span_A",
      "service": "payment-service",
      "span_name": "/charge",
      "start_time": "2024-01-15T10:30:00.150Z",
      "status_message": "card declined"
    }
    // Contains only spans where status.code == "ERROR", possibly truncated to the server limit
  ]
}
```

### Configuration

```yaml
extensions:
  jaeger_mcp:
    # HTTP endpoint for MCP protocol (Streamable HTTP transport)
    http:
      endpoint: "0.0.0.0:16687"

    # Server identification for MCP protocol
    server_name: "jaeger"
    server_version: "${version}"

    # Limits
    max_span_details_per_request: 20
    max_search_results: 100
```

### Extension Directory Structure

```
cmd/jaeger/internal/extension/jaegermcp/
├── README.md
├── config.go            # Configuration struct and validation
├── config_test.go
├── factory.go           # Extension factory (NewFactory, createDefaultConfig)
├── factory_test.go
├── server.go            # Extension lifecycle (Start, Shutdown, Dependencies)
├── server_test.go
└── internal/
    ├── criticalpath/    # Critical path algorithm (ported from UI)
    │   ├── criticalpath.go
    │   └── criticalpath_test.go
    ├── handlers/        # MCP tool handlers
    │   ├── search_traces.go
    │   ├── search_traces_test.go
    │   ├── get_trace_topology.go
    │   ├── get_critical_path.go
    │   ├── get_span_details.go
    │   ├── get_span_details_test.go
    │   ├── get_trace_errors.go
    │   └── get_trace_errors_test.go
    └── types/           # Response types for MCP tools (one file per handler)
        ├── search_traces.go
        ├── get_span_details.go
        └── get_trace_errors.go
```

> **Delivered shape:** the extension boundary described above did not survive. The standalone `jaeger_mcp` extension shipped in [#8423](https://github.com/jaegertracing/jaeger/pull/8423) on its own port, then [RFC 0008](./0008-ai-gateway-mcp-tool-routing.md) M1 ([#8894](https://github.com/jaegertracing/jaeger/pull/8894)) deleted it: the tools became a library inside the query extension, taking `QueryService` directly instead of reaching for it across an extension boundary, and are served under the query port rather than `:16687`. The tool set also grew beyond this design — `get_span_names`, `get_service_dependencies` and `read_skill` are not described here. See [ADR-002](../adr/002-mcp-server.md) for what stands and [RFC 0008](./0008-ai-gateway-mcp-tool-routing.md) for routing.

## 3. Implementation Roadmap

### Phase 1: Foundation

1. **Extension Scaffold** ✅
   - Create `jaegermcp` extension directory structure
   - Implement `config.go` with configuration validation
   - Implement `factory.go` following `jaegerquery` pattern
   - Implement `server.go` with lifecycle management
   - Wire extension into component registration

2. **MCP Server Setup** ✅
   - Add `github.com/modelcontextprotocol/go-sdk` dependency
   - Initialize MCP server with Streamable HTTP transport
   - Implement server start/shutdown with graceful cleanup

---

### Phase 2: Basic Tools

3. **Storage Integration** ✅
   - Connect to `jaegerstorage` extension for trace reader access
   - Create internal service layer for trace operations

4. **Implement `get_services` Tool** ✅
   - Wrap `QueryService.GetServices()`
   - Support optional regex pattern filtering
   - Apply configurable limit (default: 100)
   - Return list of service names

4b. **Implement `get_span_names` Tool** ✅
   - Wrap `QueryService.GetOperations()`
   - Support optional regex pattern filtering
   - Support optional span kind filtering
   - Apply configurable limit (default: 100)
   - Return list of span names with span kind information

5. **Implement `search_traces` Tool** ✅
   - Wrap `QueryService.FindTraces()`
   - Transform response to MCP-optimized format (metadata only)
   - Add input validation and error handling

6. **Implement `get_span_details` Tool** ✅
   - Wrap `QueryService.GetTrace()`
   - Filter to requested span IDs only
   - Return full OTLP attribute data

7. **Implement `get_trace_errors` Tool** ✅
   - Wrap `QueryService.GetTrace()`
   - Filter to spans with error status
   - Return a compact listing; full details come from `get_span_details`

---

### Phase 3: Advanced Tools

7. **Implement `get_trace_topology` Tool** ✅
   - Fetch trace via `QueryService.GetTrace()`
   - Build tree structure from flat span list
   - **Strip attributes and events** before response
   - Include timing and error flags

8. **Port Critical Path Algorithm** ✅
   - Study TypeScript implementation in `jaeger-ui/packages/jaeger-ui/src/components/TracePage/CriticalPath/`
   - Implement equivalent Go algorithm in `internal/criticalpath/`
   - Key components:
     - `findLastFinishingChildSpan()` - Find LFC for a span
     - `sanitizeOverFlowingChildren()` - Handle child spans that exceed parent duration
     - `computeCriticalPath()` - Main recursive algorithm
   - Add comprehensive unit tests with same test cases as UI

9. **Implement `get_critical_path` Tool** ✅
   - Use critical path algorithm from step 8
   - Return ordered list of spans on critical path
   - Include timing breakdown

---

### Phase 4: Polish and Extend

10. **Configuration and Observability**
    - Add OpenTelemetry metrics for MCP tool invocations
    - ✅ Add structured logging for debugging
    - Implement rate limiting if needed

11. **Documentation**
    - ✅ Write `README.md` for the extension
    - ✅ Document MCP server instructions (system prompt) for LLM configuration
    - ✅ Add example configurations (`cmd/jaeger/config.yaml`)

12. **Integration Testing**
    - ✅ End-to-end tests with mock storage
    - ✅ Test MCP protocol compliance
    - Performance testing with large traces

---

## 4. Testing Strategy

### Unit Tests

| Component | Testing Approach |
|-----------|------------------|
| `config.go` | Test validation with valid/invalid configs |
| `factory.go` | Test factory creation and default config |
| `server.go` | Test lifecycle with mock storage extension |
| Critical path algorithm | Port test cases from TypeScript tests; use same expected results |
| Tool handlers | Mock `QueryService`; test input validation, response format, error handling |

### Integration Tests

1. **Extension Lifecycle**
   - Test extension starts with valid configuration
   - Test graceful shutdown
   - Test dependency resolution with `jaegerquery`

2. **MCP Protocol Compliance**
   - Use MCP SDK client to connect to server
   - Verify tool discovery (`tools/list`)
   - Verify tool invocation and response format
   - Test error handling (invalid inputs, missing traces)

3. **End-to-End Scenarios**
   - Use memory storage with sample traces
   - Execute progressive disclosure workflow (search → topology → critical path → details)
   - Verify token efficiency (topology response is smaller than full trace)

### Test Fixtures

Reuse existing test fixtures from:
- `cmd/jaeger/internal/extension/jaegerquery/internal/fixture/` - Sample traces
- `jaeger-ui/packages/jaeger-ui/src/components/TracePage/CriticalPath/testCases/` - Critical path test cases

### CI Integration

- Add to existing CI workflow
- Include in `make test` target
- Add to code coverage requirements

---

## 5. References

- [Model Context Protocol Specification](https://modelcontextprotocol.io/)
- [MCP Go SDK Documentation](https://pkg.go.dev/github.com/modelcontextprotocol/go-sdk/mcp)
- Jaeger Extension Pattern: [`cmd/jaeger/internal/extension/jaegerquery/`](../../cmd/jaeger/internal/extension/jaegerquery/)
- Critical Path UI Implementation: [`jaeger-ui/packages/jaeger-ui/src/components/TracePage/CriticalPath/index.tsx`](../../jaeger-ui/packages/jaeger-ui/src/components/TracePage/CriticalPath/index.tsx)
