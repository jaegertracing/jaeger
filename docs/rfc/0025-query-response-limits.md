# RFC 0025: Limits on Query Responses

- **Status:** Draft
- **Author:** Yuri Shkuro
- **Created:** 2026-12-19
- **Last Updated:** 2026-12-24
- **Issues:** [#10533](https://github.com/jaegertracing/jaeger/issues/10533) (a cut trace is not visible to a client), [#10543](https://github.com/jaegertracing/jaeger/issues/10543) (a trace sent as one gRPC message of any size), [#1051](https://github.com/jaegertracing/jaeger/issues/1051) (the query service runs out of memory on a large trace), [#6467](https://github.com/jaegertracing/jaeger/issues/6467) (HTTP responses of `api_v3` are not streamed)
- **Related:** [RFC 0014](./0014-search-result-pagination.md), [RFC 0016](./0016-span-search.md), [RFC 0018](./0018-streaming-http-api.md), [RFC 0026](./0026-service-behavior-rules.md), [RFC 0027](./0027-time-range-semantics.md)

---

## Abstract

The query service can return a trace of any size, and a single trace of several hundred thousand spans is enough to exhaust the memory of the query service or the time budget of a request. [RFC 0026](./0026-service-behavior-rules.md) states how a service of Jaeger behaves at a limit. This RFC applies those rules to the calls that load the spans of a trace: the storage API receives the limit and stops loading at it, a response that reached the limit says so in a field, and a new call of the query API streams traces in messages of bounded size. Section 1 lists the problems. Section 2 names the rules of RFC 0026 that apply, section 3 is the design, and section 4 splits it into milestones.

## 1. Motivation

In this RFC "the query service" is the Go type `querysvc.QueryService`, and "an endpoint" is a handler that serves a network API. RFC 0026 calls the two together a service.

A span is the unit that every query API of Jaeger returns, and two calls return spans in a number that the caller does not control: loading traces by ID (`GetTraces` of the storage API, `GetTrace` of the query APIs) and span search (`FindSpans`). A third, the trace search that returns whole traces (`FindTraces`), is removed (3.7).

The subsections below state the problems that the design answers. They are numbered P1 to P8 so that later sections can refer to them.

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

- When a request names one trace ID, the query service stops consuming the reader's iterator at the limit. A reader that returns a trace in parts, such as Elasticsearch/OpenSearch or ClickHouse, then stops loading. A reader that loads the whole trace before it returns the first part, such as Cassandra, has already loaded every span.
- When a request names several trace IDs, the query service cannot stop the iterator, because it would lose the traces that follow. It drops the spans above the limit as they arrive, and the reader loads every span of every trace.

### P3. The limit does not cover every way of loading spans

Rule broken: R4 (memory) of RFC 0026, where the query service collects a trace in memory.
| Way of loading spans | Limit that applies today |
| --- | --- |
| Trace by ID, adjusted | `max_spans_per_trace` |
| Trace by ID with `raw_traces` | none |
| Trace search that returns whole traces | `max_spans_per_trace` for each trace |
| Span search (`FindSpans`) | A page of at most 10,000 spans. The value is a constant (`tracestore.MaxPageSize`), and an operator cannot change it. |
| Trace summaries, which load the traces of a page by ID | none. The query service calls the storage reader directly. |
| Archiving a trace | none. The query service copies the trace from the reader to the archive writer chunk by chunk. |

An operator who sets `max_spans_per_trace` to protect the query service has therefore not limited a request with `raw_traces`, and cannot lower the limit of span search. Issue [#1051](https://github.com/jaegertracing/jaeger/issues/1051) reports the query service running out of memory while it loads a large trace.

### P4. The limit is for one trace, not for one response

Rule broken: R2 (query) of RFC 0026.

`max_spans_per_trace` limits each trace. A request that names 100 trace IDs may return 100 times the limit. No setting limits the number of spans in one response.

### P5. The spans above the limit cannot be requested

A client that receives a cut trace has no request that returns the rest of it within a limit. Its choices today are a request with `raw_traces`, which returns the whole trace without any limit, and span search with a filter on the trace ID, which a backend that cannot paginate refuses when the request carries a page token.

### P6. The caller does not control the size of a chunk

Rule broken: R1 (response size) of RFC 0026.

A storage reader returns a trace as a sequence of chunks and decides the number of spans in each. The contract of the storage API states only that a chunk holds spans of one trace and that the chunks of one trace are consecutive. A caller that streams the chunks to a client cannot state the largest message that the client accepts. Issue [#10543](https://github.com/jaegertracing/jaeger/issues/10543) reports the result for the gRPC calls of `api_v3`. An adjusted trace is sent as one message, and a raw trace as one message for each chunk of the reader, which holds up to 10,000 spans with Elasticsearch/OpenSearch. A gRPC client rejects a received message above its limit, which is 4 MB by default, and the report shows a trace of about 5,000 spans that exceeded it. The client cannot know the largest message in advance, so it can only raise its limit to a guess.

### P7. The query API and the storage API have different shapes

The storage API and the query service load traces with one call that takes several trace IDs. The query APIs offer `GetTrace` for one trace ID, and its `api_v3` response is a stream of OTLP `TracesData`, a message that Jaeger does not define and cannot extend with a field such as "this trace was cut". A fix for P1 therefore needs a new response type, and a new response type needs a new call.

### P8. A request has no limit in time

Rule broken: R5 (time) of RFC 0026.

A request to the query extension has a deadline only when its client sets one, which a gRPC client can do and a browser does not. Without one, a request runs until the backend answers or the client gives up. The limits on spans do not bound the time: a search over a wide time range can run for minutes and return ten traces. The HTTP server of the query extension is created without a write timeout unless the operator configures one. Some backends have a timeout of their own (`query_timeout` of Elasticsearch/OpenSearch, `timeout` of Cassandra), but it bounds one query to the database, and one request can run many of them.

## 2. The rules of RFC 0026 that apply

RFC 0026 holds a new method of a service, and the behavior that a change gives to an existing method, to its rules. This RFC adds `GetTraces` to `api_v3` and `GetTracesChunked` to the remote storage API, and it changes the limits of the existing calls. The table names each rule that applies and the part of this RFC that satisfies it.

| Rule | Problem | How this RFC satisfies it |
| --- | --- | --- |
| R1 (response size) | P6 | `GetTraces` returns a stream, over gRPC and over HTTP (3.6). |
| R2 (query) | P4 | A request with more trace IDs than `max_trace_ids` is rejected with `INVALID_ARGUMENT`, and a `page_size` above `max_page_size` is reduced (3.1). The width of a time range is not covered (section 6). |
| R4 (memory) | P2, P3 | `max_spans_per_trace` bounds the trace that the query service collects for the adjusters and for a summary (3.5). A reader that loads a whole trace before its first chunk does not satisfy the rule until its M6 change. |
| R5 (time) | P8 | `request_timeout`, set by the server that receives the request (3.5). |
| R6 (truncation) | P1 | `truncated` on a chunk and on a trace summary (3.5, 3.6). The summaries of Elasticsearch/OpenSearch are a known gap (3.5). |
| R7 (partial results) | | A trace that fails to load ends the stream with an error that names the trace ID (3.6). |
| R8 (error codes) | | `INVALID_ARGUMENT` for a request above `max_trace_ids`, `NOT_FOUND` when no trace of a request was found, and `DEADLINE_EXCEEDED` at the deadline (3.5, 3.6). |
| R12 (tenants) | | A trace of another tenant is answered as a trace that does not exist (3.6). |

## 3. Design

### 3.1 Limits and who sets them

| Limit | Set by | Applies to | Today |
| --- | --- | --- | --- |
| Spans in one trace (`max_spans_per_trace`, `max_trace_size` today) | Operator; 100,000 by default | Every request that loads traces by ID, raw or adjusted, and the traces that the query service loads to compute trace summaries (3.5) | Exists; adjusted traces only; no limit by default |
| Spans in one page of a span search (`max_page_size`) | Operator; 10,000 by default | `FindSpans` | The constant 10,000 |
| Trace IDs in one request (`max_trace_ids`) | Operator; 10,000 by default | `GetTraces` of `api_v3` and `GetTracesChunked` of the `remote-storage` binary | Does not exist |
| Bytes in one message (`max_message_size`) | Operator; 4 MiB less 1 KiB by default, which is below the 4 MiB default receive limit of a gRPC client and leaves 1 KiB for the envelope of the message | The new calls of `api_v3` and of the remote storage API | Does not exist |
| Duration of one request (`request_timeout`) | Operator, with a default (open question 5); a client's own deadline applies when it ends sooner | Every request to the query API, and `GetTracesChunked` of the `remote-storage` binary | Does not exist |

The table leaves three decisions to state:

- **The spans of one `GetTraces` response have no limit (P4).** The response is a stream that holds one trace at a time, so the number of trace IDs does not raise the memory that Jaeger uses. It raises the number of lookups in the storage, which `max_trace_ids` bounds. The default of `max_trace_ids` is the largest number of traces that one search returns (`tracestore.MaxSearchDepth`), so the result of any search can be loaded in one request.
- **A client loads the rest of a truncated trace with span search (P5).** It calls `FindSpans` with a filter on the trace ID, one page at a time. That request needs no time range (RFC 0027, section 3.7), so the truncated response does not say where the cut spans are. On a backend that does not support span search, the spans above the limit cannot be requested.
- **No feature gate guards the default of `max_spans_per_trace` or its wider reach.** A trace that is cut is marked, today by the warning attribute and with this RFC by the `truncated` field, so a client can see the change.

The new default and the wider reach are breaking for every deployment in three ways. The PR that makes the change is marked as breaking and gives the migration for each:

- A trace above 100,000 spans is cut in a deployment that has not set `max_spans_per_trace`. The operator raises the setting.
- `max_spans_per_trace: 0`, which means no limit today, fails the validation at startup (RFC 0026, section 3).
- A client that passes `raw_traces` in order to load a whole trace receives a truncated trace. It pages through the trace with `FindSpans`.

### 3.2 Loading traces by ID

A load of traces by ID is a lookup and not a search. `tracestore.Reader` and the remote storage API have `GetTraces`, which takes several trace IDs, and API v3 has `GetTrace`, which takes one. This RFC limits the number of spans that each load returns for one trace, at a maximum that the operator configures, and reports which traces the limit truncated. The current `GetTraces` response has no field that reports a truncated trace, so a load of several traces needs a method that applies the limit to each trace and reports each truncated trace.

The options are:

- **A. `GetTraces` at every layer.** Sections 3.6 and 3.8 define option A. API v3 gains `GetTraces` with the shape of the storage call, and `GetTrace` is deprecated once the UI and the MCP tools use `GetTraces` (section 3.6). The remote storage API gains `GetTracesChunked`, because the response of its `GetTraces` cannot say that a trace was truncated. A chunk of a response holds spans of one trace and says whether that trace was truncated. The response is one stream of bounded messages and has no page token.
- **B. `FindSpans` in the storage API only.** API v3 and the query service gain `GetTraces` as in option A. `tracestore.Reader` and the remote storage API lose `GetTraces`, and the query service serves a load with `FindSpans`. The storage request for `FindSpans` gains an optional limit per trace. The query service sets it on every load of traces by ID, the loads for trace summaries included. A search and an archive leave it empty, so they are not truncated. The response of the reader lists the truncated traces.
- **C. `FindSpans` at every layer.** `FindSpans` replaces `GetTraces` in API v3 and in the storage API. A caller filters by trace IDs and orders by trace ID and then start time. The reader keeps the first spans of each trace up to the limit, and applies the page after that cut. A reader that applies the per-trace cut and the page in one query keeps no count of each trace in the page token. A reader that cannot carries that count, as footnote 10 says. The response gains the list of the IDs of the truncated traces.
- **D. One `GetTrace` call per trace.** API v3 gains no call, and the storage API keeps `GetTraces`. The client sends one `GetTrace` request for each trace ID, and each request loads one trace with the limit.

For example, trace A has 25 spans and trace B has 15, the limit is 20, and the page size is 10. With `FindSpans`, the first two pages hold 20 spans of A, the second lists A among the truncated traces, and the next two pages hold B.

| Criterion | A: `GetTraces` at every layer | B: `FindSpans` in the storage API only | C: `FindSpans` at every layer | D: One `GetTrace` call per trace |
|---|:-:|:-:|:-:|:-:|
| Every reader that loads traces today can load them with no new code | 🟨¹ | ❌¹ | ❌¹ | 🟨¹ |
| Several traces are loaded by one request | 🟢 | 🟨² | 🟨² | ❌ |
| The spans above the limit can still be loaded, and a trace can be archived whole | 🟨³ | 🟢¹ | ❌⁴ | 🟨³ |
| The query service adjusts the traces, for clock skew and duplicate spans | 🟢 | 🟢⁵ | ❌⁶ | 🟢 |
| Each trace can carry its own time hint, a start and an end that guide a lookup (RFC 0027 §3.8) | 🟢 | ❌⁷ | 🟨⁸ | 🟢 |
| The limit per trace applies to loads and to no search | 🟢 | 🟢 | ❌⁹ | 🟢 |
| The limit per trace can be applied on every backend that loads traces | 🟢 | 🟨¹⁰ | 🟨¹⁰ | 🟢 |
| The storage API has one method that returns the spans of named traces and of a search | ❌ | 🟢 | 🟢 | ❌ |
| The public API and the storage API have the same shape | 🟢 | ❌ | 🟢 | 🟨¹¹ |
| The spans that a truncated trace keeps are defined | 🟨¹² | 🟢 | 🟢 | 🟨¹² |
| Needs no new public call or field | ❌ | ❌ | 🟨¹³ | 🟨¹⁴ |

🟢 good, 🟨 partial, ❌ poor.

- ¹ The Cassandra reader, the adapter for readers of the v1 storage API, and a storage plugin that serves `GetTraces` only have no `FindSpans`. Each must serve at least a filter on trace IDs, with the order, the limit per trace and page tokens. A page holds at most 10,000 spans, so without page tokens a longer trace cannot be loaded or archived whole. A reader also needs a capability that says it serves this filter and no other span search. The code that backs `GetTraces` of a reader is where that starts. For `GetTraces` at every layer, each reader changes its signature and stops at the limit (sections 3.3 and 3.4).
- ² A load whose spans do not fit in one page takes several requests, and each request applies the limit to the traces it holds again. For example, a trace of 30,000 spans at the limit of 20,000 spans takes two requests at a page size of 10,000 spans, and each request holds a part of the trace.
- ³ On a backend without span search, the spans above the limit cannot be requested (section 3.1).
- ⁴ Sections 3.1 and 3.5 use `FindSpans`, filtered on one trace ID, to load the spans above the limit and to archive a trace.
- ⁵ The order by trace ID keeps the spans of one trace together, so the query service holds one trace at a time.
- ⁶ `FindSpans` returns spans as stored (RFC 0016 §7), so option C needs a new path that collects each trace from its pages and adjusts it.
- ⁷ A time hint guides a lookup, and both of its instants can be the start of a span (RFC 0027 §3.8). The time range of a search filters spans and excludes its end. A query service that passes a hint as a range can drop spans without marking the trace as truncated, and traces with different hints take one request each.
- ⁸ A request by trace ID needs no time range (RFC 0027 §3.7), so it can omit the range and give up the hints.
- ⁹ A search for the spans with an error in one trace would be truncated too, unless the reader applies the limit according to the shape of the filter.
- ¹⁰ The Elasticsearch/OpenSearch reader has the engine sort and cut each page with `search_after`, and no step limits the spans of each trace before the page. It would have to load one trace at a time and keep the count of that trace in the page token. Keeping the earliest spans also makes the Cassandra reader read the whole trace, which it stores by span ID.
- ¹¹ The storage API takes several trace IDs, and API v3 takes one.
- ¹² The reader keeps whichever spans it reads first. The method could require the earliest spans, as options B and C do.
- ¹³ `FindSpansResponse` gains the list of the truncated traces.
- ¹⁴ `GetTrace` has no field that says that a trace was truncated. The query service reports it today with a warning on a span, and this RFC keeps that warning on `GetTrace`.

This RFC recommends **option A, `GetTraces` at every layer**. With option C, a limit that protects a load would cut searches, and no call would be left that reads past the limit. Option B avoids both, and it is the closer choice: it removes one method from every reader. It is also the better option for archiving and for loading past the limit. Its cost is that `FindSpans` in the storage API takes over everything that loading needs, which is a limit per trace and a list of the truncated traces, that every reader and storage plugin must then serve `FindSpans` for trace IDs with page tokens, and that the time hint of each trace is lost or costs a request per trace. The request would be `GetTraces` under the name of `FindSpans`, with a page on top. One call per trace gives a client no way to load a page of traces in one request. Option A adds a public call, which sections 3.6 and 3.8 deliver. The rows that decide the pick are the time hint row and the same-shape row, where option A scores 🟢 and option B scores ❌. The rows that option A loses are the single-method row and the new-public-call row, and they matter less, because a lookup by ID is not a search. The objectives of RFC 0028 cover new search: O3 says that a search for a new kind of entity needs no new RPC, storage method, route or MCP tool, and O6 says that the primary search methods form a small set. A lookup by ID falls outside both.

### 3.3 Storage API

`GetTraces` of `tracestore.Reader` receives the limit and returns a chunk type that Jaeger defines. A parameter struct replaces the variadic list of trace IDs, because the limit belongs to the request and not to one trace ID:

```go
type GetTracesParams struct {
    TraceIDs         []GetTraceParams // trace ID and the optional Start and End, as today
    MaxSpansPerTrace int              // 0 means that the backend applies its own default
}

type TraceChunk struct {
    Spans     ptrace.Traces // spans of one trace
    Truncated bool
}

GetTraces(ctx context.Context, params GetTracesParams) iter.Seq2[[]TraceChunk, error]
```

The setting `max_spans_per_trace` configures `MaxSpansPerTrace`, the limit that the storage API and the query service share. Today the key is `max_trace_size`. Milestone M3 introduces `max_spans_per_trace` through the feature gate that Jaeger uses for renamed settings, and the old key must keep working while the gate is open. As a result, an operator who set the old key changes it when the gate closes. The query service always passes the operator's limit. With the value 0 a reader applies a default of its own. The readers of Jaeger have none and return the whole trace. A remote storage server, which Jaeger does not control, may have one.

The iterator yields a slice of chunks, as it yields a slice of `ptrace.Traces` today. The slice lets a reader pass on several small traces that it received from the backend in one round trip, and it has the shape of the message that an endpoint sends (3.6).

The contract of the iterator keeps its existing rules and gains two:

- A chunk holds spans of one trace, and the chunks of one trace are consecutive, within a slice and from one slice to the next. The reader decides the number of spans in a chunk and the number of chunks in a slice. (As today.)
- The chunks of one trace hold at most `MaxSpansPerTrace` spans in total.
- When a trace has more spans than `MaxSpansPerTrace`, the last chunk of that trace has `Truncated` set. The reader then continues with the next trace ID of the request.

A reader learns that a trace has more spans than the limit by loading one span more than the limit. It does not return that span. The count covers the spans that the reader returns for the trace.
For example, a request names trace A with 25 spans and trace B with 15 spans, with `MaxSpansPerTrace` 20, and the reader makes chunks of 10 spans. The table lists the chunks in order; the reader may yield them in one slice or in several:

| Chunk | Trace | Spans | `Truncated` |
| --- | --- | --- | --- |
| 1 | A | 10 | false |
| 2 | A | 10 | true |
| 3 | B | 10 | false |
| 4 | B | 5 | false |

The response is one stream. It has no page token, because a caller that names several trace IDs wants all of them.

### 3.4 Storage readers stop at the limit

Each storage reader in the Jaeger repository stops loading a trace at `MaxSpansPerTrace` and sets `Truncated` on the last chunk, as 3.3 requires. For a request with one trace ID, it stops consuming the backend at the limit. With the value 0 it returns the whole trace, as the readers do today.

A reader that does not do this yet is listed in the inventory of RFC 0026 until a milestone fixes it. The cost of such a reader is what it is today: for a request with several trace IDs, it loads the spans above the limit.

### 3.5 Query service

`GetTraces` of the query service takes the trace IDs and `RawTraces`, and returns the same `iter.Seq2[[]TraceChunk, error]`. It fills `MaxSpansPerTrace` from the operator's setting and passes the parameters to the reader.

- **Raw traces.** The slices of the reader are returned as they arrive.
- **Adjusted traces.** The adjusters for clock skew and for duplicate spans need every span of a trace. The query service therefore collects the chunks of one trace, which the limit bounds, runs the adjusters, and returns the result as one chunk, as it does today. `Truncated` is set on it when the reader set it.
- **Trace summaries.** Three cases differ in whether the limit applies:
  - A backend that computes summaries itself over every span of a trace returns an exact summary, and the limit does not apply.
  - For a backend that cannot compute summaries, the query service loads the found traces by ID and computes the summaries. It passes the limit to the reader, which protects the memory of the query service. A summary that was computed from a truncated trace says so in a `truncated` field of the summary, which this RFC adds.
  - The Elasticsearch/OpenSearch reader computes a summary in the backend, over the spans inside the window that its settings allow around the search. It cannot know whether the trace has spans outside that window, so it does not set `truncated`: setting the field on every summary would carry no information. The operator widens the window with the settings of the reader. This is a known gap, which an index of the time range of each trace, as ClickHouse has, would close.
- **Archiving.** `ArchiveTrace` copies a whole trace from the reader to the archive writer and holds none of it. It loads the trace as a client loads a truncated one (3.1): in pages of `FindSpans` with a filter on the trace ID. Each request is bounded by `max_page_size`, and the archived trace is not cut. A backend without span search is open question 7.
- **Span search.** The largest page of `FindSpans` is `max_page_size`.
- **Interceptors.** `OnTraceResult` of a query interceptor keeps its signature and works on the spans of the chunks, as `[]ptrace.Traces`. It does not receive `Truncated`, because Jaeger applies and reports the limits and an operator's plugin does not. The query service notes the trace ID of each truncated chunk of a slice before it calls the interceptor, and after the call it sets the field on the last element of the result that holds spans of that trace, so an interceptor cannot lose it. The query service matches by trace ID and not by position, because the interface lets an interceptor return fewer elements than it received. When an interceptor removes every span of the last chunk of a truncated trace and the query service has already returned spans of that trace, the query service returns a chunk without spans and with `Truncated` set. The client attributes it to the trace that it was receiving, because the chunks of one trace are consecutive. When no span of the trace was returned, the client never saw the trace, and the chunk is dropped. An interceptor sees a trace after the limit was applied, because the limit is applied where the data is loaded. Today the limit is applied after the interceptors.

The warning attribute that the query service puts on the first span of a cut trace today is not written by the new path. The existing call `GetTrace` of `api_v3` is served from the new path, and its handler writes the warning from `Truncated`, so its clients see no change for an adjusted trace.

**The timeout of a request** is not set in the query service. The HTTP server and the gRPC server of the query extension set a deadline of `request_timeout` on the context of each request to the query API, in one middleware and one interceptor. A deadline that the client set and that ends sooner still applies, because a context keeps the earliest deadline. The query service passes that context to every storage call that it makes for the request, as it does today, so one deadline covers the request whatever the number of storage calls.

The handler decides that a request was stopped at its deadline (R5, time) from the error of the context of the request and not from the error that the backend returned. A timeout of the backend's own client, which is not a deadline of the request, therefore keeps the status that it has today.

`request_timeout` has a default, so the change is breaking for a deployment whose slowest query runs longer than the default. The PR that adds the setting is marked as breaking, and the operator raises the setting.

### 3.6 Query API

`api_v3` gains one call that has the shape of the storage call:

```proto
rpc GetTraces(GetTracesRequest) returns (stream GetTracesResponse);

message GetTracesRequest {
  repeated GetTraceParams query = 1; // trace ID and the optional start_time and end_time, one entry per trace
  bool raw_traces = 2;
}

message GetTracesResponse {
  repeated TraceChunk chunks = 1;
}

message TraceChunk {
  opentelemetry.proto.trace.v1.TracesData spans = 1; // spans of one trace
  bool truncated = 2;
}
```

- One message holds one or more chunks, so an endpoint can send several small traces in one message.
- The endpoint bounds the encoded size of a message with the bound of 3.1, which is how #10543 is fixed. Only an endpoint knows how a span is encoded, so the storage API and the query service do not bound a chunk. The endpoint sends a slice that it receives from the query service as one message when the encoded size of the slice is within the bound. Otherwise it sends the chunks of the slice, and the spans of a chunk that is itself above the bound, in as many messages as the bound requires. A client that has lowered its receive limit below the default is not served by the constant; a header that states the client's limit can be added later without a change to the request.
- A single span whose encoded size is above the bound is sent alone in a message that exceeds the bound, and a gRPC client with the default limit then fails the stream. Milestone M9 removes that case.
- A trace ID that the storage does not find yields no chunks, and the other traces of the request are returned. The request fails with `NOT_FOUND` only when no trace of the request was found, which is what `GetTrace` does today for its one trace ID. A trace of another tenant is answered in the same way as a trace that does not exist, because neither yields a chunk.
- When a trace of the request fails to load, the stream ends with the error, as today, and the message of the error names the trace ID that failed. Every trace before the one that failed was sent whole. The client asks again for the failed trace and for the trace IDs after it.
- The HTTP form of the call is `POST /api/v3/traces/chunked` with the request as the body, because `GET /api/v3/traces` is the trace search. It always returns the sequence of messages as a stream and has no form that is built whole in memory: the route is new, so no client depends on a single JSON document from it. The protocol for a stream over HTTP is the subject of RFC 0018, which is a draft, so the HTTP form is a milestone of its own (M12) that waits for it. The gRPC call does not wait for it.
- `GetTrace` of `api_v3` is deprecated once the UI and the MCP tools use `GetTraces`, so that two calls do not stay as alternatives for one job.
- The MCP tools that load one trace report `truncated` in their result, so that an agent knows that it has a part of the trace.
- The UI loads a trace with `GetTraces` and shows that the trace is truncated at the level of the trace, not in the detail panel of one span.

### 3.7 `FindTraces`

`FindTraces` runs a search and returns every span of every trace that matched, so one response holds up to the search depth times `max_spans_per_trace` spans. A search for trace IDs followed by `GetTraces` returns the same spans, and the Jaeger UI no longer calls `FindTraces`. It is removed from `tracestore.Reader` and from the query service, and nothing is added to the storage API in its place. Every load of whole traces then goes through `GetTraces`, so the rest of this RFC changes one method and not two.

Until the call is gone from the query API, its handlers call `FindTraceIDs` and then `GetTraces` of the query service, so the limits of `GetTraces` apply to it. The feature gate `jaeger.query.disableFindTraces` makes the call of `api_v3` answer `Unimplemented`, and the gate moves to Beta and to Stable by date. Once it is Stable, the rpc is marked as deprecated in the IDL and the remaining code is deleted. The `FindTraces` rpc of the remote storage API is deprecated in the same way.

### 3.8 Remote storage API

The server of the remote storage API is an endpoint, so it bounds its messages as 3.6 describes. Its response to `GetTraces` is a stream of OTLP `TracesData` today. The contract of that rpc allows one trace in a message, and the message cannot carry `truncated`. A new rpc, `GetTracesChunked`, takes `max_spans_per_trace` in its request and returns a stream of messages with the shape of the `GetTracesResponse` of 3.6, so that neither the server nor Jaeger's client regroups the chunks. The existing `GetTraces` rpc stays for a server and a client of different versions: replacing its response type would break them, because the two messages do not share a wire format. Jaeger's client calls the new rpc and falls back to the old one when the server answers `Unimplemented`. After a fallback, the query service's client sets `Truncated` from its own count. This count is needed only for a remote storage server that Jaeger does not control, because Jaeger cannot fix its reader; the readers of the repository do not need it (3.4).

Jaeger does not control a remote storage server, so the limits of such a server are its own. Jaeger's client always sends the operator's limit in `max_spans_per_trace`. The `remote-storage` binary of Jaeger is a reference server, and its own limits are outside this RFC.

### 3.9 Binding decisions

1. The limit on the spans of a trace applies to every request that loads traces, raw or adjusted, and no request parameter turns it off. Archiving copies a whole trace in pages of a span search.
2. A truncated result is reported in `TraceChunk.Truncated` in Go and in `truncated` in the protocol. The warning attribute is written only by the handler of the existing `GetTrace` call (3.5).
3. The storage API and the query service count spans and do not bound a chunk. A bound on a message is in bytes and exists only in an endpoint. Neither the bound on a message nor the timeout of a request is a field of a request.
4. Every storage reader in the repository enforces the contract of `GetTraces` (3.4), so a response does not depend on the backend. A reader that does not is listed in the inventory of RFC 0026 until it is fixed.
5. `GetTraces` returns one stream and has no page token.
6. `FindTraces` is not a method of the storage API or of the query service, and the storage API gains no function in its place.
7. The server that receives a request sets its deadline. The query service sets none and passes the context of the request to every storage call.
8. The query service sets `Truncated` itself. An interceptor does not receive the field and cannot clear it.

## 4. Milestones

Each milestone is one or more PRs and leaves `main` working. M1 to M4 are in order; the others depend only on the milestone that each names.

| Milestone | Content | Depends on |
| --- | --- | --- |
| M1 | `FindTraces` leaves the storage API and the query service, and the feature gate is added (3.7). In progress, as one stack: [#10604](https://github.com/jaegertracing/jaeger/pull/10604), [#10605](https://github.com/jaegertracing/jaeger/pull/10605), [#10606](https://github.com/jaegertracing/jaeger/pull/10606), [#10607](https://github.com/jaegertracing/jaeger/pull/10607), [#10608](https://github.com/jaegertracing/jaeger/pull/10608), [#10609](https://github.com/jaegertracing/jaeger/pull/10609), [#10610](https://github.com/jaegertracing/jaeger/pull/10610), [#10613](https://github.com/jaegertracing/jaeger/pull/10613), [#10618](https://github.com/jaegertracing/jaeger/pull/10618), [#10622](https://github.com/jaegertracing/jaeger/pull/10622), and [jaeger-idl #240](https://github.com/jaegertracing/jaeger-idl/pull/240) for the deprecation. | — |
| M2 | `GetTracesParams` and `TraceChunk` in the storage API, and every reader adapted to the new signature. Every caller passes 0, so no response changes. The PR adds each reader that loads a whole trace before its first chunk to the inventory of RFC 0026. | M1 |
| M3 | Query service: `GetTraces` returns chunks, the limit applies to raw traces and to the traces that are loaded for trace summaries, and a trace summary gains the `truncated` field. This milestone sets the default of `max_spans_per_trace` (today `max_trace_size`) to 100,000, and a value of 0 must fail the validation, which closes entry 7.1.3 of RFC 0026. The milestone delivers entry 6.5.12 of RFC 0027, so that a client can page through a trace that it truncates, and `ArchiveTrace` loads a trace that way. The PR adds the summaries of Elasticsearch/OpenSearch (3.5) to the inventory of RFC 0026. The existing API calls keep their responses for an adjusted trace. Breaking for every deployment, as 3.1 describes. | M2 |
| M4 | `GetTraces` in `api_v3` over gRPC, with `max_trace_ids` and the bound on the size of a message. The MCP tools report `truncated`. | M3 |
| M5 | The UI loads traces with `GetTraces` and shows a truncated trace as such | M4 |
| M6 | Support inside a backend, one PR for each: the reader stops loading at `MaxSpansPerTrace` for a request with several trace IDs | M2 |
| M7 | `GetTracesChunked` in the remote storage API, in Jaeger's client and in the reference `remote-storage` binary | M2 |
| M8 | `GetTrace` of `api_v3` is deprecated behind a feature gate | M5 |
| M9 | An endpoint cuts the attributes of a span whose encoded size is above the bound on a message and records a warning on that span, so that the stream does not fail | M4 |
| M10 | `request_timeout`, set by the HTTP and gRPC servers of the query extension, with a default, and the status of a request that is stopped at its deadline (3.5). Breaking for a deployment whose slowest query runs longer than the default. | — |
| M11 | `max_page_size` replaces the constant `tracestore.MaxPageSize` in the Elasticsearch/OpenSearch and ClickHouse readers, which closes that half of entry 7.1.2 of RFC 0026 | — |
| M12 | The HTTP form of `GetTraces`, which always streams | M4 and RFC 0018 |

## 5. Open questions

Each question states the choice that this RFC recommends. A question is removed from this list when it is decided, and the decision moves into section 3.

1. **Is `GetTracesChunked` needed in the remote storage API?** The alternative adds one field, `max_spans`, to the `GetTraceParams` of the existing `GetTraces` rpc, and Jaeger sets `Truncated` from its own count of the spans that it receives. It needs no new rpc, no new messages and no fallback for an older server. It gives up two things: a server cannot send several small traces in one message, and a server cannot report a truncation that Jaeger did not count. Recommended: keep `GetTracesChunked`, which is what [jaeger-idl PR 239](https://github.com/jaegertracing/jaeger-idl/pull/239) adds.
2. **Does `request_timeout` apply to `POST /api/archive/{trace_id}`?** Archiving copies a whole trace, whatever its size, so it can take longer than a query. An exemption means that the middleware knows one path. Recommended: no exemption; an operator who archives very large traces sets the timeout for that.
3. **Which routes does `request_timeout` cover?** The HTTP server of the query extension also serves the UI assets, the MCP endpoint and the AI endpoints, which hold long-lived streams. Recommended: the routes of the query API only, `/api/v3` and `/api`, and every call of the gRPC services of the query extension (`api_v3.QueryService`, `api_v3.Capabilities` and `api_v2.QueryService`). An MCP tool calls the query service inside the process and gets no deadline from this setting.
4. **A truncated raw trace on the existing calls.** `GetTrace` of `api_v3` returns OTLP `TracesData` and can report a truncation only through the warning attribute that an adjusted trace carries today. With M3 a raw trace can be truncated, and the choice is whether it carries that attribute, which a raw trace never had. Recommended: it carries the attribute, because the alternative is a truncated trace with no sign of it.
5. **The default of `request_timeout`.** A default that is too low fails searches that succeed today, and one that is too high does not free a request that is stuck. No measurement of the duration of queries backs a value. Recommended: 60 seconds.
6. **`GetTracesParams` beside `GetTraceParams`.** The request type and the existing type for one trace ID differ by one letter. Recommended: M2 renames the existing type to `TraceIDParams`, which touches about 50 files.
7. **Archiving on a backend without span search.** `ArchiveTrace` there can load a trace only with `GetTraces`, which cuts it at the limit. The choices are to archive the cut trace or to fail the request. Recommended: fail the request with an error that names the limit, because an archive that silently lacks spans cannot be repaired once the primary storage has expired them. The cost is that a trace above the limit cannot be archived on such a backend until the operator raises the limit.

## 6. Out of scope

**Where the adjusters run.** Three adjusters need a whole trace: clock skew, duplicate spans, and span IDs shared by a client and a server span. They are the reason that an adjusted trace is collected in the query service. Moving them to the consumers of a trace would remove that step, at the price of a second implementation in the UI and of a behavior change for `api_v3` clients. The limits of this RFC bound the collected trace, so the design does not depend on that move.

**The memory used by concurrent requests.** The limits of this RFC bound one response. They do not bound the sum over the requests that the query service serves at the same time, which is the second half of what issue [#1051](https://github.com/jaegertracing/jaeger/issues/1051) asks for. A limit on one response is a precondition for that work: once the largest response is known, a limit on the number of concurrent requests gives a predictable worst case.

**A limit on the width of the time range of a search.** A maximum on the width of a time range (R2, query) is not part of this RFC. `request_timeout` (3.5) already ends a search that runs too long.

