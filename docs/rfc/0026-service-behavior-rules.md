# RFC 0026: Behavioral Rules for Jaeger Services

- **Status:** Partially Implemented, M1 done
- **Author:** Yuri Shkuro
- **Created:** 2026-12-21
- **Last Updated:** 2026-12-29
- **Related:** [RFC 0014 (Search Result Pagination)](./0014-search-result-pagination.md), [RFC 0018 (Streaming Responses in the API v3 HTTP Gateway)](./0018-streaming-http-api.md), [RFC 0024 (Multi-Tenancy)](./0024-multi-tenancy.md)

---

## Abstract

Jaeger's services have evolved over the years without written guidelines for how a service behaves at its limits: how much memory and time one request may take, how a client learns that a result is incomplete, and which failures a client may retry. This RFC proposes rules for that behavior. Each rule names the published source that it comes from or is derived from: Google's API Improvement Proposals, item API4 of the OWASP API Security Top 10, the Amazon Builders' Library, or the OTLP specification. The rules are about what a service does, not about the names and the shape of its API. They are the standard that a new or changed API is reviewed against. The RFC does not claim that the existing services satisfy them.

---

## 1. Motivation

This RFC has three goals for a Jaeger service. The first is that the service stays within known limits of memory, processing time and response size, whatever the request. The second is that it tells a client when a result was cut short, when a failed request can be retried, and when the client caused the error. The third is that it does not let a client of one tenant reach the data of another.

Two RFCs each cover a part of these goals for one API. [RFC 0014](./0014-search-result-pagination.md) clamps an oversized `page_size` to a documented maximum, and names [AIP-158](https://google.aip.dev/158) as the source of that treatment. [RFC 0018](./0018-streaming-http-api.md) proposes a streaming response for the HTTP gateway of API v3, which a client opts into; the default response is still built whole in memory. Other parts are open. For example, the `GetServices`, `GetOperations` and `GetDependencies` methods of API v3 each return one message, with no pages and no limit that the API or the query service sets.

Without a common set of rules, the review of each new API argues again about its limits and its errors, and a reviewer has no standard to hold a change against.

---

## 2. Sources

No single document covers the three goals of section 1. The rules therefore come from four:

- Google's [API Improvement Proposals](https://google.aip.dev/general) (AIPs), for pagination, errors, retries and partial results.
- [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/), the item "Unrestricted Resource Consumption" of the OWASP API Security Top 10 of 2023, for the limits on one request and on a client.
- The article [Timeouts, retries, and backoff with jitter](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/) of the Amazon Builders' Library, called "the AWS article" below, for timeouts and for the retries that a service makes itself. R14 also cites the article "Fairness in multi-tenant systems" of the same library, under the same terms.
- The [OTLP specification](https://opentelemetry.io/docs/specs/otlp/), for a write request that is stored in part and for duplicate data after a retry.

Each rule is stated in this RFC's own words and links to the page that it comes from. The text of the AIPs is licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/), and this RFC quotes it where the exact wording matters. The OWASP text is licensed under CC BY-SA 4.0, whose share-alike condition this Apache-2.0 repository does not take on, and the AWS article reserves all rights. For these two sources the RFC therefore names the item of the source and does not reproduce its sentences.

Where a rule goes further than its source, the "Source" line under that rule says so.

---

## 3. Rules

A "service" in this RFC is a component of a Jaeger binary that serves a network API. Examples are the query service, the MCP server, remote sampling, and remote storage, which serves both queries and requests that write spans. A "client" is whatever calls a service. The receivers that Jaeger takes from the OpenTelemetry Collector are not covered.

A rule states the behavior that a service is held to. It does not ask Jaeger to adopt the message types of Google's APIs.

Every limit that these rules require is a setting of the service. A value in the code is only the default of that setting, and an operator may raise or lower it. A limit is always in effect: no value of a setting turns it off, and an operator who wants no limit in practice sets a very large number. The rules say what the service does under the values that the operator set. They do not limit how large an operator sets a value.

### 3.1 Limits on one request

- **R1 (response size).** A method that returns a collection, which includes the spans of one trace, must return it in pages, as a stream that the client paces¹, or with a documented maximum number of items.
  - *Source: [AIP-158](https://google.aip.dev/158): "RPCs returning collections of data must provide pagination at the outset". The maximum follows the enforced upper bound of [AIP-144](https://google.aip.dev/144); documenting it is this RFC's own. The stream is this RFC's own.*
- **R2 (query).** The service must enforce a documented maximum on every size that a client controls in a query, such as the number of trace IDs or the width of the time range, and must reject (R8) a query above it. A page size above its maximum is reduced to the maximum instead².
  - *Source: [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) asks for an enforced maximum on every incoming parameter and payload. [AIP-158](https://google.aip.dev/158) reduces the page size, and requires a next page token whenever the end of the collection is not reached. The reason for treating the two cases differently, in footnote ², is this RFC's own.*
- **R3 (ingestion).** The service must enforce a documented maximum on every size inside a span, such as the length of an attribute value. It must drop or truncate what is above the maximum, store the rest of the request, and report what it did not store.
  - *Source: The same item of [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) as R2, and the [partial success](https://opentelemetry.io/docs/specs/otlp/#partial-success) of OTLP.*
- **R4 (memory).** The service must keep the memory that it holds for one request under a configured maximum, whatever amount of data the request matches. A memory limit on the process does not satisfy this rule.
  - *Source: Derived from the limit on allocable memory in [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/).*
- **R5 (time).** The service must stop the work on a request when its configured time limit passes or the client cancels, and must pass the earlier of that limit and the client's deadline to every remote call. The service may also stop a stream when the client reads nothing for a configured time. A request or a stream that the service stops at the time limit must return `DEADLINE_EXCEEDED` (R8).
  - *Source: [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) lists execution timeouts. The [AWS article](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/) describes a timeout on every remote call as a best practice. [RFC 0018](./0018-streaming-http-api.md), section 6.4, defines the error at the end of an HTTP stream.*

- ¹ A stream needs no limit on its total size, for the same reason that a database can return a result of any size through a cursor: the client paces it (R1), the service holds a buffer of a bounded size (R4), and the time limit stops it (R5).
- ² A page size is reduced and any other size is rejected because of what the client has to do to receive the whole result. Where a method returns a collection in pages (R1), a page that does not reach the end of the collection carries a next page token, so a client that follows the token receives the whole result, whatever the page size. No other size has such a token. If the service reduced the width of the time range, it would answer a different query from the one that the client sent. A statement in the response (R6) would reach only a client that looks for it, and a rejection reaches every client.

### 3.2 Results

- **R6 (truncation).** When the service cuts a result short at a limit that is not a field of the request, such as the `max_spans_per_trace` of the operator, the response must say so. A limit that is a field of the request, such as `search_depth`, needs no such statement.
  - *Source: [AIP-158](https://google.aip.dev/158) requires a next page token whenever the end of the collection is not reached. This rule applies the same idea to the limits that the service sets outside pagination.*
- **R7 (partial results).** When a part of the data that a request asks for could not be loaded, the response must say which part is missing. When none could be loaded, the request must fail. A search that matches no data returns an empty result and not an error.
  - *Source: [AIP-217](https://google.aip.dev/217). The empty result is this RFC's own.*

### 3.3 Errors and retries

- **R8 (error codes).** The service must return a canonical gRPC status code with every failure, or the matching HTTP status. The code must tell a request that the client has to change (`INVALID_ARGUMENT`, `NOT_FOUND`, `UNIMPLEMENTED`) from a time limit that passed (`DEADLINE_EXCEEDED`), from a rate limit that the client exceeded (`RESOURCE_EXHAUSTED`) and from an outage or an overload that may pass (`UNAVAILABLE`). A service that reports failures inside a successful response of its protocol, as the MCP server does, must separate the same cases there.
  - *Source: [AIP-193](https://google.aip.dev/193). [AIP-194](https://google.aip.dev/194) has clients retry a request that failed with `UNAVAILABLE`, and not one that failed with `INVALID_ARGUMENT`.*
- **R9 (idempotency).** A client can safely repeat a request that changes state. A repeated request may store a span twice, and a query may return it twice. A query should remove such duplicates when that is feasible.
  - *Source: The [AWS article](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/) describes idempotent APIs as a best practice. The [OTLP specification](https://opentelemetry.io/docs/specs/otlp/), section "Duplicate Data", accepts duplicates after a retry as the right trade-off for telemetry.*
- **R10 (retries).** The service must not retry a call to a storage backend or to another service more than a documented number of times, and must wait between the attempts with capped exponential backoff and jitter. It must not retry an invalid request, and must not add retries to those of its client library.
  - *Source: The [AWS article](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/), sections "Retries and backoff" and "Jitter".*

### 3.4 Page tokens and tenants

- **R11 (page tokens).** A page token must be opaque to the client. The service must reject (R8) a token that a different query produced, and must take the tenant and the identity of the client from the request and never from the token.
  - *Source: [AIP-158](https://google.aip.dev/158) requires an opaque token and rejects a token when an argument other than the page size differs. Taking the tenant from the request is this RFC's own.*
- **R12 (tenants).** The service must authenticate the client and check the tenant, when each is configured, before it validates the rest of the request. It must answer a request for a trace of another tenant exactly as it answers a request for a trace that does not exist.
  - *Source: Adapted from [AIP-211](https://google.aip.dev/211), which states the rule for authorization and returns `PERMISSION_DENIED`. Answering as for a missing trace, so that a client cannot learn that the trace exists, is this RFC's own. Tenancy is [RFC 0024](./0024-multi-tenancy.md).*

Jaeger has no authentication of its own: an operator may configure an authenticator extension of the OpenTelemetry Collector, such as `basicauth`. Jaeger leaves authorization to the deployment, which is the proxy or the platform that an operator runs in front of Jaeger ([security review](../security/security-review-2026.md)). R12 therefore covers a configured authenticator and tenancy only.

### 3.5 Limits across requests

- **R13 (overload).** The service must set a documented limit on the number of requests in progress and on the length of every queue, and must refuse a request above the limit with `UNAVAILABLE` or HTTP 503 (R8).
  - *Source: [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) asks for a limit on how often one client can call the API. This RFC derives the limit on requests in progress from that item, because a service can enforce such a limit without knowing its clients.*
- **R14 (rate limits).** The service must be able to limit the rate of requests from one client, and must refuse a request above that limit with `RESOURCE_EXHAUSTED` or HTTP 429 (R8).
  - *Source: [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) asks for a limit on how often one client can call the API in a period of time. The article [Fairness in multi-tenant systems](https://aws.amazon.com/builders-library/fairness-in-multi-tenant-systems/) of the Amazon Builders' Library describes quotas per tenant.*

### 3.6 What the rules do not cover

- A program that is only a client, such as the command-line tool `es-rollover`. R5 and R10 cover the calls that a service makes to a storage backend or to another service, because those calls are part of how the service answers a request.
- Naming, field casing, comments, file layout, the shape of a URI and "resource-oriented design", the design of the AIPs in which every method acts on a named resource. The maintainers of Jaeger made their own choices there, and section 5 shows what it would cost to change them.
- The limits that OWASP API4 places on the process, such as file descriptors. The deployment sets them.
- How a service performs under load. R13 requires a limit and states what the service does at the limit. It sets no target for throughput or latency.

---

## 4. How the rules are applied

A change that adds a method to a service is reviewed against the rules. The rules on the retries that a service makes (R10) and on limits across requests (R13 and R14) apply to a change that adds a service, or that changes how a service retries a call or admits a request. Every other rule of sections 3.1 to 3.5 applies to the method. The description of the change must name the rules that apply and say how the change satisfies each.

A change to an existing method is held to the rules for the behavior that it changes, and not for the rest of the method. The rules make no claim about the code that exists: a method that predates this RFC may not satisfy a rule. Section 7 lists the deviations that are known, and milestone M2 completes the list.

A limit of this RFC takes precedence over a rule of another RFC that says what a method returns. Such a rule describes the result before a limit is applied. For example, [RFC 0027](./0027-time-range-semantics.md) requires a search to return every span of a matched trace, and a response that cuts a trace at `max_spans_per_trace` and says so (R6) follows both RFCs.

A rule can turn out not to hold for Jaeger, or not to hold for one API. A maintainer decides that in the review of the change that departs from the rule, and the author of the change must record the departure in the inventory of section 7, with its reason. A departure that is decided after this RFC is Implemented is recorded in the ADR that this RFC graduates into (M3). A departure that is not recorded is a defect.

---

## 5. Alternatives

| Criterion | The rules of this RFC | Adopt the AIPs and run `api-linter` | Use the AIPs alone, checked by reading |
|---|---|---|---|
| States a limit on the memory and the time of one request | 🟢 | ❌¹ | ❌¹ |
| Checks what the service does | 🟢 | ❌² | 🟢 |
| Leaves Jaeger's existing APIs as they are | 🟢 | ❌³ | 🟢 |
| A tool can enforce it | ❌ | 🟢 | ❌ |
| Costs little to maintain | 🟨⁴ | 🟢 | 🟢 |

🟢 good, 🟨 partial, ❌ poor.

- ¹ The AIPs bound a page and a repeated field. None of the AIPs that this RFC cites sets a limit on memory or on execution time.
- ² Google's [`api-linter`](https://github.com/googleapis/api-linter) reads the `.proto` files. It cannot see whether a handler builds a whole response in memory.
- ³ `api-linter` 2.4.1 reports 527 findings on the `.proto` files of API v2, API v3 and the storage API. The count leaves out `api_v2/model.proto`, which defines the data model and no service. Of the findings, 337 are about `field_behavior` annotations, comments and file layout, and most of the rest follow from the fact that Jaeger's APIs are not resource-oriented.
- ⁴ Jaeger owns the wording of the rules and has to notice when a source changes.

This RFC recommends its own rules. The first row decides against both options that use the AIPs: the first goal of section 1 is a limit on memory and time, and the AIPs state none. The second and third rows decide further against `api-linter`, which does not check what a service does and reports findings on the APIs that exist. The rules give up enforcement by a tool. This RFC accepts that cost because none of the three options comes with a tool that checks the memory, the time or the behavior of a service, and a review by reading is how each of them would be applied to the code of a service anyway. The cost of maintenance matters less, because the set is small and each rule links the page that it comes from, so a check of the rules against their sources is a short task.

---

## 6. Implementation Plan

- ✅ **M1 — Review guidance.** M1 adds a reference to the rules to [`REVIEW.md`](../../REVIEW.md), so that a reviewer holds a change to a service against them. It adds to [`AGENTS.md`](../../AGENTS.md) the request that the author reads the rules before writing such a change and that its description names the rules that apply, as `AGENTS.md` already asks for operational risk. Delivered in [#10623](https://github.com/jaegertracing/jaeger/pull/10623).
- **M2 — Inventory of deviations.** M2 checks each service against the rules and adds what it finds to section 7, in one pull request per service. A finding enters the inventory after a maintainer has checked it. The reviews are collected in [#10640](https://github.com/jaegertracing/jaeger/issues/10640).
- **M3 — ADR.** When the wording of the rules has settled, this RFC graduates into an ADR that states the rules and carries the inventory (see [From proposal to record](../adr/000-writing-rfcs-and-adrs.md#from-proposal-to-record)).

---

## 7. Inventory of deviations

The inventory lists each place where a service is known not to satisfy a rule, and each departure from a rule that a maintainer accepted. Each entry names the method or the service, the rule, what the service does, and the commit of `jaeger` at which that was observed. An entry for an accepted departure also gives its reason. Each entry has a number, such as 7.1.1, by which an issue or a pull request cites it. An entry is removed when the service satisfies the rule, and its number is not used again, so the numbers have gaps.

The inventory is incomplete until M2 is delivered. Apart from section 7.2, a service that the inventory does not name has not been checked.

### 7.1 Query service

- **7.1.1 `GetServices`, `GetOperations` and `GetDependencies` of API v3 (R1).** Each method returns its whole result in one message, with no pages, no stream and no documented maximum (`proto/api_v3/query_service.proto` in `jaeger-idl`). Observed at `60a75445d`.
- **7.1.2 The limits of a search are constants (section 3).** The largest search depth that the query service accepts and the largest page of a paginated search are the constants `MaxSearchDepth` and `MaxPageSize`, and an operator cannot change either (`internal/storage/v2/api/tracestore/reader.go`). Observed at `a0f9f024f`.
- **7.1.3 `max_spans_per_trace` can be turned off (section 3).** The default is 100,000, and the value 0 fails the validation of the configuration. An operator who disables the feature gate `jaeger.query.requireMaxSpansPerTrace` can set 0, which means no limit. An operator who disables the feature gate `jaeger.query.rejectLegacyMaxTraceSize` can do the same with the older key `max_trace_size` (`cmd/jaeger/internal/extension/jaegerquery/internal/config.go`). Observed at `50d1f0166`.
- **7.1.4 The spans of a trace (R1).** `GetTrace` has no pages for the spans of one trace. `max_spans_per_trace` limits the spans of a trace. Unless the request sets `raw_traces`, the query service sends each trace as one message, and the HTTP gateway always writes all traces of a response into one body (`cmd/jaeger/internal/extension/jaegerquery/querysvc/service.go`, `internal/apiv3/http_gateway.go` in the same extension). Observed with `max_spans_per_trace` applied to every load of a trace by ID.
- **7.1.5 Sizes in a search (R2).** The query service sets no maximum on the width of the time range, on the number of attributes, or on the length of a list inside a filter (`cmd/jaeger/internal/extension/jaegerquery/querysvc/conversion.go`, `internal/storage/v2/api/tracestore/filter_validate.go`). Observed at `5e7773b2a`. `request_timeout` ends such a search at its deadline, except in the cases that 7.1.9 lists. Milestone M14 of RFC 0025 adds the maximum on the width of the time range.
- **7.1.6 Joining a trace (R4).** Unless the request sets `raw_traces`, the query service holds the spans of a trace in memory to join them. `max_spans_per_trace` bounds the joined trace, but it bounds no chunk of the storage reader: the memory and Cassandra readers yield a whole trace as one chunk (`cmd/jaeger/internal/extension/jaegerquery/querysvc/service.go`). Observed at `50d1f0166`.
- **7.1.7 Responses of the HTTP gateway (R4).** The HTTP gateway collects the whole result of `GetTrace`, `FindTraceSummaries`, and `FindSpans` in memory before it writes the response (`cmd/jaeger/internal/extension/jaegerquery/internal/apiv3/http_gateway.go`). Observed at `5e7773b2a`.
- **7.1.9 Work outside the time limit (R5).** `request_timeout` limits the requests to the gRPC and HTTP query APIs only. A call of an MCP tool, a request to the AI chat endpoint, and the lookup of the search capabilities for the UI page have no time limit (`internal/server.go` and `internal/jaegerai/endpoint_chat.go` in `cmd/jaeger/internal/extension/jaegerquery`). In a request that has the limit, two kinds of work continue after it passes. A handler that is sending a response waits for a client that does not read it. The Cassandra and Badger storages ignore the context of the request when they list services or operations, read spans, read dependencies, or write the spans of a trace that is being archived, so that work runs to its end. A Cassandra search by duration or by tags also starts its remaining queries, one for each hour of the time range or for each tag (`internal/storage/v1/cassandra`, `internal/storage/v2/cassandra/tracestore/writer.go`, `internal/storage/v1/badger/spanstore`). When the limit passes while a trace is being archived in ClickHouse over HTTP, the driver closes the connection and sends the server no request to cancel the `INSERT` (`conn_http_batch.go` in `clickhouse-go`). Observed with `request_timeout` in place.
- **7.1.11 Empty search over HTTP (R7).** `FindTraces`, which is disabled by default, returns status 404 over HTTP when no trace matches (`cmd/jaeger/internal/extension/jaegerquery/internal/apiv3/http_gateway.go`). Observed at `50d1f0166`.
- **7.1.12 Failures over HTTP (R8).** The HTTP gateway returns status 500 for an error of the storage reader that does not refuse the query, deny access, or report a missing trace, unless the deadline of the request has passed. An unavailable backend and a timeout of the storage client itself therefore look like any other server error (`cmd/jaeger/internal/extension/jaegerquery/internal/apiv3/http_gateway.go`). Observed with `request_timeout` in place.
- **7.1.13 Unavailable backend over gRPC (R8).** The query service does not map an outage of a storage backend to `UNAVAILABLE`. After the deadline of the request has passed, such an error reaches the client as `DEADLINE_EXCEEDED` (`cmd/jaeger/internal/extension/jaegerquery/internal/request_timeout.go`). Before that, it reaches the client as `UNKNOWN` unless it already carries a gRPC status or a context error, and `GetCapabilities` returns `INTERNAL` for every error other than an unsupported call (`internal/apiv3/grpc_handler.go` and `internal/apiv3/capabilities.go` in the same extension). Observed with `request_timeout` in place.
- **7.1.14 Tenant of a trace (R12).** The Elasticsearch/OpenSearch, Cassandra, ClickHouse, and Badger readers do not use the tenant of the request. With tenancy enabled, a client of one tenant can therefore receive a trace that another tenant wrote to the same backend (`internal/storage/v2/`). Observed at `5e7773b2a`.
- **7.1.15 Requests in progress (R13).** The query service sets no limit on the number of requests in progress. The gRPC setting `max_concurrent_streams` is unset by default and counts the streams of one connection only (`cmd/jaeger/internal/extension/jaegerquery/internal/server.go`). Observed at `5e7773b2a`. Milestone M13 of RFC 0025 addresses this entry.
- **7.1.16 Spans lost while a trace is archived (R3).** `ArchiveTrace` returns every error of the storage, but the request succeeds when a storage loses a span without an error, as in 7.1.17, 7.3.5 and 7.3.12 (`cmd/jaeger/internal/extension/jaegerquery/querysvc/service.go`). Observed at `42291d5b1`.
- **7.1.17 Incomplete results of Elasticsearch/OpenSearch (R7).** The search client ignores the fields `_shards.failed` and `timed_out` of a search response. When some shards fail or the search times out in the backend, and the backend returns the hits that it has, the query service returns them as a complete result (`internal/storage/elasticsearch/esclient/search.go`). Observed at `42291d5b1`.
- **7.1.18 Limits that count spans (R4).** `max_spans_per_trace` and `MaxPageSize` limit the number of spans in a trace and in a page of `FindSpans`, but not their size in bytes, and the query service sets no limit on the size of one span. The memory that large spans take therefore has no maximum (`cmd/jaeger/internal/extension/jaegerquery/querysvc/service.go` and `conversion.go` in the same directory). Observed at `42291d5b1`.
- **7.1.19 Spans that a reader loads above the limit (R4).** The query service applies `max_spans_per_trace` to the spans that a storage reader returns, and no reader receives the limit. The memory, Cassandra and Badger readers load a whole trace before they return its first span. The ClickHouse reader keeps one span in memory at a time, but its driver receives every row of the query, also after the query service stops reading. In a request with one trace ID, the Elasticsearch/OpenSearch reader stops soon after the limit. In a request with several trace IDs, it loads every span of each trace. The client of the remote storage API behaves in the same way, and the remote server loads as many spans as its own storage reader does (`internal/storage/v2/`, `cmd/jaeger/internal/extension/jaegerquery/querysvc/load_traces.go`). Observed with `max_spans_per_trace` applied to every load of a trace by ID. Milestone M5 of RFC 0025 addresses the ClickHouse and Elasticsearch/OpenSearch readers, and M6 addresses the remote storage API.
- **7.1.20 Summaries of Elasticsearch/OpenSearch (R6).** The reader computes the summary of a trace over the spans inside a window around the time range of the search. It cannot know whether the trace has spans outside that window, so it does not set `truncated` on the summary. When the backend does not allow scripts, the query service computes the summary over the same window, and sets the field only when the spans in it exceed `max_spans_per_trace` (`internal/storage/v2/elasticsearch/tracestore/core/summary.go`). Observed with `max_spans_per_trace` applied to every load of a trace by ID.
- **7.1.21 A trace that is archived up to the limit (R6).** `ArchiveTrace` writes at most `max_spans_per_trace` spans of a trace to the archive. Its response does not say that the trace was cut, over gRPC or HTTP, and the archived trace has no mark of it either (`cmd/jaeger/internal/extension/jaegerquery/querysvc/service.go`, `internal/http_handler.go` in the same extension). Observed with `max_spans_per_trace` applied to every load of a trace by ID.
- **7.1.22 A raw trace without the warning (R6).** With `raw_traces`, `GetTrace` reports a truncated trace only by a warning on the first span of its last chunk. When a query interceptor removed every span of that chunk, the response has no warning (`cmd/jaeger/internal/extension/jaegerquery/querysvc/service.go`). Observed with `max_spans_per_trace` applied to every load of a trace by ID.
- **7.1.23 Messages of `GetTraces` (R4).** The query service holds each message of the `GetTraces` stream of API v3 in memory until it is sent, and the size of a message has no maximum. The memory for one request therefore has no maximum either. Unless the request sets `raw_traces`, a message holds a whole trace. A gRPC client fails on a message above its own receive limit, and then does not receive the traces that follow in the stream (`cmd/jaeger/internal/extension/jaegerquery/internal/apiv3/get_traces.go`). Observed with `GetTraces` served over gRPC. Milestone M8 of RFC 0025 addresses this entry.

### 7.2 Every service

- **7.2.1 Rate limit per client (R14).** No service can limit the rate of requests from one client: the `jaeger` binary registers no component that limits a rate (`cmd/jaeger/internal/components.go`). Observed at `60a75445d`.

### 7.3 Remote storage

This section covers the remote storage API, Jaeger's client of it, and the server of it, which the `remote_storage` extension and the `remote-storage` binary run.

- **7.3.1 `GetServices`, `GetOperations`, and `GetDependencies` (R1).** Each method returns its whole result in one message, with no pages, no stream, and no documented maximum (`internal/storage/v2/grpc/handler.go`). Observed at `5e7773b2a`.
- **7.3.2 Sizes in a query (R2).** The server sets no maximum on the number of trace IDs of `GetTraces`, on the width of the time range, on the number of attributes, or on the length of a list inside a filter (`internal/storage/v2/grpc/handler.go`). Observed at `5e7773b2a`. Milestones M12 and M14 of RFC 0025 add the maximums on the trace IDs and on the width of the time range.
- **7.3.3 Page size (R2).** The server passes `page_size` to the storage reader as the client sent it. The reduction to `MaxPageSize` happens in the query service and in only some readers, and the memory reader returns a page of any size that the client asks for (`internal/storage/v2/grpc/handler.go`, `internal/storage/v2/memory/`). Observed at `5e7773b2a`.
- **7.3.4 Sizes inside a span (R3).** `Export` enforces no maximum on any size inside a span (`internal/storage/v2/grpc/handler.go`, `internal/jptrace/sanitizer/`). Observed at `5e7773b2a`.
- **7.3.5 Partial success (R3).** `Export` never reports a partial success. When the writer returns an error for some spans, the request fails, and the error lists those spans at most as a sample in its text. The Elasticsearch/OpenSearch writer also lets the request succeed in two cases: in asynchronous mode, the default, where the bulk write happens after `Export` has returned; and in synchronous mode with `poison_pill_handling: drop`, when the backend rejects a span with an error that a retry would not fix (`internal/storage/v2/grpc/handler.go`, `internal/storage/elasticsearch/config/config.go`, `internal/storage/elasticsearch/esclient/bulk.go`, `internal/storage/elasticsearch/esclient/sync_bulk.go`). Observed at `42291d5b1`.
- **7.3.6 Size of a chunk (R4).** The server sends each chunk of the storage reader as one message, and neither the server nor the reader interface sets a maximum on a chunk. The memory and Cassandra readers yield a whole trace as one chunk (`internal/storage/v2/grpc/handler.go`, `internal/storage/v2/api/tracestore/reader.go`). Observed at `5e7773b2a`.
- **7.3.7 No time limit (R5).** The server sets no time limit on a request (`cmd/remote-storage/app/server.go`). Observed at `5e7773b2a`.
- **7.3.9 Unavailable backend (R8).** The server does not map an outage of a storage backend to `UNAVAILABLE`. Such an error reaches the client as `UNKNOWN` unless it already carries a gRPC status or a context error (`internal/storage/v2/grpc/handler.go`). `GetCapabilities` returns `INTERNAL` for every error other than an unsupported call. Observed at `5e7773b2a`.
- **7.3.10 Tenant of a trace (R12).** With tenancy enabled, the server checks the tenant of a request, but the backends of 7.1.14 do not use it, so a client of one tenant can receive a trace that another tenant wrote (`internal/storage/v2/`). Observed at `5e7773b2a`.
- **7.3.11 Requests in progress (R13).** The server sets no limit on the number of requests in progress. `max_concurrent_streams` is unset by default and counts the streams of one connection only (`cmd/remote-storage/app/server.go`). Observed at `5e7773b2a`. Milestone M13 of RFC 0025 addresses this entry.
- **7.3.12 Partial success at the client (R3).** Jaeger's client of the remote storage API ignores `partial_success` in the response to `Export`, so a write from which the server rejected spans looks complete (`internal/storage/v2/grpc/tracewriter.go`). Observed at `42291d5b1`.
- **7.3.13 Incomplete results of Elasticsearch/OpenSearch (R7).** With this backend, the server returns the incomplete results of 7.1.17 as complete (`internal/storage/v2/grpc/handler.go`). Observed at `42291d5b1`.

---

## 8. Limitations

- **The rules are compared with two services only.** Those are the query service with its API v3, and the remote storage server; sections 7.1 and 7.3 hold what the comparisons produced. Applying the rules to the other services may show that a rule is too strict, or cannot be decided for some method, and the rule then changes.
- **No tool enforces the rules.** They depend on review, because none of the options of section 5 comes with a tool that reads the memory, the time or the failures of a service from its code.
- **The sources change.** The RFC links to the AIPs and to the AWS article as living pages and does not pin a version of them, so a rule can come to differ from the page that it links. Footnote ⁴ of section 5 names the work that this leaves to Jaeger.
- **R13 rests on a derivation.** Its source states a rate limit per client, and the limit on requests in progress is this RFC's reading of it. The article [Using load shedding to avoid overload](https://aws.amazon.com/builders-library/using-load-shedding-to-avoid-overload/) of the Amazon Builders' Library covers the subject directly, and this RFC does not compare R13 with it.
- **R14 does not say what identifies a client.** The tenant and the identity that a configured authenticator provides are the two that a service has.
