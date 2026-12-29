# RFC 0025: Limits on Query Responses

- **Status:** Draft
- **Author:** Yuri Shkuro
- **Created:** 2026-12-19
- **Last Updated:** 2026-12-29
- **Issues:** [#10533](https://github.com/jaegertracing/jaeger/issues/10533) (a cut trace is not visible to a client), [#10543](https://github.com/jaegertracing/jaeger/issues/10543) (a trace sent as one gRPC message of any size), [#1051](https://github.com/jaegertracing/jaeger/issues/1051) (the query service runs out of memory on a large trace), [#6467](https://github.com/jaegertracing/jaeger/issues/6467) (HTTP responses of `api_v3` are not streamed)
- **Related:** [RFC 0014](./0014-search-result-pagination.md), [RFC 0016](./0016-span-search.md), [RFC 0018](./0018-streaming-http-api.md), [RFC 0026](./0026-service-behavior-rules.md), [RFC 0027](./0027-time-range-semantics.md)

---

## Abstract

The query service can return a trace of any size, and a single trace of several hundred thousand spans is enough to exhaust the memory of the query service or the time budget of a request. [RFC 0026](./0026-service-behavior-rules.md) states how a service of Jaeger behaves at a limit. The design will apply those rules to the calls that load the spans of a trace: the storage API will receive the limit and will stop loading at it, a response that reaches the limit will say so in a field, and a new call of the query API will stream traces in messages of bounded size. Section 1 lists the problems. Section 2 names the rules of RFC 0026 that apply, section 3 is the design, and section 4 splits it into milestones.

## 1. Motivation

In this RFC "the query service" is the Go type `querysvc.QueryService`, and "an endpoint" is a handler that serves a network API. RFC 0026 calls the two together a service.

A span is the unit that every query API of Jaeger returns, and two calls return spans in a number that the caller does not control: loading traces by ID (`GetTraces` of the storage API, `GetTrace` of the query APIs) and span search (`FindSpans`). A third, the trace search of the query APIs that returns whole traces (`FindTraces`), is disabled by default and will be removed (3.7).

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
| Trace search that returns whole traces (`FindTraces`), which is disabled by default | The same as for a trace by ID, because the call searches for trace IDs and then loads those traces by ID: `max_spans_per_trace` for each adjusted trace, none with `raw_traces` |
| Span search (`FindSpans`) | A page of at most 10,000 spans. The value is a constant (`tracestore.MaxPageSize`), and an operator cannot change it. |
| Trace summaries, which load the traces of a page by ID | none. The query service calls the storage reader directly. |
| Archiving a trace | none. The query service copies the trace from the reader to the archive writer chunk by chunk. |

As a result, an operator who sets `max_spans_per_trace` to protect the query service has not limited a request with `raw_traces`, and cannot lower the limit of span search. Issue [#1051](https://github.com/jaegertracing/jaeger/issues/1051) reports the query service running out of memory while it loads a large trace.

### P4. The limit is for one trace, not for one response

Rule broken: R2 (query) of RFC 0026.

`max_spans_per_trace` limits each trace. A request that names 100 trace IDs may return 100 times the limit. No setting limits the number of spans in one response.

### P5. The spans above the limit cannot be requested

A client that receives a cut trace has no request that returns the rest of it within a limit. Its choices today are a request with `raw_traces`, which returns the whole trace without any limit, and span search with a filter on the trace ID, which a backend that cannot paginate refuses when the request carries a page token.

### P6. The caller does not control the size of a chunk

Rule broken: R1 (response size) of RFC 0026.

A storage reader returns a trace as a sequence of chunks and decides the number of spans in each. The contract of the storage API states only that a chunk holds spans of one trace and that the chunks of one trace are consecutive. A caller that streams the chunks to a client cannot state the largest message that the client accepts. Issue [#10543](https://github.com/jaegertracing/jaeger/issues/10543) reports the result for the gRPC calls of `api_v3`. An adjusted trace is sent as one message, and a raw trace as one message for each chunk of the reader, which holds up to 10,000 spans with Elasticsearch/OpenSearch. A gRPC client rejects a received message above its limit, which is 4 MiB by default, and the report shows a trace of about 5,000 spans that exceeded it. The client cannot know the largest message in advance, so it can only raise its limit to a guess.

### P7. The query API and the storage API have different shapes

The storage API and the query service load traces with one call that takes several trace IDs. The query APIs offer `GetTrace` for one trace ID, and its `api_v3` response is a stream of OTLP `TracesData`, a message that Jaeger does not define and cannot extend with a field such as "this trace was cut". A fix for P1 needs a new response type, so a new response type needs a new call.

### P8. A request has no limit in time

Rule broken: R5 (time) of RFC 0026.

A request to the query extension has a deadline only when its client sets one, which a gRPC client can do and a browser does not. Without one, a request runs until the backend answers or the client gives up. The limits on spans do not bound the time: a search over a wide time range can run for minutes and return ten traces. The HTTP server of the query extension is created without a write timeout unless the operator configures one. Some backends have a timeout of their own (`query_timeout` of Elasticsearch/OpenSearch, `timeout` of Cassandra), but it bounds one query to the database, and one request can run many of them.

## 2. The rules of RFC 0026 that apply

RFC 0026 applies its rules to each new method of a service and to each change in the behavior of an existing method. `api_v3` will gain `GetTraces`, the remote storage API will gain `GetTracesChunked`, and the limits of the existing calls will change. The table names each rule that applies and the part of this RFC that satisfies it.

| Rule | Problem | How this RFC satisfies it |
| --- | --- | --- |
| R1 (response size) | P6 | `GetTraces` will return a stream, over gRPC and over HTTP (3.6). |
| R2 (query) | P4 | A request with more trace IDs than `max_trace_ids` will be rejected with `INVALID_ARGUMENT`, and a `page_size` above `max_page_size` will be reduced (3.1). The width of a time range is not covered (section 6). |
| R4 (memory) | P2, P3 | `max_spans_per_trace` will bound the trace that the query service collects for the adjusters and for a summary (3.5). A reader that loads a whole trace before its first chunk does not satisfy the rule until its M6 change. |
| R5 (time) | P8 | `request_timeout` will be set by the server that receives the request (3.5). |
| R6 (truncation) | P1 | A chunk and a trace summary will carry `truncated` (3.5, 3.6). The summaries of Elasticsearch/OpenSearch are a known gap (3.5). |
| R7 (partial results) | | A trace that fails to load will end the stream with an error (3.6). |
| R8 (error codes) | | The calls will return `INVALID_ARGUMENT` for a request above `max_trace_ids`, `NOT_FOUND` when no trace of a request was found, and `DEADLINE_EXCEEDED` at the deadline (3.5, 3.6). |
| R12 (tenants) | | A trace of another tenant will be answered as a trace that does not exist (3.6). |

## 3. Design

### 3.1 Limits and who sets them

| Limit | Set by | Applies to | Today |
| --- | --- | --- | --- |
| Spans in one trace (`max_spans_per_trace`, `max_trace_size` today) | Operator; 100,000 by default | Every request that loads traces by ID, raw or adjusted, and the traces that the query service loads to compute trace summaries (3.5) | Exists; adjusted traces only; no limit by default |
| Spans in one page of a span search (`max_page_size`) | Operator; 10,000 by default | `FindSpans` | The constant 10,000 |
| Trace IDs in one request (`max_trace_ids`) | Operator; 10,000 by default | `GetTraces` of `api_v3` and `GetTracesChunked` of the `remote-storage` binary | Does not exist |
| Bytes in one message (`max_message_size`) | Operator; 4 MiB less 1 KiB by default, which is below the 4 MiB default receive limit of a gRPC client and leaves 1 KiB for the envelope of the message | The new calls of `api_v3` and of the remote storage API | Does not exist |
| Duration of one request (`request_timeout`) | Operator; 60 seconds by default; a client's own deadline applies when it ends sooner | Every request to the query API, and `GetTracesChunked` of the `remote-storage` binary | Does not exist |

The table leaves three decisions to state:

- **The limit on spans must apply to each trace, not to a whole response (P4).** The response will be a stream that holds one trace at a time, so the number of trace IDs will not raise the memory that Jaeger uses. It will raise the number of lookups in the storage, which `max_trace_ids` will bound. The default of `max_trace_ids` will be the largest number of traces that one search returns (`tracestore.MaxSearchDepth`). As a result, the traces of any search can be loaded in one request.
- **A client loads the rest of a truncated trace with span search (P5).** A client that receives a cut trace will load the rest of it by calling `FindSpans` with a filter on the trace ID, one page at a time. That request needs no time range (RFC 0027, section 3.7). On a backend whose paging can skip spans, a cut trace with duplicate stored spans can come back incomplete, because paging can skip spans that tie on trace ID, span ID and start time (RFC 0016 §6.4). On a backend without span search, the spans above the limit cannot be requested.
- **The default of `max_spans_per_trace` and its wider reach will not sit behind a feature gate.** A cut trace is marked today by the warning attribute, and will be marked by the `truncated` field. As a result, a client will see the change. The rename of the key does sit behind a feature gate (3.3).

The new default and the wider reach will be breaking for a deployment in three ways. The PR that makes the change will be marked as breaking and will give the migration for each:

- A trace above 100,000 spans will be cut in a deployment that has not set `max_spans_per_trace`. The operator will raise the setting.
- `max_spans_per_trace: 0`, which means no limit today, will fail the validation at startup (RFC 0026, section 3).
- A client that passes `raw_traces` in order to load a whole trace will receive a truncated trace. It will page through the trace with `FindSpans`, which needs the `jaeger.query.pagination` gate to be enabled.
- A deployment that has disabled `jaeger.query.pagination` will have no way to page through a cut trace. Its operator will enable the gate, or will raise `max_spans_per_trace` above the largest trace, before the upgrade (3.5).

The default is backed by existing industry practice. Span sizes vary widely between installations, so the value is a starting point that an operator can change.

### 3.2 Loading traces by ID

A load of traces by ID is a lookup and not a search. `tracestore.Reader` and the remote storage API have `GetTraces`, which takes several trace IDs, and API v3 has `GetTrace`, which takes one. Each load will return at most a maximum number of spans for one trace, which the operator configures, and the response will report which traces the limit truncated. The current `GetTraces` response has no field that reports a truncated trace, so a load of several traces needs a method that applies the limit to each trace and reports each truncated trace.

The options are:

- **A. `GetTraces` at every layer.** Sections 3.6 and 3.8 define option A. API v3 will gain `GetTraces` with the shape of the storage call, and `GetTrace` will be deprecated once the UI and the MCP tools use `GetTraces` (section 3.6). The remote storage API will gain `GetTracesChunked`, because the response of its `GetTraces` cannot say that a trace was truncated. A chunk of a response will hold spans of one trace and will say whether that trace was truncated. The response will be one stream of bounded messages and will have no page token.
- **B. `FindSpans` in the storage API only.** API v3 and the query service would gain `GetTraces` as in option A. `tracestore.Reader` and the remote storage API would lose `GetTraces`, and the query service would serve a load with `FindSpans`. The storage request for `FindSpans` would gain an optional limit per trace. The query service would set it on every load of traces by ID, the loads for trace summaries included. A search and an archive would leave it empty, so they would not be truncated. The response of the reader would list the truncated traces.
- **C. `FindSpans` at every layer.** `FindSpans` would replace `GetTraces` in API v3 and in the storage API. A caller would filter by trace IDs and order by trace ID and then start time. The reader would keep the first spans of each trace up to the limit, and would apply the page after that cut. A reader that applies the per-trace cut and the page in one query would keep no count of each trace in the page token. A reader that cannot would carry that count, as footnote 10 says. The response would gain the list of the IDs of the truncated traces.
- **D. One `GetTrace` call per trace.** API v3 would gain no call, and the storage API would keep `GetTraces`. The client would send one `GetTrace` request for each trace ID, and each request would load one trace with the limit.

For example, trace A has 25 spans and trace B has 15, the limit is 20, and the page size is 10. With `FindSpans`, the first two pages would hold 20 spans of A, the second would list A among the truncated traces, and the next two pages would hold B.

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

- ¹ The Cassandra reader, the adapter for readers of the v1 storage API, and a storage plugin that serves `GetTraces` only have no `FindSpans`. Each would have to serve at least a filter on trace IDs, with the order, the limit per trace and page tokens. A page holds at most 10,000 spans, so without page tokens a longer trace cannot be loaded or archived whole. A reader would also need a capability that says it serves this filter and no other span search. The code that backs `GetTraces` of a reader is where that starts. For `GetTraces` at every layer, each reader will change its signature and will stop at the limit (sections 3.3 and 3.4).
- ² A load whose spans do not fit in one page would take several requests, and each request would apply the limit to the traces it holds again. For example, a trace of 30,000 spans at the limit of 20,000 spans would take two requests at a page size of 10,000 spans, and each request would hold a part of the trace.
- ³ On a backend without span search, the spans above the limit cannot be requested (section 3.1).
- ⁴ Sections 3.1 and 3.5 use `FindSpans`, filtered on one trace ID, to load the spans above the limit and to archive a trace.
- ⁵ The order by trace ID would keep the spans of one trace together, so the query service would hold one trace at a time.
- ⁶ `FindSpans` returns spans as stored (RFC 0016 §7), so option C would need a new path that collects each trace from its pages and adjusts it.
- ⁷ A time hint guides a lookup, and both of its instants can be the start of a span (RFC 0027 §3.8). The time range of a search filters spans and excludes its end. A query service that passes a hint as a range would drop spans without marking the trace as truncated, and traces with different hints would take one request each.
- ⁸ A request by trace ID needs no time range (RFC 0027 §3.7), so it would be able to omit the range and would give up the hints.
- ⁹ A search for the spans with an error in one trace would be truncated too, unless the reader applies the limit according to the shape of the filter.
- ¹⁰ The Elasticsearch/OpenSearch reader has the engine sort and cut each page with `search_after`, and no step limits the spans of each trace before the page. It would have to load one trace at a time and keep the count of that trace in the page token. Keeping the earliest spans would also make the Cassandra reader read the whole trace, which it stores by span ID.
- ¹¹ The storage API takes several trace IDs, and API v3 takes one.
- ¹² The reader keeps whichever spans it reads first. The method would require the earliest spans, as options B and C do.
- ¹³ `FindSpansResponse` would gain the list of the truncated traces.
- ¹⁴ `GetTrace` has no field that says that a trace was truncated. The query service reports it today with a warning on a span, and `GetTrace` will keep that warning.

This RFC recommends **option A, `GetTraces` at every layer**. With option C, a limit that protects a load would cut searches, and no call would be left that reads past the limit. Option B would avoid both, and it would be the closer choice: it would remove one method from every reader. It would also be the better option for archiving and for loading past the limit. Its cost would be that `FindSpans` in the storage API takes over everything that loading needs, which is a limit per trace and a list of the truncated traces; that every reader and storage plugin would then have to serve `FindSpans` for trace IDs with page tokens; and that the time hint of each trace would be lost or would cost a request per trace. The request would be `GetTraces` under the name of `FindSpans`, with a page on top. One call per trace would give a client no way to load a page of traces in one request. Option A will add a public call, which sections 3.6 and 3.8 deliver. The rows that decide the pick are the time hint row and the same-shape row, where option A scores 🟢 and option B scores ❌. The rows that option A loses are the single-method row and the row for loading past the limit and archiving a trace, and they matter less, because a lookup by ID is not a search. The objectives of RFC 0028, which is still a draft, cover new search: O3 says that a search for a new kind of entity needs no new RPC, storage method, route or MCP tool, and O6 says that the primary search methods form a small set. A lookup by ID falls outside both.

### 3.3 Storage API

`GetTraces` of `tracestore.Reader` will receive the limit and will return a chunk type that Jaeger defines. A parameter struct will replace the variadic list of trace IDs, because the limit belongs to the request and not to one trace ID:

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

The setting `max_spans_per_trace` will configure `MaxSpansPerTrace`, the limit that the storage API and the query service share. Today the key is `max_trace_size`. Milestone M3 will introduce `max_spans_per_trace` through the feature gate that Jaeger uses for renamed settings. The gate rejects `max_trace_size` when it is enabled, so the old key must keep working until the gate is enabled. As a result, an operator who set the old key will change it before the gate is enabled. The query service will always pass the operator's limit. With the value 0, a reader applies a default of its own, if it has one. The readers of Jaeger have none and return the whole trace. A remote storage server, which Jaeger does not control, may have one.

The iterator will yield a slice of chunks, as it yields a slice of `ptrace.Traces` today. The slice will let a reader pass on several small traces that it received from the backend in one round trip, and it will have the shape of the message that an endpoint sends (3.6).

The contract of the iterator will keep its existing rules and will gain two:

- A chunk must hold spans of one trace, and the chunks of one trace must be consecutive, within a slice and from one slice to the next. The reader decides the number of spans in a chunk and the number of chunks in a slice, as today.
- The chunks of one trace must hold at most `MaxSpansPerTrace` spans in total.
- When a trace has more spans than `MaxSpansPerTrace`, the last chunk of that trace must have `Truncated` set. The reader must then continue with the next trace ID of the request.

A reader must learn that a trace has more spans than the limit by loading one span more than the limit, and it must not return that span. The count must cover the spans that the reader returns for the trace. The reader will return the last chunk of a trace only after that, so earlier chunks can go out first.

For example, a request names trace A with 25 spans and trace B with 15 spans, with `MaxSpansPerTrace` 20, and the reader would make chunks of 10 spans. The table lists the chunks in order; the reader may yield them in one slice or in several:

| Chunk | Trace | Spans | `Truncated` |
| --- | --- | --- | --- |
| 1 | A | 10 | false |
| 2 | A | 10 | true |
| 3 | B | 10 | false |
| 4 | B | 5 | false |

The response will be one stream. It will have no page token, because a caller that names several trace IDs wants all of them.

### 3.4 Storage readers stop at the limit

Each storage reader in the Jaeger repository must stop loading a trace at `MaxSpansPerTrace` and must set `Truncated` on the last chunk, as 3.3 requires. For a request with one trace ID, it must stop consuming the backend at the limit. With the value 0, it must return the whole trace, as the readers do today.

A reader that does not do this yet is listed in the inventory of RFC 0026 until a milestone fixes it. The cost of such a reader is what it is today: for a request with several trace IDs, it loads the spans above the limit.

### 3.5 Query service

`GetTraces` of the query service will take the trace IDs and `RawTraces`, and will return the same `iter.Seq2[[]TraceChunk, error]`. It will fill `MaxSpansPerTrace` from the operator's setting and will pass the parameters to the reader.

- **Raw traces.** The query service will return the slices of the reader as they arrive. A trace will be known to be cut only with its last chunk, so the handler of `GetTrace` will put the warning on the last span that it sends for that trace (open question 2 recommends this placement).
- **Adjusted traces.** The adjusters for clock skew and for duplicate spans need every span of a trace. The query service therefore will collect the chunks of one trace, which the limit will bound, will run the adjusters, and will return the result as one chunk, as it does today. `Truncated` will be set on it when the reader sets it.
- **Trace summaries.** Three cases differ in whether the limit applies:
  - A backend that computes summaries itself over every span of a trace returns an exact summary, and the limit does not apply.
  - For a backend that cannot compute summaries, the query service will load the found traces by ID and will compute the summaries. It will pass the limit to the reader, which will protect the memory of the query service. A summary that was computed from a truncated trace will say so in a `truncated` field, which this RFC adds.
  - The Elasticsearch/OpenSearch reader computes a summary in the backend, over the spans inside the window that its settings allow around the search. It cannot know whether the trace has spans outside that window, so it does not set `truncated`: setting the field on every summary would carry no information. The operator widens the window with the settings of the reader. This is a known gap, which an index of the time range of each trace, as ClickHouse has, would close.
- **Archiving.** `ArchiveTrace` will copy a whole trace from the reader to the archive writer and will hold none of it. It will load the trace as a client will load a truncated one (3.1): in pages of `FindSpans` with a filter on the trace ID. Each request will be bounded by `max_page_size`, and the archived trace will not be cut. A backend without span search is open question 4.

Archiving can lose a span only when a retry stored it twice and the two copies straddle a page boundary. Elasticsearch/OpenSearch can lose such a copy, because `span_search_tie_break_by_id` is off by default (RFC 0016 §6.4). The copy that is lost is a duplicate of a span that the archive keeps, so `ArchiveTrace` does not fail for it. The same does not hold while `jaeger.query.pagination` is disabled: no page token is returned, so `ArchiveTrace` fails for a trace above `max_page_size` rather than writing a partial trace.
- **Span search.** The largest page of `FindSpans` will be `max_page_size`.
- **Interceptors.** `OnTraceResult` of a query interceptor will keep its signature and will work on the spans of the chunks, as `[]ptrace.Traces`. It will not receive `Truncated`, because Jaeger applies and reports the limits and an operator's plugin does not. The query service will note the trace ID of each truncated chunk of a slice before it calls the interceptor, and after the call it will set the field on the last element of the result that holds spans of that trace, so an interceptor cannot lose it. The query service will match by trace ID and not by position, because the interface lets an interceptor return fewer elements than it received. When an interceptor removes every span of the last chunk of a truncated trace and the query service has already returned spans of that trace, the query service must return a chunk without spans and with `Truncated` set. The client will attribute it to the trace that it was receiving, because the chunks of one trace must be consecutive. When no span of the trace was returned, the client will never see the trace, and the chunk must be dropped. An interceptor will see a trace after the limit is applied, because the limit will be applied where the data is loaded. Today the limit is applied after the interceptors.

The warning attribute that the query service puts on the first span of a cut trace today will not be written by the new path. The existing call `GetTrace` of `api_v3` will be served from the new path, and its handler will write the warning from `Truncated`. For an adjusted trace it will write the warning on the first span, as today, so its clients will see no change. For a raw trace it will write the warning on the last span that it sends (open question 2).

**The timeout of a request** will not be set in the query service. The HTTP server and the gRPC server of the query extension will set a deadline of `request_timeout` on the context of each request to the query API. A deadline that the client set and that ends sooner will still apply, because a context keeps the earliest deadline. The query service will pass that context to every storage call that it makes for the request, as it does today, so one deadline will cover the request whatever the number of storage calls.

The deadline will cover the HTTP routes of the query API and every call of the gRPC services `api_v3.QueryService`, `api_v3.Capabilities` and `api_v2.QueryService`. The HTTP server also serves the UI, the AI and MCP endpoints, which hold long-lived streams, and the OTLP proxy, and the deadline will not cover any of these. An MCP tool calls the query service inside the process, so it will get no deadline from this setting.

Archiving will have the same deadline as every other request, although it copies a whole trace and can take longer than a query, because an exemption would be a special case for one call. An operator who archives very large traces will raise the setting.

What happens to the work in the storage at the deadline depends on the backend. The ClickHouse storage will stop its query at the deadline. It will pass the cancellation of the request to its driver but not the time of the deadline, because the driver sends that time to the server as the setting `max_execution_time`, which the server refuses from a user with `readonly=1`. The Cassandra and Badger storages ignore the context of the request when they load spans, so that work runs to its end after the deadline, and a Cassandra search by duration or by tags also starts its remaining queries. This is a known gap.

A request that is stopped at its deadline will fail with `DEADLINE_EXCEEDED` over gRPC and with the status 504 over HTTP. The server will decide that a request was stopped at its deadline (R5, time) from the error of the context of the request and not from the error that the backend returned. A timeout of the backend's own client, which is not a deadline of the request, therefore will keep the status that it has today. An error that the request itself caused, such as an invalid argument, will also keep its status.

The default of `request_timeout` will be 60 seconds. No measurement of the duration of queries backs the value: a lower default would fail more of the searches that succeed today, and a higher one would free a stuck request later. The change will be breaking for a deployment whose slowest query runs longer than the default. The PR that adds the setting will be marked as breaking, and the operator will raise the setting.

### 3.6 Query API

`api_v3` will gain one call that will have the shape of the storage call:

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

- One message will hold one or more chunks, so an endpoint will be able to send several small traces in one message.
- The endpoint will bound the encoded size of a message with the bound of 3.1, which will fix #10543. Only an endpoint knows how a span is encoded, so the storage API and the query service will not bound a chunk. The endpoint will send a slice that it receives from the query service as one message when the encoded size of the slice is within the bound. Otherwise it will send the chunks of the slice, and the spans of a chunk that is itself above the bound, in as many messages as the bound requires. A client that has lowered its receive limit below the default is not served by the constant; a header that states the client's limit can be added later without a change to the request.
- A single span whose encoded size is above the bound will be sent alone in a message that exceeds the bound, and a gRPC client with the default limit will then fail the stream. Milestone M9 will remove that case.
- A trace ID that the storage does not find will yield no chunks, and the other traces of the request will be returned. The request will fail with `NOT_FOUND` only when no trace of the request was found, which is what `GetTrace` does today for its one trace ID. A trace of another tenant will be answered in the same way as a trace that does not exist, because neither will yield a chunk.
- When a trace of the request fails to load, the stream will end with the error, as today. The traces that were sent before it are whole. The client will ask again for the trace IDs it did not receive a complete trace for.
- The HTTP form of the call will be `POST /api/v3/traces/chunked` with the request as the body, because `GET /api/v3/traces` is the trace search. It will always return the sequence of messages as a stream and will have no form that is built whole in memory: the route is new, so no client depends on a single JSON document from it. The protocol for a stream over HTTP is the subject of RFC 0018, which is a draft, so the HTTP form will be a milestone of its own (M12) that waits for it. The gRPC call will not wait for it.
- `GetTrace` of `api_v3` will be deprecated once the UI and the MCP tools use `GetTraces`, so that two calls do not stay as alternatives for one job.
- The MCP tools that load one trace will report `truncated` in their result, so that an agent knows that it has a part of the trace.
- The UI will load a trace with `GetTraces` and will show that the trace is truncated at the level of the trace, not in the detail panel of one span.

### 3.7 `FindTraces`

`FindTraces` runs a search and returns every span of every trace that matched, so one response holds up to the search depth times `max_spans_per_trace` spans. A search for trace IDs followed by `GetTraces` returns the same spans, so neither `tracestore.Reader` nor the query service has a `FindTraces` method, and the storage API has no other method in its place. The query service loads whole traces only through `GetTraces`, so the rest of the design will change one method and not two.

The query APIs `api_v3` and `api_v2` still define the call. Their handlers serve it with the function `querysvc.FindTraces`, which calls `FindTraceIDs` and then `GetTraces` of the query service, so the limits of `GetTraces` apply to it. The feature gate `jaeger.query.disableFindTraces` makes this function refuse the call in both APIs, with `Unimplemented` over gRPC and with the status 501 over HTTP. The gate is in Beta and therefore enabled by default, and an operator can disable it to serve the call again. The Jaeger UI and the `find_traces` method of the Python SDK do not depend on the call: both search for trace summaries and load the spans of a trace by its ID.

The option to disable the gate is planned for removal in v2.26.0, when the gate will become Stable. Once it is Stable, the `FindTraces` rpcs of the query APIs will be marked as deprecated in the IDL and the remaining code will be deleted. Jaeger's client of the remote storage API does not call the `FindTraces` rpc of that API, and Jaeger's server answers it with `FindTraceIDs` and `GetTraces` for an older client. That rpc will be marked as deprecated without waiting for the gate.

### 3.8 Remote storage API

The server of the remote storage API is an endpoint, so it will bound its messages as 3.6 describes. Its response to `GetTraces` is a stream of OTLP `TracesData` today. The contract of that rpc allows one trace in a message, and the message cannot carry `truncated`. A new rpc, `GetTracesChunked`, will take `max_spans_per_trace` in its request and will return a stream of messages with the shape of the `GetTracesResponse` of 3.6, so that neither the server nor Jaeger's client regroups the chunks. The existing `GetTraces` rpc will stay for a server and a client of different versions: replacing its response type would break them, because the two messages do not share a wire format. Jaeger's client will call the new rpc and will fall back to the old one when the server answers `Unimplemented`. After a fallback, the query service's client will set `Truncated` from its own count. This count is needed only for a remote storage server that Jaeger does not control, because Jaeger cannot fix its reader; the readers of the repository do not need it (3.4).

Jaeger does not control a remote storage server, so the limits of such a server are its own. Jaeger's client will always send the operator's limit in `max_spans_per_trace`. The `remote-storage` binary of Jaeger is a reference server, and its own limits are outside this RFC.

### 3.9 Binding decisions

1. The limit on the spans of a trace must apply to every request that loads traces, raw or adjusted, and no request parameter must turn it off. Archiving is the one exception: it copies a whole trace in pages of a span search, and on a backend without span search, open question 4 decides (3.5).
2. A truncated result must be reported in `TraceChunk.Truncated` in Go and in `truncated` in the protocol. Only the handler of the existing `GetTrace` call must write the warning attribute (3.5).
3. The storage API and the query service must count spans and must not bound a chunk. A bound on a message must be in bytes and must exist only in an endpoint. Neither the bound on a message nor the timeout of a request must be a field of a request.
4. Every storage reader in the repository must enforce the contract of `GetTraces` (3.4), so a response must not depend on the backend. A reader that does not must be listed in the inventory of RFC 0026 until it is fixed.
5. `GetTraces` must return one stream and must have no page token.
6. `FindTraces` must not be a method of the storage API or of the query service, and the storage API must gain no function in its place.
7. The server that receives a request must set its deadline. The query service must set none and must pass the context of the request to every storage call.
8. The query service must set `Truncated` itself. An interceptor must not receive the field or clear it.
9. `ArchiveTrace` must not write a trace that it has not loaded whole. The one exception is a duplicate copy that a retry stored (3.5).

## 4. Milestones

Each milestone will be one or more PRs and will leave `main` working. M1 to M4 will go in order; the others will depend only on the milestone that each names.

| Milestone | Content | Depends on |
| --- | --- | --- |
| ✅ M1 | M1 will remove `FindTraces` from the storage API and the query service, and will add the feature gate (3.7). Implemented in this repository in [#10604](https://github.com/jaegertracing/jaeger/pull/10604), [#10605](https://github.com/jaegertracing/jaeger/pull/10605), [#10606](https://github.com/jaegertracing/jaeger/pull/10606), [#10607](https://github.com/jaegertracing/jaeger/pull/10607), [#10608](https://github.com/jaegertracing/jaeger/pull/10608), [#10609](https://github.com/jaegertracing/jaeger/pull/10609), [#10610](https://github.com/jaegertracing/jaeger/pull/10610), [#10613](https://github.com/jaegertracing/jaeger/pull/10613), [#10618](https://github.com/jaegertracing/jaeger/pull/10618), and [#10622](https://github.com/jaegertracing/jaeger/pull/10622). The deprecation of the `FindTraces` rpc of the remote storage API remains, in the open [jaeger-idl #240](https://github.com/jaegertracing/jaeger-idl/pull/240). | — |
| M2 | M2 will add `GetTracesParams` and `TraceChunk` to the storage API, and will adapt every reader to the new signature. Every caller will pass 0, so no response will change. The PR will add each reader that loads a whole trace before its first chunk to the inventory of RFC 0026. | M1 |
| M3 | M3 will make the query service's `GetTraces` return chunks, will apply the limit to raw traces and to the traces that are loaded for trace summaries, and will add the `truncated` field to a trace summary. This milestone will set the default of `max_spans_per_trace` (today `max_trace_size`) to 100,000, and a value of 0 will fail the validation, which closes entry 7.1.3 of RFC 0026. The milestone will deliver entry 6.5.12 of RFC 0027, so that a client can page through a trace that it truncates while `jaeger.query.pagination` is enabled, and `ArchiveTrace` will load a trace that way and fail as 3.5 describes. The milestone will add a test in which a retried span straddles a page boundary, with `span_search_tie_break_by_id` off and on, and checks that the archive holds every span once. The PR will add the summaries of Elasticsearch/OpenSearch (3.5) to the inventory of RFC 0026. The existing API calls will keep their responses for an adjusted trace. The milestone will be breaking for a deployment, as 3.1 describes. | M2 |
| M4 | M4 will add `GetTraces` in `api_v3` over gRPC, with `max_trace_ids` and the bound on the size of a message. The MCP tools will call `GetTraces` and will report `truncated`. | M3 |
| M5 | M5 will make the UI load traces with `GetTraces` and show a truncated trace as such. The UI is a browser client, so it will reach `GetTraces` only through the HTTP form (M12), and M5 will therefore wait for RFC 0018 too. Until M5 it will keep `GetTrace`, so `main` will work at every step. | M4 and M12 |
| M6 | M6 will add support inside a backend, one PR for each: each reader will stop loading at `MaxSpansPerTrace` for a request with several trace IDs | M2 |
| M7 | M7 will add `GetTracesChunked` to the remote storage API, to Jaeger's client and to the reference `remote-storage` binary | M2 |
| M8 | M8 will deprecate `GetTrace` of `api_v3` behind a feature gate | M5 |
| M9 | M9 will make an endpoint cut the attributes of a span whose encoded size is above the bound on a message and record a warning on that span, so that the stream will not fail | M4 |
| M10 | M10 will add `request_timeout`, set by the HTTP and gRPC servers of the query extension, with a default, and will set the status of a request that is stopped at its deadline (3.5). The milestone will be breaking for a deployment whose slowest query runs longer than the default. In progress in [#10705](https://github.com/jaegertracing/jaeger/pull/10705). | — |
| M11 | M11 will make `max_page_size` replace the constant `tracestore.MaxPageSize` in the Elasticsearch/OpenSearch and ClickHouse readers, which closes that half of entry 7.1.2 of RFC 0026 | — |
| M12 | M12 will add the HTTP form of `GetTraces`, which will always stream | M4 and RFC 0018 |

## 5. Open questions

Each question states the choice that this RFC recommends. A question is removed from this list when it is decided, and the decision moves into section 3.

1. **Is `GetTracesChunked` needed in the remote storage API?** The alternative would add one field, `max_spans`, to the `GetTraceParams` of the existing `GetTraces` rpc, and Jaeger would set `Truncated` from its own count of the spans that it receives. It would need no new rpc, no new messages and no fallback for an older server. It would give up two things: a server could not send several small traces in one message, and a server could not report a truncation that Jaeger did not count. Recommended: keep `GetTracesChunked`, which is what [jaeger-idl PR 239](https://github.com/jaegertracing/jaeger-idl/pull/239) adds.
2. **Where the warning of a truncated raw trace goes.** `GetTrace` of `api_v3` returns OTLP `TracesData` and reports a cut only through the warning attribute that an adjusted trace carries today. A raw trace will reach the client chunk by chunk, so the query service will learn that it is cut only with the last chunk, after earlier chunks have been sent (3.5). Recommended: for a raw trace, the handler will put the warning on the last span that it sends, which will need no buffering of the stream. An adjusted trace will keep the first span, as section 3.5 states. When an interceptor removes every span that the trace would still send, no span will be left to carry the warning, and the client will see no sign of the cut until `GetTraces` of `api_v3` (M4) will carry `truncated`.
3. **`GetTracesParams` beside `GetTraceParams`.** The request type and the existing type for one trace ID differ by one letter. Recommended: M2 will rename the existing type to `TraceIDParams`, which will touch about 50 files.
4. **Archiving on a backend without span search.** `ArchiveTrace` there can load a trace only with `GetTraces`, which cuts it at the limit. The choices are to archive the cut trace or to fail the request. Recommended: fail the request with an error that names the limit, because an archive that silently lacks spans cannot be repaired once the primary storage has expired them. The cost is that a trace above the limit will not be archived on such a backend until the operator raises the limit.

## 6. Out of scope

**Where the adjusters run.** Three adjusters need a whole trace: clock skew, duplicate spans, and span IDs shared by a client and a server span. They are the reason that an adjusted trace is collected in the query service. Moving them to the consumers of a trace would remove that step, at the price of a second implementation in the UI and of a behavior change for `api_v3` clients. The limits in section 3 will bound the collected trace, so the design does not depend on that move.

**The memory used by concurrent requests.** The limits in section 3 will bound one response. They will not bound the sum over the requests that the query service serves at the same time, which is the second half of what issue [#1051](https://github.com/jaegertracing/jaeger/issues/1051) asks for. A limit on one response is a precondition for that work: once the largest response is known, a limit on the number of concurrent requests gives a predictable worst case.
**A limit on the width of the time range of a search.** A maximum on the width of a time range (R2, query) is not part of this RFC. `request_timeout` (3.5) will end the request at its deadline, but the backend keeps working unless it honors the context of the request. Whether `request_timeout` bounds the cost of a wide search therefore depends on each backend.

