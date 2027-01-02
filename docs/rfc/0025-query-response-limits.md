# RFC 0025: Limits on Queries

- **Status:** Partially Implemented, M3 and M9 done
- **Author:** Yuri Shkuro
- **Created:** 2026-12-19
- **Last Updated:** 2026-12-31
- **Issues:** [#10533](https://github.com/jaegertracing/jaeger/issues/10533) (a cut trace is not visible to a client), [#10543](https://github.com/jaegertracing/jaeger/issues/10543) (a trace sent as one gRPC message of any size), [#1051](https://github.com/jaegertracing/jaeger/issues/1051) (the query service runs out of memory on a large trace), [#6467](https://github.com/jaegertracing/jaeger/issues/6467) (HTTP responses of `api_v3` are not streamed)
- **Related:** [RFC 0014](./0014-search-result-pagination.md), [RFC 0016](./0016-span-search.md), [RFC 0018](./0018-streaming-http-api.md), [RFC 0026](./0026-service-behavior-rules.md), [RFC 0027](./0027-time-range-semantics.md)

---

## Abstract

The query service can return a trace of any size, and a single trace of several hundred thousand spans is enough to exhaust the memory of the query service or the time budget of a request. [RFC 0026](./0026-service-behavior-rules.md) states how a service of Jaeger behaves at a limit. The design will apply those rules to the calls that load the spans of a trace and to searches. Section 1 lists the problems. Section 2 names the rules of RFC 0026 that apply, section 3 is the design, and section 4 splits it into milestones.

## 1. Motivation

In this RFC "the query service" is the Go type `querysvc.QueryService`, and "an endpoint" is a handler that serves a network API. RFC 0026 calls the two together a service.

A span is the unit that every query API of Jaeger returns, and two calls return spans in a number that the caller does not control: loading traces by ID (`GetTraces` of the storage API, `GetTrace` of the query APIs) and span search (`FindSpans`).

The subsections below state the problems that the design answers. They are numbered P1 to P10 so that later sections can refer to them.

### P1. A client cannot tell that a trace was cut

Rule broken: R6 (truncation) of RFC 0026.

Issue [#10533](https://github.com/jaegertracing/jaeger/issues/10533) describes this problem in detail.

When a trace has more spans than `max_spans_per_trace`, the query service returns the first `max_spans_per_trace` spans in the order that storage returns them. It records the fact as a warning attribute on the first span of the returned trace, with the text "trace has more than N spans, showing first N spans only". The warning is on a span because no response type has a field that describes the trace as a whole.

- A program has to scan the spans for one attribute and match its text. A program that does not do this treats the first N spans as the whole trace.
- The MCP tools that load one trace (`get_trace_topology`, `get_critical_path`, `get_trace_errors`, `get_span_details`) do not scan for the warning. An AI agent that calls `get_critical_path` on a cut trace receives the critical path of a part of the trace, presented as the critical path of the trace.
- The UI shows the warning only in the detail panel of the one span that carries it.
- A raw trace, which is a trace returned without the adjusters of the query service, never receives the warning, because the limit is not applied to it (P3).

### P2. The limit is applied after the spans are loaded

Rule broken: R4 (memory) of RFC 0026.

Only the query service knows `max_spans_per_trace`. A storage reader does not receive it.

- When a request contains one trace ID, the query service stops consuming the reader's iterator at the limit. A reader that returns a trace in parts, such as Elasticsearch/OpenSearch or ClickHouse, then stops loading. A reader that loads the whole trace before it returns the first part, such as Cassandra, has already loaded every span.
- When a request contains several trace IDs, the query service cannot stop the iterator, because it would lose the traces that follow. It drops the spans above the limit as they arrive, and the reader loads every span of every trace.

### P3. The limit does not cover every way of loading spans

Rule broken: R4 (memory) of RFC 0026, where the query service collects a trace in memory.
| Way of loading spans | Limit that applies today |
| --- | --- |
| Trace by ID, adjusted | `max_spans_per_trace` |
| Trace by ID with `raw_traces` | none |
| Span search (`FindSpans`) | A page of at most 10,000 spans. The value is a constant (`tracestore.MaxPageSize`), and an operator cannot change it. |
| Trace summaries, which load the traces of a page by ID | none. The query service calls the storage reader directly. |
| Archiving a trace | none. The query service copies the trace from the reader to the archive writer chunk by chunk. |

As a result, an operator who sets `max_spans_per_trace` to protect the query service has not limited a request with `raw_traces`, and cannot lower the limit of span search. Issue [#1051](https://github.com/jaegertracing/jaeger/issues/1051) reports the query service running out of memory while it loads a large trace.

### P4. The limit is for one trace, not for one response

Rule broken: R2 (query) of RFC 0026.

`max_spans_per_trace` limits each trace. A request that contains 100 trace IDs may return 100 times the limit. No setting limits the number of spans in one response.

### P5. The spans above the limit cannot be requested

A client that receives a cut trace has no request that returns the rest of it within a limit. Its choices today are a request with `raw_traces`, which returns the whole trace without any limit, and span search with a filter on the trace ID, which a backend that cannot paginate refuses when the request carries a page token.

### P6. The caller does not control the size of a chunk

Rule broken: R1 (response size) of RFC 0026.

A storage reader returns a trace as a sequence of chunks and decides the number of spans in each. The contract of the storage API states only that a chunk holds spans of one trace and that the chunks of one trace are consecutive. A caller that streams the chunks to a client cannot state the largest message that the client accepts. Issue [#10543](https://github.com/jaegertracing/jaeger/issues/10543) reports the result for the gRPC calls of `api_v3`. An adjusted trace is sent as one message, and a raw trace as one message for each chunk of the reader, which holds up to 10,000 spans with Elasticsearch/OpenSearch. A gRPC client rejects a received message above its limit, which is 4 MiB by default, and the report shows a trace of about 5,000 spans that exceeded it. The client cannot know the largest message in advance, so it can only raise its limit to a guess.

### P7. The query API and the storage API have different shapes

The storage API and the query service load traces with one call that takes several trace IDs. The query APIs offer `GetTrace` for one trace ID, and its `api_v3` response is a stream of OTLP `TracesData`, a message that Jaeger does not define and cannot extend with a field such as "this trace was cut". A fix for P1 needs a new response type, so a new response type needs a new call.

### P8. The limits on spans do not bound the time of a request

Rule broken: R5 (time) of RFC 0026.

A search over a wide time range can take minutes and return ten traces. Some backends have a timeout of their own (`query_timeout` of Elasticsearch/OpenSearch, `timeout` of Cassandra), but it bounds one query to the database, and one request can run many of them. A request whose client sets no deadline runs until the backend answers or the client gives up.

### P9. The time range of a search has no maximum width

Rule broken: R2 (query) of RFC 0026.

A client can search over a year of data. A timeout of the request alone does not bound what a wide search costs the storage (3.5).

### P10. The number of requests in progress has no limit

Rule broken: R13 (overload) of RFC 0026.

A limit on the spans of one trace bounds the memory of one request. The memory of the process is the sum over the requests in progress, so enough clients that load large traces at the same time still exhaust it. Issue [#1051](https://github.com/jaegertracing/jaeger/issues/1051) proposes a limit on concurrent requests for this reason.

## 2. The rules of RFC 0026 that apply

RFC 0026 applies its rules to each new method of a service and to each change in the behavior of an existing method. The table names each rule that applies, the sections that satisfy it, and the known gaps.

| Rule | Problem | Sections | Known gaps |
| --- | --- | --- | --- |
| R1 (response size) | P6 | 3.6 | |
| R2 (query) | P4, P9 | 3.1 | |
| R4 (memory) | P2, P3 | 3.1, 3.4, 3.5 | Large spans (RFC 0026, entry 7.1.18); the spans that a reader loads above the limit (3.4); no limit on the size of a message (3.6) |
| R5 (time) | P8 | 3.5, 3.7 | Work in the storage after the deadline (3.5) |
| R6 (truncation) | P1 | 3.3 to 3.7 | The summaries of Elasticsearch/OpenSearch (3.5); the response of `ArchiveTrace`, which has no field that reports a cut; a raw trace of `GetTrace` without the warning (3.5) |
| R7 (partial results) | | 3.6 | The incomplete results of Elasticsearch/OpenSearch (RFC 0026, entry 7.1.17) |
| R8 (error codes) | | 3.1, 3.5, 3.6, 3.7 | |
| R12 (tenants) | | 3.6 | |
| R13 (overload) | P10 | None | |

## 3. Design

### 3.1 Limits and who sets them

An operator will set each limit. "Rejected" means the error `INVALID_ARGUMENT`.

| Setting | What it limits | Default | Applies to | A request above it |
| --- | --- | --- | --- | --- |
| `max_spans_per_trace` | Spans in one trace | 100,000 | Every request to the query service that loads traces by ID, raw or adjusted, archiving included, and the traces that the query service loads to compute trace summaries (3.5) | The trace is truncated (3.4). A `GetTraces` request of `api_v3` can set a lower limit, and is rejected when it sets a higher one. When the operator's limit is 0 (no limit), a request can set any limit. |
| `max_spans_per_page` | Spans in one page of a span search | 10,000 | Every span search of the query API and of the remote storage server | The page size is reduced |
| `max_traces_per_page` | Traces in one page of a trace search, or in its whole result when the request sets `search_depth` | 10,000 | Every trace search of the query API and of the remote storage server | A larger `page_size` is reduced, and a larger `search_depth` is rejected |
| `max_trace_ids_per_query` | Trace IDs in one request | 10,000 | `GetTraces` of `api_v3` and of the remote storage server, and `FindTraces` of the query APIs | Rejected |
| `request_timeout` | Duration of one request | 60 seconds | Every HTTP route of the query API, every call of the gRPC services `api_v3.QueryService`, `api_v3.Capabilities`, and `api_v2.QueryService`, and every call of the remote storage API, `Export` included; not the health and reflection services, the UI, the AI and MCP endpoints, the calls of MCP tools, or the OTLP proxy | Stopped at the deadline (3.5) |
| `max_time_range` | Width of the time range of a search | 31 days | Every trace search and span search of the query API and of the remote storage server; a span search that needs no time range (RFC 0027, section 3.7) and sends none passes the check | Rejected |

The table leaves three decisions to state:

- **The limit on spans must apply to each trace, not to a whole response (P4).** The response will be a stream that holds one trace at a time, so the number of trace IDs will not raise the memory that Jaeger uses.
- **A client loads the rest of a truncated trace with span search (P5).** It will call `FindSpans` with a filter on the trace ID, one page at a time. On a backend without span search, the spans above the limit cannot be requested.
- **The wider reach of `max_spans_per_trace` will not sit behind a feature gate.**

The wider reach of `max_spans_per_trace` will be breaking for a deployment in three ways. The PR that makes the change will be marked as breaking and will give the migration for each:

- A client that passes `raw_traces` in order to load a whole trace will page through the trace with span search instead, which needs the `jaeger.query.pagination` gate to be enabled.
- An operator who has disabled `jaeger.query.pagination` will enable the gate, or will raise `max_spans_per_trace` above the largest trace, before the upgrade.
- An operator who needs more spans of a trace in the archive will raise `max_spans_per_trace`.

### 3.2 Loading traces by ID

A load of traces by ID is a lookup and not a search. `tracestore.Reader` and the remote storage API have `GetTraces`, which takes several trace IDs, and API v3 has `GetTrace`, which takes one.

The options are:

- **A. `GetTraces` at every layer.** API v3 will gain `GetTraces` with the shape of the storage call. Sections 3.3 to 3.7 define option A.
- **B. `FindSpans` in the storage API only.** API v3 and the query service would gain `GetTraces` as in option A. `tracestore.Reader` and the remote storage API would lose `GetTraces`, and the query service would serve a load with `FindSpans`. The storage request for `FindSpans` would gain an optional limit per trace. The query service would set it on every load of traces by ID, the loads for trace summaries included. A search would leave it empty, so it would not be truncated. The response of the reader would list the truncated traces.
- **C. `FindSpans` at every layer.** `FindSpans` would replace `GetTraces` in API v3 and in the storage API. A caller would filter by trace IDs and order by trace ID and then start time. The reader would keep the first spans of each trace up to the limit, and would apply the page after that cut. A reader that applies the per-trace cut and the page in one query would keep no count of each trace in the page token. A reader that cannot would carry that count, as footnote 10 says. The response would gain the list of the IDs of the truncated traces.
- **D. One `GetTrace` call per trace.** API v3 would gain no call, and the storage API would keep `GetTraces`. The client would send one `GetTrace` request for each trace ID, and each request would load one trace with the limit.

| Criterion | A: `GetTraces` at every layer | B: `FindSpans` in the storage API only | C: `FindSpans` at every layer | D: One `GetTrace` call per trace |
|---|:-:|:-:|:-:|:-:|
| Every reader that loads traces today can load them with no new code | 🟨¹ | ❌¹ | ❌¹ | 🟨¹ |
| Several traces are loaded by one request | 🟢 | 🟨² | 🟨² | ❌ |
| The spans above the limit can still be loaded | 🟨³ | 🟢¹ | ❌⁴ | 🟨³ |
| The query service adjusts the traces, for clock skew and duplicate spans | 🟢 | 🟢⁵ | ❌⁶ | 🟢 |
| Each trace can carry its own time hint, a start and an end that guide a lookup (RFC 0027 §3.8) | 🟢 | ❌⁷ | 🟨⁸ | 🟢 |
| The limit per trace applies to loads and to no search | 🟢 | 🟢 | ❌⁹ | 🟢 |
| The limit per trace can be applied on every backend that loads traces | 🟢 | 🟨¹⁰ | 🟨¹⁰ | 🟢 |
| The storage API has one method that returns the spans of traces by ID and of a search | ❌ | 🟢 | 🟢 | ❌ |
| The public API and the storage API have the same shape | 🟢 | ❌ | 🟢 | 🟨¹¹ |
| The spans that a truncated trace keeps are defined | 🟨¹² | 🟢 | 🟢 | 🟨¹² |
| Needs no new public call or field | ❌ | ❌ | 🟨¹³ | 🟨¹⁴ |

🟢 good, 🟨 partial, ❌ poor.

- ¹ The Cassandra reader, the adapter for readers of the v1 storage API, and a storage plugin that serves `GetTraces` only have no `FindSpans`. Each would have to serve at least a filter on trace IDs, with the order, the limit per trace and page tokens. A reader would also need a capability that says it serves this filter and no other span search. With `GetTraces` at every layer, each reader will change its signature (section 3.3).
- ² A load whose spans do not fit in one page would take several requests, and each request would apply the limit to the traces it holds again.
- ³ Only on a backend with span search (section 3.1).
- ⁴ Option C would cut the search of section 3.1 at the limit.
- ⁵ The order by trace ID would keep the spans of one trace together, so the query service would hold one trace at a time.
- ⁶ `FindSpans` returns spans as stored (RFC 0016 §7), so option C would need a new path that collects each trace from its pages and adjusts it.
- ⁷ A time hint guides a lookup, and both of its instants can be the start of a span (RFC 0027 §3.8). The time range of a search filters spans and excludes its end. A query service that passes a hint as a range would drop spans without marking the trace as truncated, and traces with different hints would take one request each.
- ⁸ A request by trace ID needs no time range (RFC 0027 §3.7), so it would be able to omit the range and would give up the hints.
- ⁹ A search for the spans with an error in one trace would be truncated too, unless the reader applies the limit according to the shape of the filter.
- ¹⁰ The Elasticsearch/OpenSearch reader has the engine sort and cut each page with `search_after`, and no step limits the spans of each trace before the page. It would have to load one trace at a time and keep the count of that trace in the page token. Keeping the earliest spans would also make the Cassandra reader read the whole trace, which it stores by span ID.
- ¹¹ The storage API takes several trace IDs, and API v3 takes one.
- ¹² A truncated trace keeps whichever spans the reader returns first. The method would require the earliest spans, as options B and C do.
- ¹³ `FindSpansResponse` would gain the list of the truncated traces.
- ¹⁴ `GetTrace` has no field that says that a trace was truncated (P7).

This RFC recommends **option A, `GetTraces` at every layer**. With option C, a limit that protects a load would cut searches, and no call would be left that reads past the limit. Option B would avoid both, and it would be the closer choice: it would remove one method from every reader. Its cost would be that every reader and storage plugin would have to serve `FindSpans` for trace IDs with page tokens, and that the time hint of each trace would be lost or would cost a request per trace. Option D would give a client no way to load a page of traces in one request. The rows that decide the pick are the time hint row and the same-shape row, where option A scores 🟢 and option B scores ❌. The rows that option A loses are the single-method row and the row for the spans above the limit, and they matter less, because a lookup by ID is not a search. The objectives of RFC 0028, which is still a draft, cover new search: O3 says that a search for a new kind of entity needs no new RPC, storage method, route or MCP tool, and O6 says that the primary search methods form a small set. A lookup by ID falls outside both.

### 3.3 Storage API

`GetTraces` of `tracestore.Reader` will receive the limit and will return a chunk type that Jaeger defines. A parameter struct will replace the variadic list of trace IDs, because the limit belongs to the request and not to one trace ID:

```go
type GetTracesRequest struct {
    TraceIDs         []GetTraceParams // trace ID and the optional Start and End, as today
    MaxSpansPerTrace int              // the reader may stop at this limit; 0 means that the caller sets none
}

type TraceChunk struct {
    TraceID   pcommon.TraceID
    Spans     ptrace.Traces // spans of one trace
    Truncated bool
}

GetTraces(ctx context.Context, request GetTracesRequest) iter.Seq2[[]TraceChunk, error]
```

The contract of the iterator will keep its existing rules and will gain two:

- A chunk must hold spans of one trace, and the chunks of one trace must be consecutive, within a slice and from one slice to the next. The reader decides the number of spans in a chunk and the number of chunks in a slice, and neither the storage API nor the query service must bound a chunk.
- With `MaxSpansPerTrace` 0, only a limit of the backend itself may cut a trace. When `MaxSpansPerTrace` is above 0, a reader may leave out the spans of a trace above that limit. It must return as many spans of the trace as the limit allows before it leaves out any, unless the backend itself has a lower limit.
- When a reader leaves out spans of a trace because of `MaxSpansPerTrace` or a limit of the backend itself, the last chunk of that trace must have `Truncated` set. The reader must then continue with the next trace ID of the request.

A reader that stops at the limit must learn that a trace has more spans by loading one span more than the limit. The count must cover the spans that the reader returns for the trace. The reader will return the last chunk of a trace only after that, so earlier chunks can go out first.

The response will be one stream. It will have no page token, because a caller that provides several trace IDs wants all of them.

### 3.4 The query service enforces the limit

The query service must enforce the limit on every trace that it loads by ID, for every storage backend:

- It must count the spans of each trace as the reader returns them, and must drop the spans above the limit.
- It must set `Truncated` on the last chunk that it returns for a trace when it dropped spans of that trace or when the reader set `Truncated`. When a chunk brings the count exactly to the limit, the query service must hold that chunk until the reader returns the next chunk or ends, because only then is it known whether the trace has more spans. When the reader returns an error instead, the query service must return the held chunk before the error.
- For a request with one trace ID, it must stop the iterator of the reader at the first span above the limit. For a request with several trace IDs it must not, because the traces that follow would be lost.

A reader that does not stop at the limit (3.3) spends work and memory on spans that the query service then drops (P2), and a large enough trace can still exhaust the memory of the process. This is a known gap.

### 3.5 Query service

`GetTraces` of the query service will take the trace IDs and `RawTraces`, and will return `iter.Seq2[[]TraceChunk, error]`, with the chunk type of 3.3. It will also take the limit of the request, if the request sets one, and will check it against the operator's setting (3.1). It will enforce the limit of the request, or else the operator's setting, and will pass the same value to the reader in `MaxSpansPerTrace`.

- **Raw traces.** The query service will return the chunks of the reader as they arrive.
- **Adjusted traces.** The adjusters need every span of a trace. The query service therefore will collect the chunks of one trace, will run the adjusters, and will return the result. A caller of `GetTraces` must not rely on receiving an adjusted trace as one chunk.
- **Trace summaries.** The summary type of the storage API and the one of `api_v3` will each gain a `truncated` field, and the query service will pass on the value that a backend sets.
  - A backend that computes summaries itself does not receive the limit. When it computed a summary from a part of the trace, because of its own limit on spans per trace, it must set `truncated`.
  - For a backend that cannot compute summaries, the query service will load the found traces by ID and will compute the summaries. It will set `truncated` on a summary that it computed from a truncated trace.
  - The Elasticsearch/OpenSearch reader computes a summary over the spans inside the window that its settings allow around the search. It cannot know whether the trace has spans outside that window, so it does not set `truncated`. This is a known gap.
- **Archiving.** `ArchiveTrace` will load the trace from the primary reader with the operator's limit, and will write each chunk to the archive as it arrives. A request that fails partway, whatever the cause, must return an error and may leave a part of the trace in the archive. A repeated request can store a span twice, which R9 (idempotency) of RFC 0026 accepts. A storage can lose spans without reporting an error, which is a known gap (RFC 0026, entries 7.1.16 and 7.1.17).
- **Interceptors.** `OnTraceResult` of a query interceptor will keep its signature and will work on the spans of the chunks, as `[]ptrace.Traces`. It will not receive `Truncated`. The query service will note the trace ID of each truncated chunk of a slice before it calls the interceptor, and after the call it will set the field on the last element of the result that holds spans of that trace. It will match by trace ID and not by position, because an interceptor may return fewer elements than it received. An interceptor must return the traces in the order in which it received them and must not add a trace, so that one pass over the slice and the result finds every truncated trace. If it does otherwise, the query service will still return all its elements, but a truncated trace among them may lack `Truncated` and the warning. The query service must drop a chunk that an interceptor left without spans, because its trace ID would reveal a trace that the interceptor hid. One exception applies: when the chunk is the last one of a truncated trace and spans of that trace were already returned, the query service must return it with the trace ID, without spans and with `Truncated` set. The query service must apply the limit before it calls the interceptors, so that an interceptor sees the same number of spans whether the reader stops at the limit or not.

**The warning attribute** (P1) will be written by the query service, and not by an endpoint, on every truncated trace that its `GetTraces` returns, after the interceptors have run and in addition to `Truncated`. The warning will be on the first span of the chunk that has `Truncated` set. A chunk that an interceptor left without spans will carry no warning, which is a known gap. A trace that `ArchiveTrace` writes and a trace summary will not carry it. The clients of the existing calls will see no change in an adjusted trace, with two exceptions. When an interceptor removes spans of a trace above the limit, the trace will hold fewer spans than today, because the removed spans will count toward the limit. In a truncated trace, the adjusters will remove an exact copy of the first span as a duplicate, and the truncation warning will follow the warnings of the adjusters, because the query service will add it after the adjusters have run.

**The timeout of a request** will not be set in the query service, and a request will have no field for it. The HTTP server and the gRPC server of the query extension will set a deadline of `request_timeout` on the context of each request that 3.1 names. A deadline that the client set and that ends sooner will still apply. The query service will pass that context to every storage call that it makes for the request.

At the deadline, the ClickHouse storage will stop its query. It will pass the cancellation of the request to its driver but not the time of the deadline, because the driver sends that time as a setting that the server refuses from a read-only user. The Cassandra and Badger storages ignore the context of the request when they load spans, so that work runs to its end. This is a known gap (RFC 0026, entry 7.1.9).

A request that is stopped at its deadline will fail with `DEADLINE_EXCEEDED` over gRPC and with the status 504 over HTTP. The server will decide that a request was stopped at its deadline (R5, time) from the error of the context of the request and not from the error that the backend returned. A timeout of the backend's own client, which is not a deadline of the request, therefore will keep the status that it has today. An error that the request itself caused, such as an invalid argument, will also keep its status.

**The width of a time range** will be checked in the query service, before it calls the storage, so the check will also cover the MCP tools.

### 3.6 Query API

`api_v3` will gain one call:

```proto
rpc GetTraces(GetTracesRequest) returns (stream GetTracesResponse);

message GetTracesRequest {
  repeated GetTraceParams trace_ids = 1; // trace ID and the optional start_time_hint and end_time_hint, one entry per trace
  bool raw_traces = 2;
  uint32 max_spans_per_trace = 3; // 0 means the operator's limit
}

message GetTracesResponse {
  repeated TraceChunk chunks = 1;
}

message TraceChunk {
  bytes trace_id = 1; // the format of Span.trace_id in OTLP
  opentelemetry.proto.trace.v1.TracesData spans = 2; // spans of one trace
  bool truncated = 3;
}
```

- A chunk will contain the ID of its trace, because an interceptor can leave a chunk without spans (3.5).
- A request must contain at least one trace ID and must contain each trace ID once. The server will reject any other request with `INVALID_ARGUMENT`. It will compare the IDs after it parses them, so a 64-bit ID and the same ID padded to 128 bits are one ID. The response identifies traces and not entries of the request, so two entries for one trace with different time hints could not be answered separately.
- One message will hold one or more chunks, so an endpoint will be able to send several small traces in one message.
- The encoded size of a message will have no limit until M8, and an endpoint will send each slice that it receives from the query service as one message. A client fails on a message above its own receive limit, and does not receive the traces that follow it in the stream.
- A trace ID that the storage does not find will yield no chunks, and the other traces of the request will be returned. The request will fail with `NOT_FOUND` only when no trace of the request was found. A trace of another tenant will be answered in the same way as a trace that does not exist.
- When a trace of the request fails to load, the stream will end with the error. The traces before the one that failed are whole, except for the known gap in R7 (section 2). The client will ask again for the trace IDs it did not receive a complete trace for.
- The HTTP form of the call will be `POST /api/v3/traces` with the request as the body. `GET /api/v3/traces` stays the trace search. The call will always return the sequence of messages as a stream, with the protocol of RFC 0018, and will have no form that is built whole in memory. The JSON form of `trace_id` in a chunk will be a hex string, as in OTLP, and not the base64 string that Protocol Buffers use for bytes.
- `GetTrace` of `api_v3` will be deprecated behind a feature gate once the UI and the MCP tools use `GetTraces`.
- The MCP tools that load one trace will call `GetTraces` and will report `trace_truncated` in their result.
- The UI will load a trace with `GetTraces` and will show that the trace is truncated at the level of the trace, not in the detail panel of one span.

### 3.7 Remote storage API

The remote storage server of Jaeger, which the `remote_storage` extension and the `remote-storage` binary run, will have its own values of the settings that 3.1 applies to it. It will report a call that it stops at the deadline as 3.5 describes.

The server will send each chunk in a message of its own. The remote storage API will gain no rpc. The request of `GetTraces` will gain the field `max_spans_per_trace`, and the response will stay a stream of OTLP `TracesData`. That message has no field for `truncated`, so the server will report a truncated trace with the boolean attribute `jaeger.storage.trace.truncated=true` on the last span that it returns for the trace. Jaeger's client will set `Truncated` from the attribute and will remove the attribute from the span. A trace summary is a message of Jaeger, so it will gain the field `truncated` instead.

The server will pass the limit to its own reader (3.3) and will not count spans itself. With a reader that does not stop at the limit it will send the whole trace, as a server that predates the field does.

A new rpc whose response carries `truncated` as a field was rejected. Its only caller would be Jaeger's client, and it would need new messages and a fallback for a server that does not have it, all to carry one boolean.

Jaeger does not control a third-party storage server, so the limits of such a server are its own. A server whose own limit is lower than the one in the request will report a cut with the attribute. A server that has such a limit and does not set the attribute returns a trace that Jaeger cannot tell from a complete one.

### 3.8 Binding decisions

1. The limit on the spans of a trace must apply to every request that loads traces, and no request must turn it off or raise it (3.1).
2. A truncated trace and its summary must be reported in a `truncated` field, and a truncated trace in the remote storage API in an attribute that must not leave Jaeger's client (3.5, 3.6, 3.7). The query service, and not an endpoint, must write the warning attribute (3.5).
3. The limit on a trace must count spans (3.1), and neither the storage API nor the query service must bound a chunk (3.3). The timeout must not be a field of a request (3.5).
4. The query service must enforce the limit on the spans of a trace for every backend, whether the reader stops at the limit or not (3.4). A reader that leaves out spans because of a limit must report it (3.3).
5. `GetTraces` must return one stream and must have no page token (3.3).
6. The server that receives a request must set its deadline, and the query service must set none and must pass the context of the request to every storage call (3.5).
7. The query service must set `Truncated` itself, and an interceptor must not receive the field or clear it (3.5).
8. `ArchiveTrace` must write what the reader returns, up to the limit, and must return an error when it fails partway (3.5).

## 4. Milestones

Each milestone will be one or more PRs and will leave `main` working. A milestone will depend only on the milestones that it names, and the numbers do not give the order.

| Milestone | Content | Depends on |
| --- | --- | --- |
| M1 | The new signature of `GetTraces` of the storage API in every reader (3.3). The query service will pass its limit to the reader (3.5) and will honor `Truncated` of a chunk (3.4). No reader will stop at the limit yet, so no response will change. | M2 |
| M2 | Partly delivered in [#10737](https://github.com/jaegertracing/jaeger/pull/10737), without entry 6.5.12 of RFC 0027: the limit on the spans of a trace in the query service (3.4, 3.5), on what `GetTraces` of the storage API returns today, with `TraceChunk` in Go and `truncated` of a trace summary in Go and in `api_v3`. M2 will deliver entry 6.5.12 of RFC 0027, and will close entry 7.1.8 of RFC 0026 and the part of entry 7.1.4 that concerns `raw_traces`. It will add to the inventory of RFC 0026 the readers that load spans above the limit, the summaries of Elasticsearch/OpenSearch, the response of `ArchiveTrace`, and a raw trace of `GetTrace` without the warning. Breaking (3.1). | — |
| ✅ M3 | Implemented in [#10738](https://github.com/jaegertracing/jaeger/pull/10738) and [#10739](https://github.com/jaegertracing/jaeger/pull/10739): `GetTraces` of `api_v3` over gRPC, with the limit on trace IDs, and the MCP tools (3.6). M3 will add the missing limit on the size of a message to the inventory of RFC 0026. | M2 |
| M4 | The UI (3.6), which can reach `GetTraces` only over HTTP. | M3 and M11 |
| M5 | Readers that stop at the limit (3.3), one PR for each backend: ClickHouse first, then Elasticsearch/OpenSearch. No other backend is planned. Each PR will remove its reader from the inventory of RFC 0026. | M1 |
| M6 | The limit and the report of a truncated trace or summary in the remote storage API, in Jaeger's client and in the remote storage server (3.7). | M1 and M2 |
| M7 | The deprecation of `GetTrace` of `api_v3` (3.6). | M4 |
| M8 | The design and the implementation of the limits in bytes, in the query extension and in the remote storage server: a limit on the encoded size of a message (`max_message_size`), and the cutting of oversized attributes. M8 will fix [#10543](https://github.com/jaegertracing/jaeger/issues/10543), and will address entry 7.3.6 of RFC 0026 and the entry that M3 adds. | M3 and M6 |
| ✅ M9 | Implemented in [#10705](https://github.com/jaegertracing/jaeger/pull/10705): the timeout of a request in the query extension (P8, 3.5). Breaking for a deployment whose slowest query runs longer than the default. | — |
| M10 | The limits on a page of a span search and of a trace search (3.1), one PR for the query extension and one for the remote storage server, in place of the constants `tracestore.MaxPageSize` and `tracestore.MaxSearchDepth`, in the storage readers too. M10 will close entries 7.1.2 and 7.3.3 of RFC 0026. | — |
| M11 | The HTTP form of `GetTraces` (3.6). | M3 and RFC 0018 |
| M12 | The timeout of a request (P8) and the limit on trace IDs in the remote storage server (3.1, 3.7), which will share the code of the timeout with the query extension. M12 will close entry 7.3.7 of RFC 0026 and the part of entry 7.3.2 that concerns the number of trace IDs. Breaking for a deployment with a request above either default. | — |
| M13 | The design and the implementation of a limit on the number of requests in progress (P10), in the query extension and in the remote storage server. M13 will address entries 7.1.15 and 7.3.11 of RFC 0026. | — |
| M14 | The limit on the time range of a search in the query extension and in the remote storage server (3.1, 3.5). M14 will close the parts of entries 7.1.5 and 7.3.2 of RFC 0026 that concern the time range. Breaking for a deployment with a search above the default. | — |

## 5. Out of scope

**`FindTraces`.** The call is disabled by default and is being removed from the query APIs.

**Where the adjusters run.** Three adjusters need a whole trace: clock skew, duplicate spans, and span IDs shared by a client and a server span. They are the reason that an adjusted trace is collected in the query service. Moving them to the consumers of a trace would remove that step, at the price of a second implementation in the UI and of a behavior change for `api_v3` clients.

**The size of a filter.** The number of attributes in a search and the length of a list inside a filter stay without a limit of their own (RFC 0026, entries 7.1.5 and 7.3.2).

