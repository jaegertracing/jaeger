# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

"""The client is exercised against a real gRPC server that records what it received."""

import datetime as dt
import time
from concurrent import futures

import grpc
import pytest
from opentelemetry.proto.trace.v1 import trace_pb2

from api_v3 import query_service_pb2 as pb
from api_v3 import query_service_pb2_grpc as pb_grpc
from jaeger_query import Query, QueryClient, attr, span

START = dt.datetime(2026, 8, 11, 12, 0, tzinfo=dt.UTC)
END = dt.datetime(2026, 8, 11, 13, 0, tzinfo=dt.UTC)


class RecordingQueryService(pb_grpc.QueryServiceServicer):
    """A stand-in for Jaeger's query service, answering with fixed data.

    It does not implement FindTraces, which Jaeger refuses by default.
    """

    def __init__(self):
        self.received = []
        self.get_trace_errors = {}
        self.get_trace_errors_without_bounds = {}
        self.get_trace_errors_after_first_chunk = {}
        self.get_trace_seconds = 0

    def FindTraceSummaries(self, request, context):
        self.received.append(request)
        yield pb.FindTraceSummariesResponse(
            summaries=[pb.TraceSummary(trace_id="aaaa"), pb.TraceSummary(trace_id="bbbb")]
        )
        yield pb.FindTraceSummariesResponse(summaries=[pb.TraceSummary(trace_id="cccc")])

    def GetTrace(self, request, context):
        self.received.append(request)
        if not request.HasField("start_time") and request.trace_id in self.get_trace_errors_without_bounds:
            context.abort(self.get_trace_errors_without_bounds[request.trace_id], "no trace")
        if request.trace_id in self.get_trace_errors:
            context.abort(self.get_trace_errors[request.trace_id], "no trace")
        time.sleep(self.get_trace_seconds)
        yield _traces_data(f"{request.trace_id} first")
        if request.trace_id in self.get_trace_errors_after_first_chunk:
            context.abort(self.get_trace_errors_after_first_chunk[request.trace_id], "no more")
        yield _traces_data(f"{request.trace_id} second")

    def GetServices(self, request, context):
        self.received.append(request)
        return pb.GetServicesResponse(services=["cart", "checkout"])

    def GetOperations(self, request, context):
        self.received.append(request)
        return pb.GetOperationsResponse(
            operations=[pb.Operation(name="GET /basket", span_kind=request.span_kind or "server")]
        )

    def GetDependencies(self, request, context):
        self.received.append(request)
        return pb.DependenciesResponse(
            dependencies=[pb.Dependency(parent="cart", child="checkout", call_count=7)]
        )


def _traces_data(span_name: str) -> trace_pb2.TracesData:
    return trace_pb2.TracesData(
        resource_spans=[
            trace_pb2.ResourceSpans(
                scope_spans=[trace_pb2.ScopeSpans(spans=[trace_pb2.Span(name=span_name)])]
            )
        ]
    )


@pytest.fixture
def service():
    servicer = RecordingQueryService()
    server = grpc.server(futures.ThreadPoolExecutor(max_workers=2))
    pb_grpc.add_QueryServiceServicer_to_server(servicer, server)
    port = server.add_insecure_port("localhost:0")
    server.start()
    with QueryClient(f"localhost:{port}", timeout=10, metadata={"x-tenant": "acme"}) as client:
        yield client, servicer
    server.stop(grace=None)


def _span_names(chunks) -> list[str]:
    return [c.resource_spans[0].scope_spans[0].spans[0].name for c in chunks]


@pytest.mark.parametrize("raw_traces", [False, True])
def test_find_traces_requests_every_found_trace_by_id(service, raw_traces):
    client, servicer = service
    query = Query().time_range(START, END).where(span.duration > "2s").raw(raw_traces)
    assert _span_names(client.find_traces(query)) == [
        "aaaa first",
        "aaaa second",
        "bbbb first",
        "bbbb second",
        "cccc first",
        "cccc second",
    ]
    search, *requests = servicer.received
    assert search.query.filter.op == "gt"
    assert requests == [
        pb.GetTraceRequest(trace_id=trace_id, raw_traces=raw_traces) for trace_id in ("aaaa", "bbbb", "cccc")
    ]


def test_find_traces_skips_a_trace_that_is_gone(service):
    client, servicer = service
    servicer.get_trace_errors["bbbb"] = grpc.StatusCode.NOT_FOUND
    chunks = client.find_traces(Query().time_range(START, END))
    assert _span_names(chunks) == ["aaaa first", "aaaa second", "cccc first", "cccc second"]
    assert [r.trace_id for r in servicer.received[1:]] == ["aaaa", "bbbb", "bbbb", "cccc"]


@pytest.mark.parametrize("raw_traces", [False, True])
def test_find_traces_repeats_a_request_that_finds_nothing_with_the_bounds_of_the_query(service, raw_traces):
    client, servicer = service
    servicer.get_trace_errors_without_bounds["bbbb"] = grpc.StatusCode.NOT_FOUND
    start, end = START.replace(microsecond=123456), END.replace(microsecond=654321)
    chunks = client.find_traces(Query().time_range(start, end).raw(raw_traces))
    assert _span_names(chunks) == [
        "aaaa first",
        "aaaa second",
        "bbbb first",
        "bbbb second",
        "cccc first",
        "cccc second",
    ]
    search, *requests = servicer.received
    assert requests == [
        pb.GetTraceRequest(trace_id="aaaa", raw_traces=raw_traces),
        pb.GetTraceRequest(trace_id="bbbb", raw_traces=raw_traces),
        pb.GetTraceRequest(
            trace_id="bbbb",
            start_time=search.query.start_time_min,
            end_time=search.query.start_time_max,
            raw_traces=raw_traces,
        ),
        pb.GetTraceRequest(trace_id="cccc", raw_traces=raw_traces),
    ]
    assert requests[2].start_time.ToDatetime(dt.UTC) == start
    assert requests[2].end_time.ToDatetime(dt.UTC) == end


def test_trace_retry_preserves_nanosecond_query_bounds(service):
    client, servicer = service
    servicer.get_trace_errors_without_bounds["aaaa"] = grpc.StatusCode.NOT_FOUND
    query = Query().time_range("2026-08-11T12:00:00.123456789Z", "2026-08-11T13:00:00.000000001Z")
    list(client.find_traces(query))
    search, _, retry = servicer.received[:3]
    assert retry.start_time.nanos == search.query.start_time_min.nanos == 123456789
    assert retry.end_time.nanos == search.query.start_time_max.nanos == 1


def test_find_traces_raises_any_other_error_of_a_trace_request(service):
    client, servicer = service
    servicer.get_trace_errors["bbbb"] = grpc.StatusCode.INTERNAL
    with pytest.raises(grpc.RpcError) as raised:
        list(client.find_traces(Query().time_range(START, END)))
    assert raised.value.code() == grpc.StatusCode.INTERNAL
    assert [r.trace_id for r in servicer.received[1:]] == ["aaaa", "bbbb"]


def test_find_traces_raises_any_other_error_of_the_repeated_request(service):
    client, servicer = service
    servicer.get_trace_errors_without_bounds["bbbb"] = grpc.StatusCode.NOT_FOUND
    servicer.get_trace_errors["bbbb"] = grpc.StatusCode.INTERNAL
    with pytest.raises(grpc.RpcError) as raised:
        list(client.find_traces(Query().time_range(START, END)))
    assert raised.value.code() == grpc.StatusCode.INTERNAL
    assert [r.trace_id for r in servicer.received[1:]] == ["aaaa", "bbbb", "bbbb"]


def test_find_traces_does_not_repeat_a_request_that_returned_a_part_of_the_trace(service):
    client, servicer = service
    servicer.get_trace_errors_after_first_chunk["aaaa"] = grpc.StatusCode.NOT_FOUND
    chunks = client.find_traces(Query().time_range(START, END))
    assert _span_names([next(chunks)]) == ["aaaa first"]
    with pytest.raises(grpc.RpcError) as raised:
        next(chunks)
    assert raised.value.code() == grpc.StatusCode.NOT_FOUND
    assert [r.trace_id for r in servicer.received[1:]] == ["aaaa"]


def test_find_traces_applies_the_timeout_to_each_request(service):
    client, servicer = service
    # Each trace takes less than the timeout, and the three traces together take more.
    servicer.get_trace_seconds = 0.4
    impatient = QueryClient(channel=client._channel, timeout=0.8)
    chunks = impatient.find_traces(Query().time_range(START, END))
    assert len(list(chunks)) == 6


def test_the_filter_reaches_the_server_intact(service):
    client, servicer = service
    query = Query().time_range(START, END).where(attr("http.status_code").one_of([500, 503]))
    list(client.find_traces(query))
    sent = servicer.received[0].query
    assert sent.start_time_min.ToDatetime(dt.UTC) == START
    assert sent.start_time_max.ToDatetime(dt.UTC) == END
    assert sent.filter.op == "in"
    assert sent.filter.args[0].attr.key == "http.status_code"
    assert sent.filter.args[0].attr.level == ""
    assert list(sent.filter.args[1].list.values) == ["500", "503"]


def test_a_legacy_query_reaches_the_server_as_the_scalar_fields(service):
    client, servicer = service
    query = Query().time_range(START, END).service("cart").attributes({"error": "true"}).limit(5)
    list(client.find_traces(query))
    sent = servicer.received[0].query
    assert sent.service_name == "cart"
    assert dict(sent.attributes) == {"error": "true"}
    assert sent.search_depth == 5
    assert not sent.HasField("filter")


def test_find_trace_summaries_flattens_the_chunks(service):
    client, _ = service
    summaries = list(client.find_trace_summaries(Query().time_range(START, END).service("cart")))
    assert [s.trace_id for s in summaries] == ["aaaa", "bbbb", "cccc"]


def test_get_trace_passes_the_optional_time_bounds(service):
    client, servicer = service
    chunks = list(client.get_trace("abc123", start_time=START, end_time=END, raw_traces=True))
    assert _span_names(chunks) == ["abc123 first", "abc123 second"]
    sent = servicer.received[0]
    assert sent.raw_traces is True
    assert sent.start_time.ToDatetime(dt.UTC) == START


def test_get_trace_without_time_bounds_leaves_them_unset(service):
    client, servicer = service
    list(client.get_trace("abc123"))
    sent = servicer.received[0]
    assert not sent.HasField("start_time")
    assert not sent.HasField("end_time")


def test_the_metadata_endpoints_unwrap_their_responses(service):
    client, servicer = service
    assert client.get_services() == ["cart", "checkout"]
    assert [o.name for o in client.get_operations("cart")] == ["GET /basket"]
    assert client.get_operations("cart", "client")[0].span_kind == "client"
    dependencies = client.get_dependencies(START, END)
    assert (dependencies[0].parent, dependencies[0].child, dependencies[0].call_count) == (
        "cart",
        "checkout",
        7,
    )
    assert servicer.received[-1].start_time.ToDatetime(dt.UTC) == START


def test_a_caller_supplied_channel_outlives_the_client():
    servicer = RecordingQueryService()
    server = grpc.server(futures.ThreadPoolExecutor(max_workers=2))
    pb_grpc.add_QueryServiceServicer_to_server(servicer, server)
    port = server.add_insecure_port("localhost:0")
    server.start()
    channel = grpc.insecure_channel(f"localhost:{port}")
    with QueryClient(channel=channel) as client:
        assert client.get_services() == ["cart", "checkout"]
    # The client did not open the channel, so it did not close it either.
    assert QueryClient(channel=channel).get_services() == ["cart", "checkout"]
    channel.close()
    server.stop(grace=None)


def test_a_tls_client_builds_a_secure_channel():
    with QueryClient("localhost:16685", tls=True) as client:
        assert isinstance(client._channel, grpc.Channel)


def test_a_query_without_a_time_range_fails_before_any_request(service):
    client, servicer = service
    with pytest.raises(ValueError, match="start_time_min is required"):
        list(client.find_traces(Query().service("cart")))
    assert servicer.received == []
