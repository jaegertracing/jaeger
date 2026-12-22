# RFC 0026: Behavioral Rules for Jaeger Services

- **Status:** Draft
- **Author:** Yuri Shkuro
- **Created:** 2026-12-21
- **Last Updated:** 2026-12-21
- **Related:** [RFC 0014 (Search Result Pagination)](./0014-search-result-pagination.md), [RFC 0018 (Streaming Responses in the API v3 HTTP Gateway)](./0018-streaming-http-api.md), [RFC 0024 (Multi-Tenancy)](./0024-multi-tenancy.md)

---

## Abstract

Jaeger's services have evolved over the years without written guidelines for how a service behaves at its limits: how much memory and time one request may take, how a client learns that a result is incomplete, and which failures a client may retry. This RFC proposes rules for that behavior. Each rule names the published source that it comes from or is derived from: Google's API Improvement Proposals, the OWASP API Security Top 10, or the Amazon Builders' Library. The rules are about what a service does, not about the names and the shape of its API. They are the standard that a new or changed API is reviewed against. The RFC does not claim that the existing services satisfy them.

---

## 1. Motivation

A Jaeger service should stay within known limits of memory, processing time and response size, whatever the request. It should tell a client when a result was cut short, when a failed request can be retried, and when an error is the client's own. It should not let a client of one tenant reach the data of another.

Parts of this are decided or proposed, each on its own. [RFC 0014](./0014-search-result-pagination.md) clamps an oversized `page_size` to a documented maximum, and names [AIP-158](https://google.aip.dev/158) as the source of that treatment. [RFC 0018](./0018-streaming-http-api.md) proposes a streaming response for the HTTP gateway of API v3, which a client opts into; the default response is still built whole in memory. Other parts are open. For example, `GetServices`, `GetOperations` and `GetDependencies` of API v3 each return one message, with no pages and no limit that the API or the query service sets.

Without a common set of rules, each new API repeats the discussion, and a reviewer has nothing to hold a change against.

---

## 2. Sources

No single document states the requirements of section 1. The rules therefore come from three:

- Google's [API Improvement Proposals](https://google.aip.dev/general) (AIPs), for pagination, errors, retries and partial results.
- [OWASP API4:2023, Unrestricted Resource Consumption](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/), for the limits on one request and on a client.
- The article [Timeouts, retries, and backoff with jitter](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/) of the Amazon Builders' Library, for timeouts and for the retries that a service makes itself.

Each rule is stated in this RFC's own words and links to the page that it comes from. The text of the AIPs is licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/) and is quoted where the exact wording matters. The OWASP text is licensed under CC BY-SA 4.0, whose share-alike condition this Apache-2.0 repository does not take on, and the AWS article reserves all rights. For these two sources the RFC therefore names the item of the source and does not reproduce its sentences.

A rule that goes further than its source says so in the "Source" column.

---

## 3. Rules

A "service" in this RFC is a network API that a Jaeger binary serves: the query APIs, the MCP tools, remote sampling, the remote storage API and the ingestion of spans. A "client" is whatever calls it. The receivers that Jaeger takes from the OpenTelemetry Collector are not covered.

A rule states what a service does. It does not ask Jaeger to adopt the message types of Google's APIs.

### 3.1 Limits on one request

| # | Rule | Source |
|---|---|---|
| R1 | A method that returns a collection returns it in pages, or under a documented maximum that the service enforces. A stream of any length also satisfies this rule when the service reads from the storage only as fast as the client receives. Such a stream still has to satisfy R5 and R6. | [AIP-158](https://google.aip.dev/158): "RPCs returning collections of data must provide pagination at the outset". [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) lists the number of records per page among the limits that an API must set. The documented maximum as an alternative to pages follows [AIP-144](https://google.aip.dev/144), which asks for an enforced upper bound on a repeated field. The clause on streams is this RFC's own. |
| R2 | The service accepts a request that leaves the page size unset and applies a documented default. It reduces a page size above the maximum to the maximum. | [AIP-158](https://google.aip.dev/158) |
| R3 | Every size that a client controls in a query has a maximum that the service enforces: the total size of the request; the number of trace IDs, attributes or sort terms; the nesting depth and the number of terms of a filter; the width of the time range. | [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) asks for an enforced maximum on every incoming parameter and payload. [AIP-231](https://google.aip.dev/231) asks that the maximum number of IDs is documented, and [AIP-160](https://google.aip.dev/160) asks that any limit on a filter is documented. |
| R4 | Every size that a client controls in a request that writes spans has a maximum that the service enforces: the total size of the request; the number of spans in it; the length of a service name, a span name or an attribute value. | The same item of [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) as R3. |
| R5 | The memory that the service holds for one request stays under a fixed bound, whatever the amount of data that the request matches in the storage. A memory limit on the process does not satisfy this rule. | Derived from the limit on allocable memory in [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/). |
| R6 | The service ends a request at a configured time limit, whether the client sets no deadline or a later one. It passes the earlier of the client's deadline and its own time limit to every remote call that the request makes, such as a query to the storage. A command-line tool sets a time limit on every remote call that it makes. The cost is that a legitimate long query is cut at the time limit. | [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) lists execution timeouts. The [AWS article](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/) describes a timeout on every remote call as a best practice. |

R1 is about the response that the client receives, and R5 about what the service holds while it builds that response. A method can satisfy one and not the other.

A stream needs no limit on its total size, for the same reason that a database can return a result of any size through a cursor. The service produces the next part only when the client has taken the previous one, it holds one buffer and not the result, and it stops when the client cancels or the time limit passes. A stream that the time limit ends closes with an error status (R9), so that the client does not take it for a complete result. Pages have two properties that a stream lacks: a broken connection costs one page and not the whole result, and the service holds nothing between two requests.

RFC 0014 requires `page_size` whenever a `Pagination` message is present and rejects a zero value, because a request without `Pagination` already takes its bound from `search_depth` and its default (RFC 0014, section 4). That decision departs from R2 and stands.

### 3.2 Results

| # | Rule | Source |
|---|---|---|
| R7 | When the service cuts a result short at a limit that the client did not ask for, the response says so. An example is a trace that is cut at `max_trace_size`. A limit that the client set itself, such as `search_depth`, is not such a case. | [AIP-158](https://google.aip.dev/158) requires a next page token whenever the end of the collection is not reached. This rule applies the same idea to the limits that the service sets outside pagination. |
| R8 | When a request succeeds in part, the response says which part is missing. When no data can be returned, the request fails. | [AIP-217](https://google.aip.dev/217) |

### 3.3 Errors and retries

| # | Rule | Source |
|---|---|---|
| R9 | Every failure carries a canonical gRPC status code, or the matching HTTP status. The code separates four cases, so that a client can tell whether the request is worth repeating: a request that the client must change, which includes one above a maximum of R3 or R4 (`INVALID_ARGUMENT`); a capability that the service lacks (`UNIMPLEMENTED`); a time limit that passed (`DEADLINE_EXCEEDED`); and an outage or an overload that may pass (`UNAVAILABLE`). | [AIP-193](https://google.aip.dev/193), with the meaning of each code as `google.rpc.Code` defines it. [AIP-194](https://google.aip.dev/194) has clients repeat a request that failed with `UNAVAILABLE`, not one that failed with `INVALID_ARGUMENT`, and generally not one that failed with `RESOURCE_EXHAUSTED`. |
| R10 | A request that changes state is safe to repeat after a timeout. | The [AWS article](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/) describes idempotent APIs as a best practice. [AIP-155](https://google.aip.dev/155) |
| R11 | A service retries a call to a storage or to another service a limited number of times, with capped exponential backoff and jitter. It does not retry a call that failed because the request was invalid. Only one layer on the path of a request retries. | The [AWS article](https://aws.amazon.com/builders-library/timeouts-retries-and-backoff-with-jitter/), sections "Retries and backoff" and "Jitter". |

### 3.4 Page tokens and tenants

| # | Rule | Source |
|---|---|---|
| R12 | A page token is opaque, and the service refuses it for any query other than the one that produced it. The service takes the tenant and the identity from the request, and never from a page token. | [AIP-158](https://google.aip.dev/158) |
| R13 | Authentication and the check of the tenant ([RFC 0024](./0024-multi-tenancy.md)) run before the service validates the rest of the request. A client of one tenant cannot learn whether a trace of another tenant exists. | Adapted from [AIP-211](https://google.aip.dev/211), which states the rule for authorization. |

Jaeger leaves authorization to the deployment ([security review](../security/security-review-2026.md)), so R13 covers authentication and tenancy only.

### 3.5 Limits across requests

| # | Rule | Source |
|---|---|---|
| R14 | The service limits the work that it accepts at one time: the number of requests in progress and the length of every queue. It refuses a request above the limit with `UNAVAILABLE` or HTTP 503 (R9). The documentation says whether the service also limits the rate of one client, or leaves that to the deployment. The cost is that the service refuses, under load, requests that it could have queued. | [OWASP API4](https://owasp.org/API-Security/editions/2023/en/0xa4-unrestricted-resource-consumption/) asks for a limit on how often one client can call the API. The limit on requests in progress is derived from it: it is the form of the limit that a service can enforce without knowing its clients. |

### 3.6 What the rules do not cover

- Naming, field casing, comments, file layout, the shape of a URI and resource-oriented design. Jaeger's APIs made their own choices there, and section 5 shows what it would cost to change them.
- The limits that OWASP API4 places on the process, such as file descriptors. The deployment sets them.
- How a service performs under load. R14 asks whether a limit exists and what the service does at it.

---

## 4. How the rules are applied

A change that adds a method to a service is reviewed against the rules. R1 to R10, R12 and R13 apply to the method, and R11 and R14 apply to the service that it is added to. The description of the change names the rules that apply and says how the change satisfies each.

A change to an existing method is held to the rules for the behavior that it changes, and not for the rest of the method. The rules make no claim about the code that exists: a method that predates this RFC may not satisfy a rule, and a check of the existing services against the rules is work of its own, outside this RFC.

A rule can turn out not to hold for Jaeger, or not to hold for one API. A maintainer decides that in the review of the change that meets the rule, and the departure is recorded beside the rule with its reason, as section 3.1 does for `page_size`. The record is in this RFC while it is a Draft, and in the ADR that it graduates into afterwards. A departure that is not recorded is a defect.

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
- ³ `api-linter` 2.4.1 reports 527 findings on the `.proto` files of API v2, API v3 and the storage API, with `api_v2/model.proto` left out. Of these, 337 are about `field_behavior` annotations, comments and file layout, and most of the rest follow from the fact that Jaeger's APIs are not resource-oriented.
- ⁴ Jaeger owns the wording of the rules and has to notice when a source changes.

This RFC recommends its own rules. The first three rows decide: the requirement of section 1 is about memory, time and what the service does, and neither use of the AIPs alone covers it. The rules give up enforcement by a tool. That cost is accepted because no tool checks these properties in any of the three options, and a review by reading is how each of them would be applied to the code of a service anyway.

---

## 6. Implementation Plan

- **M1 — Review guidance.** [`REVIEW.md`](../../REVIEW.md) refers to the rules, so that a reviewer holds a change to a service against them. [`AGENTS.md`](../../AGENTS.md) asks the description of such a change to name the rules that apply, as it already does for operational risk.

---

## 7. Limitations

- **The rules are not yet tested against Jaeger.** They have been compared with one service only, the API v3 query service, and section 1 gives an example that the comparison produced. Applying them to the other services may show that a rule is too strict, or cannot be decided for some method, and the rule then changes.
- **R14 rests on a derivation.** Its source states a rate limit per client, and the limit on requests in progress is this RFC's reading of it. The article [Using load shedding to avoid overload](https://aws.amazon.com/builders-library/using-load-shedding-to-avoid-overload/) of the Amazon Builders' Library covers the subject directly, and R14 has not been compared with it.
- **The position on rate limiting per client is open.** R14 asks only that the documentation states it.
- **No tool enforces the rules.** They depend on review.
- **The sources change.** The RFC links to living pages and does not pin a version of them.
