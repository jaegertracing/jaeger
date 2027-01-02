# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

"""A gRPC client for Jaeger's ``jaeger.api_v3.QueryService``.

:class:`QueryClient` sends the queries that :mod:`jaeger_query.query` builds and
returns the protobuf responses. It converts a :class:`~jaeger_query.query.Query`
by way of its proto3 JSON form, so the query builder never has to know about
protobuf or gRPC::

    with QueryClient("localhost:16685") as client:
        for summary in client.find_trace_summaries(
            Query().last(minutes=15).where(span.duration > "2s")
        ):
            print(summary.trace_id, summary.root_operation_name)

Importing this module needs grpcio and the generated api_v3 stubs, which are
committed under ``src/api_v3``. Install the ``grpc`` extra to get the runtime.
"""

from __future__ import annotations

from collections.abc import Iterator, Mapping, Sequence

import grpc
from google.protobuf import json_format
from google.protobuf.timestamp_pb2 import Timestamp
from opentelemetry.proto.trace.v1 import trace_pb2

from api_v3 import query_service_pb2 as pb
from api_v3 import query_service_pb2_grpc as pb_grpc

from ._time import to_timestamp
from .query import Query

__all__ = ["QueryClient"]

#: The port Jaeger's query service serves gRPC on by default.
DEFAULT_ADDRESS = "localhost:16685"


def _set_timestamp(target: Timestamp, value: object) -> None:
    instant, nanos = to_timestamp(value)
    target.FromDatetime(instant)
    target.nanos += nanos


class QueryClient:
    """A connection to one Jaeger query service.

    Pass ``credentials`` for a TLS connection, or ``tls=True`` to use the
    system trust roots. Pass ``channel`` to supply a channel built elsewhere,
    in which case closing the client leaves it open.
    """

    def __init__(
        self,
        address: str = DEFAULT_ADDRESS,
        *,
        credentials: grpc.ChannelCredentials | None = None,
        tls: bool = False,
        channel: grpc.Channel | None = None,
        timeout: float | None = None,
        metadata: Mapping[str, str] | None = None,
        options: Sequence[tuple[str, object]] | None = None,
    ) -> None:
        self._timeout = timeout
        self._metadata = tuple((metadata or {}).items())
        self._owns_channel = channel is None
        if channel is not None:
            self._channel = channel
        elif credentials is not None or tls:
            self._channel = grpc.secure_channel(
                address, credentials or grpc.ssl_channel_credentials(), options
            )
        else:
            self._channel = grpc.insecure_channel(address, options)
        self._stub = pb_grpc.QueryServiceStub(self._channel)

    def close(self) -> None:
        """Close the channel, unless it was supplied by the caller."""
        if self._owns_channel:
            self._channel.close()

    def __enter__(self) -> QueryClient:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()

    # -- search --------------------------------------------------------------

    def find_traces(self, query: Query) -> Iterator[trace_pb2.TracesData]:
        """Search for traces, yielding the chunks of each found trace in turn.

        Each chunk carries whole spans. The method reads the summaries of all
        found traces and then requests each trace separately, so use
        :meth:`find_trace_summaries` when a search-results listing is all that
        is needed. The client's timeout applies to each request separately. A
        trace that is not found without time bounds is requested once more with
        the time range of the query, and is skipped if it is not found again.
        """
        params = self.to_proto(query)
        query_range = (params.start_time_min.ToJsonString(), params.start_time_max.ToJsonString())
        # The search ends before the first trace is requested, because its deadline would
        # otherwise have to cover all the trace requests as well.
        for summary in list(self.find_trace_summaries(query)):
            # The first request has no bounds, because bounds can cut off the spans of the trace
            # that are outside of them. The second has the range of the query, because without
            # bounds a backend may look only at recent data and miss an older trace.
            for start_time, end_time in ((None, None), query_range):
                has_received_chunk = False
                try:
                    for chunk in self.get_trace(
                        summary.trace_id,
                        start_time=start_time,
                        end_time=end_time,
                        raw_traces=params.raw_traces,
                    ):
                        has_received_chunk = True
                        yield chunk
                    break
                except grpc.RpcError as error:
                    if has_received_chunk or error.code() != grpc.StatusCode.NOT_FOUND:
                        raise

    def find_trace_summaries(self, query: Query) -> Iterator[pb.TraceSummary]:
        """Search for traces, yielding one lightweight summary per match."""
        request = pb.FindTraceSummariesRequest(query=self.to_proto(query))
        stream = self._stub.FindTraceSummaries(request, timeout=self._timeout, metadata=self._metadata)
        for chunk in stream:
            yield from chunk.summaries

    def get_trace(
        self,
        trace_id: str,
        *,
        start_time: object = None,
        end_time: object = None,
        raw_traces: bool = False,
    ) -> Iterator[trace_pb2.TracesData]:
        """Fetch one trace by its hex-encoded ID, yielding the response chunks.

        The times narrow which storage partitions are read; they are optional
        but make the lookup cheaper on a time-partitioned backend.
        """
        request = pb.GetTraceRequest(trace_id=trace_id, raw_traces=raw_traces)
        if start_time is not None:
            _set_timestamp(request.start_time, start_time)
        if end_time is not None:
            _set_timestamp(request.end_time, end_time)
        yield from self._stub.GetTrace(request, timeout=self._timeout, metadata=self._metadata)

    # -- metadata ------------------------------------------------------------

    def get_services(self) -> list[str]:
        """List the service names the backend knows about."""
        response = self._stub.GetServices(
            pb.GetServicesRequest(), timeout=self._timeout, metadata=self._metadata
        )
        return list(response.services)

    def get_operations(self, service: str, span_kind: str = "") -> list[pb.Operation]:
        """List one service's operations, optionally narrowed to one span kind."""
        response = self._stub.GetOperations(
            pb.GetOperationsRequest(service=service, span_kind=span_kind),
            timeout=self._timeout,
            metadata=self._metadata,
        )
        return list(response.operations)

    def get_dependencies(self, start_time: object, end_time: object) -> list[pb.Dependency]:
        """Read the service dependency graph over a time range."""
        request = pb.GetDependenciesRequest()
        _set_timestamp(request.start_time, start_time)
        _set_timestamp(request.end_time, end_time)
        response = self._stub.GetDependencies(request, timeout=self._timeout, metadata=self._metadata)
        return list(response.dependencies)

    # -- conversion ----------------------------------------------------------

    @staticmethod
    def to_proto(query: Query) -> pb.TraceQueryParameters:
        """Convert a :class:`~jaeger_query.query.Query` to its protobuf form.

        The query renders itself as proto3 JSON, which the protobuf runtime
        parses into the message. That keeps the query builder free of any
        protobuf dependency, at the cost of one small serialization hop.
        """
        return json_format.ParseDict(query.to_dict(), pb.TraceQueryParameters())
