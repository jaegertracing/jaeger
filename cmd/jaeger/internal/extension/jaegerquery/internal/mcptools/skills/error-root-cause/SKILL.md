---
name: error-root-cause
description: >-
  Walk a failed trace to the first originating error span. Use when a request
  failed and the user wants to know where.
license: Apache-2.0
metadata:
  author: jaegertracing
  version: "1.0"
allowed-tools: get_trace_errors get_trace_topology get_span_details find_traces
---

# Error Root Cause Analysis

## When this applies

A trace contains one or more error spans and the user wants to know the
originating failure, not just the symptoms.

## Procedure

1. Use `get_trace_errors` to list all error spans with their status messages.
2. Use `get_trace_topology` to see the full span tree and identify
   parent-child relationships among the error spans. Then check that the
   request failed at all. Find the topmost failed calls: the error spans whose
   parent has no error status. A topmost failed call is recovered if a later
   call of the same operation under the same parent succeeded and retried the
   same work; the error spans below it belong to that call and were recovered
   with it. The operation name alone does not show a retry: use
   `get_span_details` to check that both calls have the same input attributes,
   or that an event on the parent records the retry. If neither is there, report
   the recovery as uncertain and keep the failed call as a candidate. If `spans`
   is shorter than `total_span_count`, or a span has `truncated_children`, the
   retry may be among the missing spans: when you find none, say the topology is
   incomplete rather than calling the failure unrecovered. If the root has no
   error status and every topmost failed call was recovered, the request
   succeeded. Report the errors as recovered: which calls failed, and that their
   retries succeeded. There is no root cause to find, so stop here. Otherwise,
   leave recovered calls and the spans below them out of the steps that follow.
3. `get_trace_errors` prioritizes error spans without errored descendants, then deeper spans.
   If the result is truncated (`total_error_count > len(spans)`), treat the returned spans as
   candidates rather than a conclusion.
4. Walk from each candidate toward the leaves of the tree. Before accepting one, look at its
   non-error children: if one ran for nearly the whole of the candidate's duration, the candidate
   may have given up waiting and the cause may lie in that child. Descend into it and repeat until
   no child accounts for the time.
5. Use `get_span_details` on the span you settled on to inspect attributes,
   events, and status for the actual failure reason.
6. Report: the span the failure originates from (service, operation, and error
   message if it has one), the propagation chain, and a recommendation.

## Gotchas

- A timed-out call often has nothing below it. The work it was waiting on never
  returned, so no spans were recorded for it. Name the last span you can see and
  say the cause lies beneath it, rather than blaming the timeout itself.
- The span a trace blames and the span that failed are frequently in different
  services. Report where the failure originates, not where it surfaced.
- Multiple independent root causes can exist in a single trace.
- A client span that failed to connect (connection refused, unavailable) and
  has no server-side child is not the origin: the callee was down or
  restarting. Use `find_traces` on the callee for the period before the
  failure and `get_span_details` on its own spans to find why it went down,
  such as spans getting slower or attribute values that stand out.
