# RFC 0025: Limits on Queries

- **Status:** Draft
- **Author:** Yuri Shkuro
- **Created:** 2026-12-19
- **Last Updated:** 2026-12-29
- **Issues:** [#10533](https://github.com/jaegertracing/jaeger/issues/10533) (a cut trace is not visible to a client), [#10543](https://github.com/jaegertracing/jaeger/issues/10543) (a trace sent as one gRPC message of any size), [#1051](https://github.com/jaegertracing/jaeger/issues/1051) (the query service runs out of memory on a large trace), [#6467](https://github.com/jaegertracing/jaeger/issues/6467) (HTTP responses of `api_v3` are not streamed)
- **Related:** [RFC 0014](./0014-search-result-pagination.md), [RFC 0016](./0016-span-search.md), [RFC 0018](./0018-streaming-http-api.md), [RFC 0026](./0026-service-behavior-rules.md), [RFC 0027](./0027-time-range-semantics.md)

---

## Abstract

The query service can return a trace of any size, and a single trace of several hundred thousand spans is enough to exhaust the memory of the query service or the time budget of a request. [RFC 0026](./0026-service-behavior-rules.md) states how a service of Jaeger behaves at a limit. The design will apply those rules to the calls that load the spans of a trace: the query service will enforce the limit on the spans of a trace for every storage backend, a response that reaches the limit will say so in a field, the storage API will receive the limit so that a storage reader can stop loading at it, and a new call of the query API will stream several traces. The design will also limit the time range of a search and the size of a page. Section 1 lists the problems. Section 2 names the rules of RFC 0026 that apply, section 3 is the design, and section 4 splits it into milestones.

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

- When a request names one trace ID, the query service stops consuming the reader's iterator at the limit. A reader that returns a trace in parts, such as Elasticsearch/OpenSearch or ClickHouse, then stops loading. A reader that loads the whole trace before it returns the first part, such as Cassandra, has already loaded every span.
- When a request names several trace IDs, the query service cannot stop the iterator, because it would lose the traces that follow. It drops the spans above the limit as they arrive, and the reader loads every span of every trace.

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

`max_spans_per_trace` limits each trace. A request that names 100 trace IDs may return 100 times the limit. No setting limits the number of spans in one response.

### P5. The spans above the limit cannot be requested

A client that receives a cut trace has no request that returns the rest of it within a limit. Its choices today are a request with `raw_traces`, which returns the whole trace without any limit, and span search with a filter on the trace ID, which a backend that cannot paginate refuses when the request carries a page token.

### P6. The caller does not control the size of a chunk

Rule broken: R1 (response size) of RFC 0026.

A storage reader returns a trace as a sequence of chunks and decides the number of spans in each. The contract of the storage API states only that a chunk holds spans of one trace and that the chunks of one trace are consecutive. A caller that streams the chunks to a client cannot state the largest message that the client accepts. Issue [#10543](https://github.com/jaegertracing/jaeger/issues/10543) reports the result for the gRPC calls of `api_v3`. An adjusted trace is sent as one message, and a raw trace as one message for each chunk of the reader, which holds up to 10,000 spans with Elasticsearch/OpenSearch. A gRPC client rejects a received message above its limit, which is 4 MiB by default, and the report shows a trace of about 5,000 spans that exceeded it. The client cannot know the largest message in advance, so it can only raise its limit to a guess.

### P7. The query API and the storage API have different shapes

The storage API and the query service load traces with one call that takes several trace IDs. The query APIs offer `GetTrace` for one trace ID, and its `api_v3` response is a stream of OTLP `TracesData`, a message that Jaeger does not define and cannot extend with a field such as "this trace was cut". A fix for P1 needs a new response type, so a new response type needs a new call.

### P8. The limits on spans do not bound the time of a request

Rule broken: R5 (time) of RFC 0026. M9 fixed it for the query API, except for the gaps that entry 7.1.9 of RFC 0026 lists. M12 will fix it for the remote storage server of Jaeger, except for the work of a backend that ignores the context of the request (3.5).

A search over a wide time range can take minutes and return ten traces. Some backends have a timeout of their own (`query_timeout` of Elasticsearch/OpenSearch, `timeout` of Cassandra), but it bounds one query to the database, and one request can run many of them. Before `request_timeout` (M9), a request whose client set no deadline ran until the backend answered or the client gave up.

### P9. The time range of a search has no maximum width

Rule broken: R2 (query) of RFC 0026.

A client can search over a year of data. `request_timeout` ends the request, but it does not end the work of a backend that ignores the context of the request (3.5), so the timeout alone does not bound what a wide search costs the storage.

### P10. The number of requests in progress has no limit

Rule broken: R13 (overload) of RFC 0026.

A limit on the spans of one trace bounds the memory of one request. The memory of the process is the sum over the requests in progress, so enough clients that load large traces at the same time still exhaust it. Issue [#1051](https://github.com/jaegertracing/jaeger/issues/1051) proposes a limit on concurrent requests for this reason.

## 2. The rules of RFC 0026 that apply

RFC 0026 applies its rules to each new method of a service and to each change in the behavior of an existing method. `api_v3` will gain `GetTraces`, and the limits of the existing calls will change. The table names each rule that applies and the part of this RFC that satisfies it.

| Rule | Problem | How this RFC satisfies it |
| --- | --- | --- |
| R1 (response size) | P6 | `GetTraces` will return a stream, over gRPC and over HTTP (3.6). The encoded size of one message is a known gap, which milestone M8 will close. |
| R2 (query) | P4, P9 | A request with more trace IDs than `max_trace_ids_per_query`, a request with a `max_spans_per_trace` above the limit of the operator (3.5), a trace search with a `search_depth` above `max_traces_per_page`, and a search over a time range wider than `max_time_range` will be rejected with `INVALID_ARGUMENT`. A `page_size` above `max_spans_per_page` in a span search, or above `max_traces_per_page` in a trace search, will be reduced (3.1). |
| R4 (memory) | P2, P3 | `max_spans_per_trace` will bound the trace that the query service collects for the adjusters and for a summary (3.5), and `max_spans_per_page` will bound a page of `FindSpans` (3.1). Both limits will count spans and not bytes, so large spans are a known gap (RFC 0026, entry 7.1.18). The spans that a reader loads above the limit are a known gap (3.4). |
| R5 (time) | P8 | `request_timeout` will be set by the server that receives the request (3.5, 3.7). |
| R6 (truncation) | P1 | A chunk and a trace summary will carry `truncated` (3.5, 3.6). The summaries of Elasticsearch/OpenSearch (3.5), a raw trace that `GetTrace` returns without the warning (3.5), and the response of `ArchiveTrace`, which has no field that reports a cut, are known gaps. |
| R7 (partial results) | | A trace that fails to load will end the stream with an error (3.6). The incomplete results of Elasticsearch/OpenSearch are a known gap (RFC 0026, entry 7.1.17). |
| R8 (error codes) | | The calls will return `INVALID_ARGUMENT` for a request that R2 rejects or whose list of trace IDs is empty or has duplicates, `NOT_FOUND` when no trace of a request was found, and `DEADLINE_EXCEEDED` at the deadline (3.5, 3.6, 3.7). |
| R12 (tenants) | | A trace of another tenant will be answered as a trace that does not exist (3.6). |
| R13 (overload) | P10 | Section 3 does not cover this rule. Milestone M13 will design the limit. |

## 3. Design

### 3.1 Limits and who sets them

| Limit | Set by | Applies to | Today |
| --- | --- | --- | --- |
| Spans in one trace (`max_spans_per_trace`) | Operator; 100,000 by default; a `GetTraces` request of `api_v3` can set a lower value | Every request that loads traces by ID, raw or adjusted, archiving included, and the traces that the query service loads to compute trace summaries (3.5) | Exists; adjusted traces only |
| Spans in one page of a span search (`max_spans_per_page`) | Operator; 10,000 by default | Every span search of the query API and of the remote storage server of Jaeger (3.7) | The constant 10,000, in the query service and in some storage readers; the remote storage server applies none |
| Traces in one page of a trace search, or in the whole result when the client does not paginate (`max_traces_per_page`) | Operator; 10,000 by default | Every trace search of the query API and of the remote storage server of Jaeger (3.7) | The constant 10,000; the remote storage server applies it to `search_depth` only |
| Trace IDs in one request (`max_trace_ids_per_query`) | Operator; 10,000 by default | `GetTraces` of `api_v3` and of the remote storage server of Jaeger (3.7) | Does not exist |
| Duration of one request (`request_timeout`) | Operator; 60 seconds by default; a client's own deadline applies when it ends sooner | Every request to the query API, and every call of the remote storage API that the remote storage server of Jaeger receives, `Export` included; not the health and reflection services | Exists; the query API only |
| Width of the time range of a search (`max_time_range`) | Operator; 31 days by default | Every trace search and span search of the query API and of the remote storage server of Jaeger; a span search that needs no time range (RFC 0027, section 3.7) and sends none passes the check | Does not exist |

The table leaves four decisions to state:

- **The limit on spans must apply to each trace, not to a whole response (P4).** The response will be a stream that holds one trace at a time, so the number of trace IDs will not raise the memory that Jaeger uses. It will raise the number of lookups in the storage, which `max_trace_ids_per_query` will bound. The default of `max_trace_ids_per_query` will equal the default of `max_traces_per_page`. As a result, under the defaults, the traces that one search returns can be loaded in one request.
- **A `page_size` above `max_spans_per_page` or `max_traces_per_page` must be reduced to the setting, and a `search_depth` above `max_traces_per_page` must be rejected with `INVALID_ARGUMENT`.** On a backend that can paginate, a client that receives a smaller page than it asked for continues with the page token. RFC 0014, section 6.2, states what a client receives from a backend that cannot. A trace search with `search_depth` has no page token on any backend, so the client could not load the traces that a reduced depth would leave out.
- **A client loads the rest of a truncated trace with span search (P5).** A client that receives a cut trace will load the rest of it by calling `FindSpans` with a filter on the trace ID, one page at a time. That request needs no time range (RFC 0027, section 3.7). On a backend without span search, the spans above the limit cannot be requested.
- **The wider reach of `max_spans_per_trace` will not sit behind a feature gate.** A cut trace is marked today by the warning attribute, and will be marked by the `truncated` field too. As a result, a client that loads a trace will see the change. The response of `ArchiveTrace` will not report a cut (section 2, R6).

The wider reach of `max_spans_per_trace` will be breaking for a deployment in three ways. The PR that makes the change will be marked as breaking and will give the migration for each:

- A client that passes `raw_traces` in order to load a whole trace will receive a truncated trace. It will page through the trace with `FindSpans`, which needs the `jaeger.query.pagination` gate to be enabled.
- A deployment that has disabled `jaeger.query.pagination` will have no way to page through a cut trace. Its operator will enable the gate, or will raise `max_spans_per_trace` above the largest trace, before the upgrade.
- A trace above the limit will be archived up to the limit, where today it is archived whole. A client that loads the trace itself and sends it to another storage will get the same result. An operator who needs more spans in the archive will raise `max_spans_per_trace`.

The default of `max_spans_per_trace` is backed by existing industry practice. Span sizes vary widely between installations, so the value is a starting point that an operator can change.

### 3.2 Loading traces by ID

A load of traces by ID is a lookup and not a search. `tracestore.Reader` and the remote storage API have `GetTraces`, which takes several trace IDs, and API v3 has `GetTrace`, which takes one. Each load will return at most a maximum number of spans for one trace, which the operator configures, and the response will report which traces the limit truncated.

The options are:

- **A. `GetTraces` at every layer.** Sections 3.6 and 3.7 define option A. API v3 will gain `GetTraces` with the shape of the storage call, and `GetTrace` will be deprecated once the UI and the MCP tools use `GetTraces` (section 3.6). The remote storage API will keep its `GetTraces`, which will gain the limit in the request and an attribute that reports a truncated trace. A chunk of a response will hold spans of one trace and will say whether that trace was truncated. The response will be one stream and will have no page token.
- **B. `FindSpans` in the storage API only.** API v3 and the query service would gain `GetTraces` as in option A. `tracestore.Reader` and the remote storage API would lose `GetTraces`, and the query service would serve a load with `FindSpans`. The storage request for `FindSpans` would gain an optional limit per trace. The query service would set it on every load of traces by ID, the loads for trace summaries included. A search would leave it empty, so it would not be truncated. The response of the reader would list the truncated traces.
- **C. `FindSpans` at every layer.** `FindSpans` would replace `GetTraces` in API v3 and in the storage API. A caller would filter by trace IDs and order by trace ID and then start time. The reader would keep the first spans of each trace up to the limit, and would apply the page after that cut. A reader that applies the per-trace cut and the page in one query would keep no count of each trace in the page token. A reader that cannot would carry that count, as footnote 10 says. The response would gain the list of the IDs of the truncated traces.
- **D. One `GetTrace` call per trace.** API v3 would gain no call, and the storage API would keep `GetTraces`. The client would send one `GetTrace` request for each trace ID, and each request would load one trace with the limit.

For example, trace A has 25 spans and trace B has 15, the limit is 20, and the page size is 10. With `FindSpans`, the first two pages would hold 20 spans of A, the second would list A among the truncated traces, and the next two pages would hold B.

| Criterion | A: `GetTraces` at every layer | B: `FindSpans` in the storage API only | C: `FindSpans` at every layer | D: One `GetTrace` call per trace |
|---|:-:|:-:|:-:|:-:|
| Every reader that loads traces today can load them with no new code | 🟨¹ | ❌¹ | ❌¹ | 🟨¹ |
| Several traces are loaded by one request | 🟢 | 🟨² | 🟨² | ❌ |
| The spans above the limit can still be loaded | 🟨³ | 🟢¹ | ❌⁴ | 🟨³ |
| The query service adjusts the traces, for clock skew and duplicate spans | 🟢 | 🟢⁵ | ❌⁶ | 🟢 |
| Each trace can carry its own time hint, a start and an end that guide a lookup (RFC 0027 §3.8) | 🟢 | ❌⁷ | 🟨⁸ | 🟢 |
| The limit per trace applies to loads and to no search | 🟢 | 🟢 | ❌⁹ | 🟢 |
| The limit per trace can be applied on every backend that loads traces | 🟢 | 🟨¹⁰ | 🟨¹⁰ | 🟢 |
| The storage API has one method that returns the spans of named traces and of a search | ❌ | 🟢 | 🟢 | ❌ |
| The public API and the storage API have the same shape | 🟢 | ❌ | 🟢 | 🟨¹¹ |
| The spans that a truncated trace keeps are defined | 🟨¹² | 🟢 | 🟢 | 🟨¹² |
| Needs no new public call or field | ❌ | ❌ | 🟨¹³ | 🟨¹⁴ |

🟢 good, 🟨 partial, ❌ poor.

- ¹ The Cassandra reader, the adapter for readers of the v1 storage API, and a storage plugin that serves `GetTraces` only have no `FindSpans`. Each would have to serve at least a filter on trace IDs, with the order, the limit per trace and page tokens. A page holds at most 10,000 spans, so without page tokens a longer trace cannot be loaded whole. A reader would also need a capability that says it serves this filter and no other span search. The code that backs `GetTraces` of a reader is where that starts. For `GetTraces` at every layer, each reader will change its signature (section 3.3), and the query service will enforce the limit (section 3.4).
- ² A load whose spans do not fit in one page would take several requests, and each request would apply the limit to the traces it holds again. For example, a trace of 30,000 spans at the limit of 20,000 spans would take two requests at a page size of 10,000 spans, and each request would hold a part of the trace.
- ³ On a backend without span search, the spans above the limit cannot be requested (section 3.1).
- ⁴ Section 3.1 uses `FindSpans`, filtered on one trace ID, to load the spans above the limit. Option C would cut that search at the limit.
- ⁵ The order by trace ID would keep the spans of one trace together, so the query service would hold one trace at a time.
- ⁶ `FindSpans` returns spans as stored (RFC 0016 §7), so option C would need a new path that collects each trace from its pages and adjusts it.
- ⁷ A time hint guides a lookup, and both of its instants can be the start of a span (RFC 0027 §3.8). The time range of a search filters spans and excludes its end. A query service that passes a hint as a range would drop spans without marking the trace as truncated, and traces with different hints would take one request each.
- ⁸ A request by trace ID needs no time range (RFC 0027 §3.7), so it would be able to omit the range and would give up the hints.
- ⁹ A search for the spans with an error in one trace would be truncated too, unless the reader applies the limit according to the shape of the filter.
- ¹⁰ The Elasticsearch/OpenSearch reader has the engine sort and cut each page with `search_after`, and no step limits the spans of each trace before the page. It would have to load one trace at a time and keep the count of that trace in the page token. Keeping the earliest spans would also make the Cassandra reader read the whole trace, which it stores by span ID.
- ¹¹ The storage API takes several trace IDs, and API v3 takes one.
- ¹² A truncated trace keeps whichever spans the reader returns first. The method would require the earliest spans, as options B and C do.
- ¹³ `FindSpansResponse` would gain the list of the truncated traces.
- ¹⁴ `GetTrace` has no field that says that a trace was truncated. The query service reports it with a warning on a span today, and will keep that warning (section 3.5).

This RFC recommends **option A, `GetTraces` at every layer**. With option C, a limit that protects a load would cut searches, and no call would be left that reads past the limit. Option B would avoid both, and it would be the closer choice: it would remove one method from every reader. It would also be the better option for loading past the limit. Its cost would be that `FindSpans` in the storage API takes over everything that loading needs, which is a limit per trace and a list of the truncated traces; that every reader and storage plugin would then have to serve `FindSpans` for trace IDs with page tokens; and that the time hint of each trace would be lost or would cost a request per trace. The request would be `GetTraces` under the name of `FindSpans`, with a page on top. One call per trace would give a client no way to load a page of traces in one request. Option A will add a public call, which section 3.6 defines. The rows that decide the pick are the time hint row and the same-shape row, where option A scores 🟢 and option B scores ❌. The rows that option A loses are the single-method row and the row for the spans above the limit, and they matter less, because a lookup by ID is not a search. The objectives of RFC 0028, which is still a draft, cover new search: O3 says that a search for a new kind of entity needs no new RPC, storage method, route or MCP tool, and O6 says that the primary search methods form a small set. A lookup by ID falls outside both.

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

`MaxSpansPerTrace` will let a reader stop loading a trace early. The query service will pass the limit of the request or of the operator (3.5) and will enforce it whether the reader stops or not (3.4). With the value 0, only a limit of the backend itself may cut a trace. The storage backends of Jaeger have no such limit. A third-party storage server may have one.

The iterator will yield a slice of chunks, as it yields a slice of `ptrace.Traces` today. The slice will let a reader pass on several small traces that it received from the backend in one round trip, and it will have the shape of the message that an endpoint sends (3.6).

The contract of the iterator will keep its existing rules and will gain two:

- A chunk must hold spans of one trace, and the chunks of one trace must be consecutive, within a slice and from one slice to the next. The reader decides the number of spans in a chunk and the number of chunks in a slice, as today.
- When `MaxSpansPerTrace` is above 0, a reader may leave out the spans of a trace above that limit. It must return as many spans of the trace as the limit allows before it leaves out any, unless the backend itself has a lower limit.
- When a reader leaves out spans of a trace because of `MaxSpansPerTrace` or a limit of the backend itself, the last chunk of that trace must have `Truncated` set. The reader must then continue with the next trace ID of the request.

A reader that stops at the limit must learn that a trace has more spans by loading one span more than the limit. The count must cover the spans that the reader returns for the trace. The reader will return the last chunk of a trace only after that, so earlier chunks can go out first.

For example, a request names trace A with 25 spans and trace B with 15 spans, with `MaxSpansPerTrace` 20, and a reader that stops at the limit makes chunks of 10 spans. The table lists the chunks in order; the reader may yield them in one slice or in several:

| Chunk | Trace | Spans | `Truncated` |
| --- | --- | --- | --- |
| 1 | A | 10 | false |
| 2 | A | 10 | true |
| 3 | B | 10 | false |
| 4 | B | 5 | false |

The response will be one stream. It will have no page token, because a caller that names several trace IDs wants all of them.

### 3.4 The query service enforces the limit

The query service must enforce the limit on every trace that it loads by ID, for every storage backend:

- It must count the spans of each trace as the reader returns them, and must drop the spans above the limit.
- It must set `Truncated` on the last chunk that it returns for a trace when it dropped spans of that trace or when the reader set `Truncated`. When a chunk brings the count exactly to the limit, the query service must hold that chunk until the reader returns the next chunk or ends, because only then is it known whether the trace has more spans. When the reader returns an error instead, the query service must return the held chunk before the error.
- For a request with one trace ID, it must stop the iterator of the reader at the first span above the limit. For a request with several trace IDs it must not, because the traces that follow would be lost.

A reader that stops at the limit (3.3) is an optimization, and a reader that does not is within the contract. The ClickHouse and Elasticsearch/OpenSearch readers will stop at the limit (M5). No such change is planned for the other backends, such as Cassandra and Badger.

The cost of a reader that does not stop at the limit is the work and the memory that it spends on spans that the query service then drops. For a request with several trace IDs, such a reader loads the spans above the limit of every trace. A reader that loads a whole trace before it returns the first chunk does so for a request with one trace ID too, and a large enough trace can still exhaust the memory of the process. This is a known gap, and the inventory of RFC 0026 must list each such reader.

### 3.5 Query service

`GetTraces` of the query service will take the trace IDs and `RawTraces`, and will return `iter.Seq2[[]TraceChunk, error]`, with the chunk type of 3.3. It will also take the limit of the request, if the request sets one, and will reject a value above the operator's setting. When the operator's setting is 0, which means no limit and is possible only while its feature gate is disabled (RFC 0026, entry 7.1.3), a request will be able to set any `max_spans_per_trace`. The query service will enforce the limit of the request, or else the operator's setting `max_spans_per_trace`, and will pass the same value to the reader in `MaxSpansPerTrace`.

- **Raw traces.** The query service will return the chunks of the reader as they arrive, up to the limit.- **Adjusted traces.** The adjusters for clock skew and for duplicate spans need every span of a trace. The query service therefore will collect the chunks of one trace, which the limit will bound, will run the adjusters, and will return the result as one chunk, as it does today.
- **Trace summaries.** The summary type of the storage API and the one of `api_v3` will each gain a `truncated` field, and the query service will pass on the value that a backend sets. Three cases differ in whether the limit applies:
  - A backend that computes summaries itself does not receive the limit. A summary over every span of the trace is exact. A backend that computed the summary from a part of the trace, because of its own limit on spans per trace, must set `truncated`.
  - For a backend that cannot compute summaries, the query service will load the found traces by ID and will compute the summaries. The limit will apply to each of these traces and will protect the memory of the query service. It will set `truncated` on a summary that it computed from a truncated trace.
  - The Elasticsearch/OpenSearch reader computes a summary in the backend, over the spans inside the window that its settings allow around the search. It cannot know whether the trace has spans outside that window, so it does not set `truncated`: setting the field on every summary would carry no information. The operator widens the window with the settings of the reader. This is a known gap, which an index of the time range of each trace, as ClickHouse has, would close.
- **Archiving.** `ArchiveTrace` will load the trace from the primary reader with the operator's limit, and will write each chunk to the archive as it arrives, up to the limit.
- **Searches.** The query service will apply `max_spans_per_page` and `max_traces_per_page` (3.1) before it calls the storage.
- **Interceptors.** `OnTraceResult` of a query interceptor will keep its signature and will work on the spans of the chunks, as `[]ptrace.Traces`. It will not receive `Truncated`, because Jaeger applies and reports the limits and an operator's plugin does not. The query service will note the trace ID of each truncated chunk of a slice before it calls the interceptor, and after the call it will set the field on the last element of the result that holds spans of that trace, so an interceptor cannot lose it. The query service will match by trace ID and not by position, because the interface lets an interceptor return fewer elements than it received. The query service must drop a chunk that an interceptor left without spans, because its trace ID would reveal a trace that the interceptor hid. One exception applies: when the chunk is the last one of a truncated trace and spans of that trace were already returned, the query service must return it with the trace ID, without spans and with `Truncated` set. The query service must apply the limit before it calls the interceptors, so that an interceptor sees the same number of spans whether the reader stops at the limit or not. Today the limit is applied after the interceptors.

**The warning attribute** (P1) will stay, in addition to `Truncated`. After the interceptors have run, the query service will write it on every truncated trace that its `GetTraces` returns, for every caller. As a result, a response of the new `GetTraces` of `api_v3` will carry both the warning and `truncated`. An endpoint will not write the warning, `ArchiveTrace` will not write it to the archive, and a trace summary will not carry it. The span that carries it will depend on the kind of trace:

- **An adjusted trace** will have the warning on its first span, as today. The clients of the existing calls will see no change, with one exception: when an interceptor removes spans of a trace above the limit, the trace will hold fewer spans than today, because the removed spans will count toward the limit.
- **A raw trace** will have the warning on the last span of its last chunk, which is the chunk with `Truncated` set, because the earlier chunks may already have been returned when the query service learns of the cut. When an interceptor left that chunk without spans, the trace will have no warning, and a client of `GetTrace`, whose response has no `truncated` field, will see no sign of the cut. This is a known gap.

**The timeout of a request** will not be set in the query service. The HTTP server and the gRPC server of the query extension will set a deadline of `request_timeout` on the context of each request to the query API. A deadline that the client set and that ends sooner will still apply, because a context keeps the earliest deadline. The query service will pass that context to every storage call that it makes for the request, as it does today, so one deadline will cover the request whatever the number of storage calls.

The deadline will cover the HTTP routes of the query API and every call of the gRPC services `api_v3.QueryService`, `api_v3.Capabilities` and `api_v2.QueryService`. The HTTP server also serves the UI, the AI and MCP endpoints, which hold long-lived streams, and the OTLP proxy, and the deadline will not cover any of these. An MCP tool calls the query service inside the process, so it will get no deadline from this setting.

Archiving will have the same deadline as every other request, although it copies a trace and can take longer than a query, because an exemption would be a special case for one call. An operator who archives very large traces will raise the setting. An archive request that fails partway can leave a part of the trace in the archive, whatever the cause: `request_timeout`, a shorter deadline of the client, a client that cancels, a failure of either storage, or the time limit of a remote storage server. This is acceptable because such a request must return an error (binding decision 8), and a repeated request that succeeds will write every span that the reader returns, up to the limit, while the primary storage still holds the trace. The repeated request can store a span twice, which R9 (idempotency) of RFC 0026 accepts. `ArchiveTrace` returns every error that a storage reports, but a storage can lose spans without reporting it, which is a known gap (RFC 0026, entries 7.1.16 and 7.1.17).

What happens to the work in the storage at the deadline depends on the backend. The ClickHouse storage will stop its query at the deadline. It will pass the cancellation of the request to its driver but not the time of the deadline, because the driver sends that time to the server as the setting `max_execution_time`, which the server refuses from a user with `readonly=1`. The Cassandra and Badger storages ignore the context of the request when they load spans, so that work runs to its end after the deadline, and a Cassandra search by duration or by tags also starts its remaining queries. This is a known gap.

A request that is stopped at its deadline will fail with `DEADLINE_EXCEEDED` over gRPC and with the status 504 over HTTP. The server will decide that a request was stopped at its deadline (R5, time) from the error of the context of the request and not from the error that the backend returned. A timeout of the backend's own client, which is not a deadline of the request, therefore will keep the status that it has today. An error that the request itself caused, such as an invalid argument, will also keep its status.

The default of `request_timeout` will be 60 seconds. No measurement of the duration of queries backs the value: a lower default would fail more of the searches that succeed today, and a higher one would free a stuck request later. The change will be breaking for a deployment whose slowest query runs longer than the default. The PR that adds the setting will be marked as breaking, and the operator will raise the setting.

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

- A chunk will name its trace, because an interceptor can leave a chunk without spans (3.5).
- A request must name at least one trace ID and must name each trace ID once. The server will reject any other request with `INVALID_ARGUMENT`. It will compare the IDs after it parses them, so a 64-bit ID and the same ID padded to 128 bits are one ID. The response identifies traces and not entries of the request, so two entries for one trace with different time hints could not be answered separately.
- One message will hold one or more chunks, so an endpoint will be able to send several small traces in one message.
- Until milestone M8 limits the encoded size of a message, the endpoint will send each slice of chunks that the query service yields as one message of any size. An adjusted trace is one chunk (3.5), so one message will hold all of it. A client fails on a message above its own receive limit, as it does with `GetTrace` today (P6). In a request with several trace IDs the stream will end at that message, so the client will not receive the traces that follow. The client can raise its receive limit or send a lower `max_spans_per_trace`.
- A trace ID that the storage does not find will yield no chunks, and the other traces of the request will be returned. The request will fail with `NOT_FOUND` only when no trace of the request was found, which is what `GetTrace` does today for its one trace ID. A trace of another tenant will be answered in the same way as a trace that does not exist, because neither will yield a chunk.
- When a trace of the request fails to load, the stream will end with the error, as today. The traces that were sent before it are whole, except for the known gap in R7 (section 2). The client will ask again for the trace IDs it did not receive a complete trace for.
- The HTTP form of the call will be `POST /api/v3/traces` with the request as the body. `GET /api/v3/traces` stays the trace search. The IDL also declares a `POST` form of the trace search on this path, which Jaeger does not serve, and that form will be removed from the IDL. The call will always return the sequence of messages as a stream and will have no form that is built whole in memory: Jaeger does not serve `POST` on this path today, so no client depends on a single JSON document from it. The protocol for a stream over HTTP is the subject of RFC 0018, which is a draft, so the HTTP form will be a milestone of its own (M11) that waits for it. The gRPC call will not wait for it.
- `GetTrace` of `api_v3` will be deprecated once the UI and the MCP tools use `GetTraces`, so that two calls do not stay as alternatives for one job.
- The MCP tools that load one trace will report `truncated` in their result, so that an agent knows that it has a part of the trace.
- The UI will load a trace with `GetTraces` and will show that the trace is truncated at the level of the trace, not in the detail panel of one span.

### 3.7 Remote storage API

The remote storage server of Jaeger will send each chunk in a message of its own, whose encoded size will have no limit until milestone M8. The remote storage API will gain no rpc. The request of `GetTraces` will gain the field `max_spans_per_trace`, and the response will stay a stream of OTLP `TracesData`. That message has no field for `truncated`, so the server will report a truncated trace with the boolean attribute `jaeger.storage.trace.truncated=true` on the last span that it returns for the trace. Jaeger's client will set `Truncated` from the attribute and will remove the attribute from the span. A trace summary is a message of Jaeger, so it will gain the field `truncated` instead.

The remote storage server of Jaeger will pass the limit to its own reader, which may stop at it (3.3). The server will not count spans itself, so with a reader that does not stop it will send the whole trace, as a server that predates the field does. The query service will then cut the trace (3.4), at the cost of the spans that crossed the network.

A new rpc whose response carries `truncated` as a field was rejected. Its only caller would be Jaeger's client, and it would need new messages and a fallback for a server that does not have it, all to carry one boolean.

Jaeger does not control a third-party storage server, so the limits of such a server are its own. A server whose own limit is lower than the one in the request will report a cut with the attribute. A server that has such a limit and does not set the attribute returns a trace that Jaeger cannot tell from a complete one.

The remote storage server of Jaeger, which the `remote_storage` extension and the `remote-storage` binary run, will have its own settings `request_timeout`, `max_trace_ids_per_query`, `max_spans_per_page`, `max_traces_per_page`, and `max_time_range`, with the defaults of 3.1. It will apply the two page settings as 3.1 describes. It will apply `request_timeout` to every call of the remote storage API, and will return `DEADLINE_EXCEEDED` for a call that it stops at the deadline. It will reject a `GetTraces` request above `max_trace_ids_per_query`, and a search above `max_time_range`, with `INVALID_ARGUMENT`.

### 3.8 Binding decisions

1. The limit on the spans of a trace must apply to every request that loads traces, raw or adjusted, archiving included, and no request parameter must turn it off or raise it.
2. A truncated trace must be reported in `TraceChunk.Truncated` in Go, in `truncated` in `api_v3`, and in the attribute `jaeger.storage.trace.truncated` in the remote storage API (3.7). A summary that was computed from a truncated trace must be reported in the `truncated` field of the summary in all three. The attribute must not leave Jaeger's client of that API. The query service must also write the warning attribute on every truncated trace that its `GetTraces` returns, except on a raw trace whose last chunk has no spans (3.5). An endpoint must not write it.
3. The limit on a trace must be a number of spans, and neither the storage API nor the query service must limit the number of spans in a chunk. The timeout of a request must not be a field of a request.
4. The query service must enforce the limit on the spans of a trace for every backend (3.4), so the number of spans in a response and its `truncated` field must not depend on whether the reader stops at the limit. A reader that leaves out spans because of a limit must report it (3.3).
5. `GetTraces` must return one stream and must have no page token.
6. The server that receives a request must set its deadline. The query service must set none and must pass the context of the request to every storage call.
7. The query service must set `Truncated` itself. An interceptor must not receive the field or clear it.
8. `ArchiveTrace` must write what the reader returns, up to the limit. A request that fails partway, whatever the cause, must return an error and may leave a part of the trace in the archive. When `request_timeout` ends the request, the error must be the timeout error: `DEADLINE_EXCEEDED` over gRPC, status 504 over HTTP.

## 4. Milestones

Each milestone will be one or more PRs and will leave `main` working. A milestone will depend only on the milestones that it names, and the numbers do not give the order: M2 and M3 will not wait for M1, which will come just before the backend work that needs it (M5 and M6).

| Milestone | Content | Depends on |
| --- | --- | --- |
| M1 | M1 will change `GetTraces` of the storage API to take `GetTracesRequest` and to return `TraceChunk`, and will adapt every reader to the new signature. The query service will pass its limit to the reader and will honor `Truncated` of a chunk. No reader will stop at the limit yet, so no response will change. | M2 |
| M2 | M2 will add the type `TraceChunk` and the field `Truncated` of a trace summary in Go. It will make the query service's `GetTraces` return chunks, will enforce the limit on what `GetTraces` of the storage API returns today (3.4), will apply it to raw traces, to the traces that are loaded for trace summaries and to a trace that is archived, which will then be archived up to the limit, will write the warning attribute on a truncated trace, raw or adjusted (3.5), and will report `truncated` on a trace summary in `api_v3`. The milestone will deliver entry 6.5.12 of RFC 0027, so that a client can page through a trace that it truncates while `jaeger.query.pagination` is enabled. The PR will add the readers that load spans above the limit (3.4), the summaries of Elasticsearch/OpenSearch (3.5), a raw trace that `GetTrace` returns without the warning (3.5), and the response of `ArchiveTrace` (section 2, R6) to the inventory of RFC 0026, and will close entry 7.1.8 and the part of entry 7.1.4 that concerns `raw_traces`. The existing API calls will keep their responses for an adjusted trace, with the exception that 3.5 states. The milestone will be breaking for a deployment, as 3.1 describes. | — |
| M3 | M3 will add `GetTraces` in `api_v3` over gRPC, with `max_trace_ids_per_query` and with `max_spans_per_trace` in the request. The MCP tools will call `GetTraces` and will report `truncated`. The PR will add the missing limit on the size of a message (3.6) to the inventory of RFC 0026. | M2 |
| M4 | M4 will make the UI load traces with `GetTraces` and show a truncated trace as such. The UI is a browser client, so it will reach `GetTraces` only through the HTTP form (M11), and M4 will therefore wait for RFC 0018 too. Until M4 it will keep `GetTrace`, so `main` will work at every step. | M3 and M11 |
| M5 | M5 will make a reader stop loading each trace at `MaxSpansPerTrace`, for a request with several trace IDs too, one PR for each backend: ClickHouse first, then Elasticsearch/OpenSearch. Each PR will remove its reader from the inventory of RFC 0026. | M1 |
| M6 | M6 will make Jaeger's client send `max_spans_per_trace` and the remote storage server of Jaeger pass it to its reader, report a truncated trace with the attribute of 3.7, and pass on `truncated` of a trace summary | M1 and M2 |
| M7 | M7 will deprecate `GetTrace` of `api_v3` behind a feature gate | M4 |
| M8 | M8 will design and add the limits in bytes, in the query extension and in the remote storage server of Jaeger: a limit on the encoded size of a message (`max_message_size`), and the cutting of the attributes of a span that is too large for one message. It will fix [#10543](https://github.com/jaegertracing/jaeger/issues/10543), and will address entry 7.3.6 of RFC 0026 and the entry that M3 adds. | M3 and M6 |
| ✅ M9 | Implemented in [#10705](https://github.com/jaegertracing/jaeger/pull/10705): M9 will add `request_timeout`, set by the HTTP and gRPC servers of the query extension, with a default, and will set the status of a request that is stopped at its deadline (3.5). The milestone will be breaking for a deployment whose slowest query runs longer than the default. | — |
| M10 | M10 will add `max_spans_per_page` and `max_traces_per_page` to the query extension and to the remote storage server of Jaeger (3.1, 3.7), one PR for each server. The settings will replace the constants `tracestore.MaxPageSize` and `tracestore.MaxSearchDepth`. M10 will close entries 7.1.2 and 7.3.3 of RFC 0026. | — |
| M11 | M11 will add the HTTP form of `GetTraces`, which will always stream. The JSON form of `trace_id` in a chunk will be a hex string, as in OTLP, and not the base64 string that Protocol Buffers use for bytes | M3 and RFC 0018 |
| M12 | M12 will add `request_timeout` and `max_trace_ids_per_query` to the remote storage server of Jaeger (3.7). That server and the query server will share the code of the timeout. The milestone will be breaking on upgrade: a storage request that runs longer than 60 seconds, or a `GetTraces` request with more than 10,000 trace IDs, will fail until the operator raises the limit. M12 will close entry 7.3.7 of RFC 0026, and the part of entry 7.3.2 that concerns the number of trace IDs. | — |
| M13 | M13 will design and add a limit on the number of requests in progress, in the query extension and in the remote storage server of Jaeger, as R13 of RFC 0026 requires. It will address entries 7.1.15 and 7.3.11 of RFC 0026. | — |
| M14 | M14 will add `max_time_range` to the query extension and to the remote storage server of Jaeger (3.5, 3.7). The milestone will be breaking on upgrade: a search over more than 31 days will fail until the operator raises the limit. M14 will close the parts of entries 7.1.5 and 7.3.2 of RFC 0026 that concern the time range. | — |

## 5. Out of scope

**`FindTraces`.** The call is disabled by default and is being removed from the query APIs.

**Where the adjusters run.** Three adjusters need a whole trace: clock skew, duplicate spans, and span IDs shared by a client and a server span. They are the reason that an adjusted trace is collected in the query service. Moving them to the consumers of a trace would remove that step, at the price of a second implementation in the UI and of a behavior change for `api_v3` clients. The limits in section 3 will bound the collected trace, so the design does not depend on that move.

**The size of a filter.** The number of attributes in a search and the length of a list inside a filter stay without a limit of their own (RFC 0026, entries 7.1.5 and 7.3.2).

