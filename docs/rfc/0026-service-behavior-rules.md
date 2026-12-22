# RFC 0026: Behavioral Rules for Jaeger Services

- **Status:** Draft
- **Author:** Yuri Shkuro
- **Created:** 2026-12-21
- **Last Updated:** 2026-12-22
- **Related:** [RFC 0014 (Search Result Pagination)](./0014-search-result-pagination.md), [RFC 0018 (Streaming Responses in the API v3 HTTP Gateway)](./0018-streaming-http-api.md), [RFC 0024 (Multi-Tenancy)](./0024-multi-tenancy.md)

---

## Abstract

Jaeger's services have evolved over the years without written guidelines for how a service behaves at its limits: how much memory and time one request may take, how a client learns that a result is incomplete, and which failures a client may retry. This RFC proposes rules for that behavior. Each rule names the published source that it comes from or is derived from: Google's API Improvement Proposals, item API4 of the OWASP API Security Top 10, or the Amazon Builders' Library. The rules are about what a service does, not about the names and the shape of its API. They are the standard that a new or changed API is reviewed against. The RFC does not claim that the existing services satisfy them.

---

## 1. Motivation

This RFC has three goals for a Jaeger service. The first is that the service stays within known limits of memory, processing time and response size, whatever the request. The second is that it tells a client when a result was cut short, when a failed request can be retried, and when the client caused the error. The third is that it does not let a client of one tenant reach the data of another.

Two RFCs each cover a part of these goals for one API. [RFC 0014](./0014-search-result-pagination.md) clamps an oversized `page_size` to a documented maximum, and names [AIP-158](https://google.aip.dev/158) as the source of that treatment. [RFC 0018](./0018-streaming-http-api.md) proposes a streaming response for the HTTP gateway of API v3, which a client opts into; the default response is still built whole in memory. Other parts are open. For example, the `GetServices`, `GetOperations` and `GetDependencies` methods of API v3 each return one message, with no pages and no limit that the API or the query service sets.

Without a common set of rules, the review of each new API argues again about its limits and its errors, and a reviewer has no standard to hold a change against.

---

## 2. Sources

No single document covers the three goals of section 1. The rules therefore come from three:

- Google's [API Improvement Proposals](https://google.aip.dev/general) (AIPs), for pagination, errors, retries and partial results.
- [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/), the item "Unrestricted Resource Consumption" of the OWASP API Security Top 10 of 2023, for the limits on one request and on a client.
- The article [Timeouts, retries, and backoff with jitter](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/) of the Amazon Builders' Library, called "the AWS article" below, for timeouts and for the retries that a service makes itself.

Each rule is stated in this RFC's own words and links to the page that it comes from. The text of the AIPs is licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/), and this RFC quotes it where the exact wording matters. The OWASP text is licensed under CC BY-SA 4.0, whose share-alike condition this Apache-2.0 repository does not take on, and the AWS article reserves all rights. For these two sources the RFC therefore names the item of the source and does not reproduce its sentences.

Where a rule goes further than its source, the "Source" line under that rule says so.

---

## 3. Rules

A "service" in this RFC is a component of a Jaeger binary that serves a network API. Examples are the query service, the MCP server, remote sampling, and remote storage, which serves both queries and requests that write spans. A "client" is whatever calls a service. The receivers that Jaeger takes from the OpenTelemetry Collector are not covered.

A rule states the behavior that a service is held to. It does not ask Jaeger to adopt the message types of Google's APIs.

### 3.1 Limits on one request

- **R1.** A method that returns a collection, which includes the spans of one trace, must return it in pages, or must return at most a documented maximum number of items. A method that returns the collection as a stream needs neither, and the service must then read from the storage backend only as fast as the client receives the stream.
  - *Source: [AIP-158](https://google.aip.dev/158): "RPCs returning collections of data must provide pagination at the outset". [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) lists the number of records per page among the limits that it asks an API to set. The documented maximum as an alternative to pages follows [AIP-144](https://google.aip.dev/144), which asks for an enforced upper bound on a repeated field. The sentence on streams is this RFC's own.*
- **R2 (query).** The service must enforce a documented maximum on every size that a client controls in a query. Such sizes include the page size; the total size of the request; the number of trace IDs, attributes or sort terms; the nesting depth and the number of terms of a filter; and the width of the time range. When the page size is above its maximum, the service must use the maximum, because a smaller page is still a correct answer and the next page token leads to the rest. When any other size is above its maximum, the service must reject the query (R8), because a reduced size would answer a different query than the one that the client sent. When a request leaves the page size unset, the service must apply a documented default or reject the request (R8).
  - *Source: [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) asks for an enforced maximum on every incoming parameter and payload. [AIP-231](https://google.aip.dev/231) asks that the maximum number of IDs is documented, and [AIP-160](https://google.aip.dev/160) asks that any limit on a filter is documented. [AIP-158](https://google.aip.dev/158) says "should" for the reduction of the page size to the maximum where this rule says "must". AIP-158 does not allow an API to require the page size, and this rule allows it.*
- **R3 (ingestion).** The service must enforce a documented maximum on every size that a client controls in a request that writes spans. Such sizes include the total size of the request in bytes, and the length of a service name, a span name or an attribute value. The service must reject a request above the total size (R8), because the transport refuses the message before the service can read a span from it. Below that size, the service must not fail a request because of the number of spans in it, or because of one span: a request that writes spans is not a transaction. The service must store the spans that it can store, and must report the number that it did not store in the response, where the protocol has a field for it. When a size inside one span is above its maximum, the service must drop that span or truncate the value, and its documentation must say which. The service must count the spans that it drops and the values that it truncates in a metric.
  - *Source: The same item of [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) as R2. The response of OTLP has such a field, [`partial_success`](https://opentelemetry.io/docs/specs/otlp/#partial-success). The sentences on a request that is stored in part are this RFC's own.*
- **R4.** The service must keep the memory that it holds for one request under a fixed maximum, whatever the amount of data that the request matches in the storage backend. A memory limit on the process does not satisfy this rule.
  - *Source: Derived from the limit on allocable memory in [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/).*
- **R5.** The service must end a request with `DEADLINE_EXCEEDED` (R8) when its configured time limit passes, even when the client sets no deadline or a deadline later than that limit. It must pass the earlier of the client's deadline and its own time limit to every remote call that the request makes, such as a query to the storage backend. When the time limit ends a stream, the service must close the stream with that error status, or, when the HTTP status of the response is already sent, with an error at the end of the stream ([RFC 0018](./0018-streaming-http-api.md), section 6.4), so that the client does not take the stream for a complete result. When the client cancels a request, the service must stop the work of that request. As a result, a query that needs longer than the time limit fails, and the client receives no complete result.
  - *Source: [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) lists execution timeouts. The [AWS article](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/) describes a timeout on every remote call as a best practice. The sentences on a stream and on a cancelled request are this RFC's own.*

R1 is about the response that the client receives, and R4 about what the service holds while it builds that response. A method can satisfy one and not the other. R4 and R5 also apply to a stream that satisfies R1.

A stream needs no limit on its total size, for the same reason that a database can return a result of any size through a cursor. Under R1 the service produces the next part only when the client has taken the previous one, and under R4 it holds a buffer of a fixed size and not the whole result. R5 ends the stream at the time limit. Pages have two properties that a stream lacks. A client that keeps the pages it has received loses one page and not the whole result when a connection breaks. A service whose page token carries the position in the result holds nothing between two requests.

R2 leaves the choice between a default and a rejection to each API. A default is easier for the client, which need not know what a page costs, and the next page token tells the client that more data exists. A rejection fits an API in which an unset page size has no bound to fall back to. Trace search is such an API. A client of trace search leaves out the `Pagination` message to ask for a search without pages, and the `search_depth` field, or the default of that field, then bounds the result. RFC 0014 makes the `Pagination` message and `search_depth` mutually exclusive, so a `Pagination` message with no `page_size` has no second bound to fall back to, and the query service rejects it (RFC 0014, section 4).

### 3.2 Results

- **R6.** When the service cuts a result short at a limit that is not a field of the request, the response must say so. An example is a trace that is cut at the size set by the `max_trace_size` option of the query service. A limit that is a field of the request, such as `search_depth`, needs no such statement, whether the client set the field or left it at its documented default.
  - *Source: [AIP-158](https://google.aip.dev/158) requires a next page token whenever the end of the collection is not reached. This rule applies the same idea to the limits that the service sets outside pagination.*
- **R7.** When the service can return only a part of the data that a request asks for, because a part could not be loaded, the response must say which part is missing. A request that the time limit ends is not such a request (R5). When the service can load none of the data, the service must fail the request. When a search matches no data, the service must return an empty result and not an error.
  - *Source: [AIP-217](https://google.aip.dev/217). The sentence on a search that matches no data is this RFC's own.*

### 3.3 Errors and retries

- **R8.** The service must return a canonical gRPC status code with every failure, or the matching HTTP status. The code must separate at least five cases, so that a client can tell whether a retry is worthwhile: a request that cannot succeed until the client changes it, which includes a request that R2 or R3 rejects (`INVALID_ARGUMENT`, or `RESOURCE_EXHAUSTED` when the gRPC library rejects a request above the total size before the service reads it); a lookup of one item, such as a trace by its ID, that is not stored (`NOT_FOUND`); a capability that the service lacks (`UNIMPLEMENTED`); a time limit that passed (`DEADLINE_EXCEEDED`); and an outage or an overload that may pass (`UNAVAILABLE`). A service that reports a failure inside a successful response of its protocol, such as a tool result of the MCP server, must separate the same cases in that error.
  - *Source: [AIP-193](https://google.aip.dev/193), with the meaning of each code as `google.rpc.Code` defines it. [AIP-194](https://google.aip.dev/194) has clients retry a request that failed with `UNAVAILABLE`, and not one that failed with `INVALID_ARGUMENT`.*
- **R9.** When the service receives a request that changes state a second time, it must leave the stored data as if the request had arrived once.
  - *Source: The [AWS article](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/) describes idempotent APIs as a best practice. [AIP-155](https://google.aip.dev/155)*
- **R10.** The service must not retry a call to a storage backend or to another service more than a documented number of times, and must wait between the attempts with capped exponential backoff and jitter. It must not retry a call that failed because the request was invalid, and must not retry a call that changes state unless the callee treats a repeated call as one call. When the client library through which the service makes the call already retries it, the service must not add retries of its own.
  - *Source: The [AWS article](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/), sections "Retries and backoff" and "Jitter".*

### 3.4 Page tokens and tenants

- **R11.** The service must issue page tokens that are opaque to the client. It must reject with `INVALID_ARGUMENT` (R8) a request whose page token was produced by a different query. A request that differs from the query that produced the token only in the page size is not a different query, and the service must apply the new page size. The service must take the tenant and the identity of the client from the request, and never from a page token.
  - *Source: [AIP-158](https://google.aip.dev/158), which says "should" for the rejection where this rule says "must".*
- **R12.** The service must authenticate the client, when an authenticator is configured, and then check the tenant, when tenancy ([RFC 0024](./0024-multi-tenancy.md)) is configured, before it validates the rest of the request. The service must answer a request for a trace of a tenant other than the one that the request names exactly as it answers a request for a trace that does not exist.
  - *Source: Adapted from [AIP-211](https://google.aip.dev/211), which states the rule for authorization and returns `PERMISSION_DENIED` whether or not the resource exists. This rule keeps that property and not the code.*

Jaeger leaves authorization to the deployment, which is the proxy or the platform that an operator runs in front of Jaeger ([security review](../security/security-review-2026.md)), so R12 covers authentication and tenancy only. Which tenant an authenticated client may name is a decision of the deployment as well.

### 3.5 Limits across requests

- **R13.** The service must set a documented limit on the work that it accepts at one time: on the number of requests in progress and on the length of every queue. It must refuse a request that arrives while the service is at the limit, with `UNAVAILABLE` or HTTP 503 (R8). The documentation of the service must say whether the service also limits the rate of one client, or leaves that to the deployment. As a result, under load the service refuses requests that it could have queued, and one client can hold every place under the limit, because the limit does not tell clients apart.
  - *Source: [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) asks for a limit on how often one client can call the API. This RFC derives the limit on requests in progress from that item, because a service can enforce such a limit without knowing its clients.*

### 3.6 What the rules do not cover

- A program that is only a client, such as the command-line tool `es-rollover`. R5 and R10 cover the calls that a service makes to a storage backend or to another service, because those calls are part of how the service answers a request.
- Naming, field casing, comments, file layout, the shape of a URI and "resource-oriented design", the design of the AIPs in which every method acts on a named resource. The maintainers of Jaeger made their own choices there, and section 5 shows what it would cost to change them.
- The limits that OWASP API4 places on the process, such as file descriptors. The deployment sets them.
- How a service performs under load. R13 requires a limit and states what the service does at the limit. It sets no target for throughput or latency.

---

## 4. How the rules are applied

A change that adds a method to a service is reviewed against the rules. The rules on the retries that a service makes (R10) and on limits across requests (R13) apply to a change that adds a service, or that changes how a service retries a call or admits a request. Every other rule of sections 3.1 to 3.5 applies to the method. The description of the change must name the rules that apply and say how the change satisfies each.

A change to an existing method is held to the rules for the behavior that it changes, and not for the rest of the method. The rules make no claim about the code that exists: a method that predates this RFC may not satisfy a rule, and a check of the existing services against the rules is work of its own, outside this RFC.

A rule can turn out not to hold for Jaeger, or not to hold for one API. A maintainer decides that in the review of the change that departs from the rule, and the author of the change must record the departure beside the rule, with its reason. The record is in this RFC while it is a Draft. A departure that is decided after this RFC is Implemented is recorded in an ADR, which this RFC then graduates into. A departure that is not recorded is a defect.

When the wording of the rules has settled, this RFC may graduate into an ADR that states the rules that hold and the departures from them (see [Graduating into an ADR](./README.md#graduating-into-an-adr)).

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

---

## 7. Limitations

- **The rules are compared with one service only.** That service is the query service and its API v3, and section 1 gives an example that the comparison produced. Applying them to the other services may show that a rule is too strict, or cannot be decided for some method, and the rule then changes.
- **No tool enforces the rules.** They depend on review, because none of the options of section 5 comes with a tool that reads the memory, the time or the failures of a service from its code.
- **The sources change.** The RFC links to the AIPs and to the AWS article as living pages and does not pin a version of them, so a rule can come to differ from the page that it links. Footnote ⁴ of section 5 names the work that this leaves to Jaeger.
- **R13 rests on a derivation.** Its source states a rate limit per client, and the limit on requests in progress is this RFC's reading of it. The article [Using load shedding to avoid overload](https://aws.amazon.com/builders-library/using-load-shedding-to-avoid-overload/) of the Amazon Builders' Library covers the subject directly, and this RFC does not compare R13 with it.
- **The position on rate limiting per client is open.** R13 asks only that the documentation states it, because whether Jaeger limits the rate itself or leaves it to a proxy is a decision of the project that this RFC does not make.
