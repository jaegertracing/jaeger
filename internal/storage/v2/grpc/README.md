# gRPC Remote Storage

Jaeger supports a gRPC-based Remote Storage API that enables integration with custom storage backends not natively supported by Jaeger.

A remote storage backend must implement a gRPC server with the following services:

- **[TraceReader](https://github.com/jaegertracing/jaeger-idl/tree/main/proto/storage/v2/trace_storage.proto)**
  Enables Jaeger to read traces from the storage backend.
- **[DependencyReader](https://github.com/jaegertracing/jaeger-idl/tree/main/proto/storage/v2/dependency_storage.proto)**
  Used to load service dependency graphs from storage.
- **[TraceService](https://github.com/open-telemetry/opentelemetry-proto/blob/main/opentelemetry/proto/collector/trace/v1/trace_service.proto)**
  Allows trace data to be pushed to the storage. This service can run on a separate port if needed.

An example configuration for setting up a remote storage backend is available
[here](../../../../cmd/jaeger/config-remote-storage.yaml).
Note: In this example, the `TraceService` is configured to run on a different port (0.0.0.0:4316), which is overridden in the config file.

The integration tests also require a POST HTTP endpoint that can be called to purge the storage backend,
ensuring a clean state before each test run.

## Certifying compliance

To verify that your remote storage backend works correctly with Jaeger, you can run the integration tests provided by the Jaeger project.

### Step 1: Clone the Jaeger Repository

Begin by cloning the Jaeger repository to your local machine:

```bash
git clone https://github.com/jaegertracing/jaeger.git
cd jaeger
```

### Step 2: Run the Integration Tests

Run the integration tests for the gRPC storage backend using the following command.
`SKIP_STARTING_BACKEND=true` skips launching the built-in memory backend; the suite still runs its tests against the supplied endpoints:

```bash
STORAGE=grpc \
SKIP_STARTING_BACKEND=true \
REMOTE_STORAGE_ENDPOINT=${MY_REMOTE_STORAGE_ENDPOINT} \
REMOTE_STORAGE_WRITER_ENDPOINT=${MY_REMOTE_STORAGE_WRITER_ENDPOINT} \
PURGER_ENDPOINT=${MY_PURGER_ENDPOINT} \
make jaeger-v2-storage-integration-test
```

### Standalone test binary

The direct storage integration suite in internal/storage/integration can be compiled into a binary and shipped in the `jaeger-tools` release archive, so a third-party backend does not need a Jaeger checkout:

```bash
make build-storage-integration-tester
```

Run the binary with `STORAGE=grpc`. With no `REMOTE_STORAGE_ENDPOINT`, the binary starts its own in-process memory storage on `localhost:17271` and does not test an external backend.

To test an external gRPC storage backend, set `REMOTE_STORAGE_ENDPOINT` to that backend. Set `REMOTE_STORAGE_WRITER_ENDPOINT` when writes use a different endpoint. Set `PURGER_ENDPOINT` to an HTTP URL that accepts POST and clears the backend; the suite calls it once before the tests start and during cleanup afterwards. Use a dedicated test backend because both calls erase its data.

By default, an external backend is tested against the storage contract: a search includes spans that start at the beginning of the time range and excludes spans that start at its end. Set `REMOTE_STORAGE_BACKEND=memory` only when the external backend is Jaeger's memory store, which includes spans that start at the end of the range.

```bash
STORAGE=grpc \
REMOTE_STORAGE_ENDPOINT=${MY_REMOTE_STORAGE_ENDPOINT} \
REMOTE_STORAGE_WRITER_ENDPOINT=${MY_REMOTE_STORAGE_WRITER_ENDPOINT} \
PURGER_ENDPOINT=${MY_PURGER_ENDPOINT} \
./cmd/storage-integration-tester/jaeger-storage-integration-tester-linux-amd64 -test.v -test.timeout 10m
```

This path is for a Linux amd64 binary built from the repository root. From an extracted `jaeger-tools` release archive, replace it with `./jaeger-storage-integration-tester` (or `./jaeger-storage-integration-tester.exe` on Windows).

The clone-and-make instructions above run the end-to-end suite in `cmd/jaeger/internal/integration`, which starts Jaeger and talks to the backend through it. The standalone binary runs `internal/storage/integration` directly against the gRPC storage client.

The diagram below demonstrates the architecture of the gRPC storage integration test.

``` mermaid
flowchart LR

Test --> |writeSpan| SpanWriter
Test --> |http:$PURGER_ENDPOINT| Purger
SpanWriter --> |0.0.0.0:4317| OTLP_Receiver1
OTLP_Receiver1 --> GRPCStorage
GRPCStorage --> |grpc:$REMOTE_STORAGE_WRITER_ENDPOINT| TraceService
Test --> |readSpan| SpanReader
SpanReader --> |0.0.0.0:16685| QueryExtension
QueryExtension --> GRPCStorage
GRPCStorage --> |grpc:$REMOTE_STORAGE_ENDPOINT| TraceReader
GRPCStorage --> |grpc:$REMOTE_STORAGE_ENDPOINT| DependencyReader
subgraph Integration Test Executable
    Test
    SpanWriter
    SpanReader
end
subgraph Jaeger Collector
    OTLP_Receiver1[OTLP Receiver]
    QueryExtension[Query Extension]
    GRPCStorage[gRPC Storage]
end
subgraph Custom Storage Backend
    TraceService
    TraceReader
    DependencyReader
    Purger[HTTP/Purger]
end
```

## Trace ID Encoding and Operational Compatibility

Remote gRPC read paths (`Handler.GetTraces`, `TraceReader.FindTraceIDs`, and `TraceReader.FindTraceSummaries`) decode 8-byte trace IDs into the low 64-bit half (`[8:16]`) of the 16-byte `pcommon.TraceID`, matching `model.TraceIDFromBytes`. Trace IDs of any other length (including canonical 16-byte IDs) continue to be copied starting at index `0`.

- **Upgrade risk:** Jaeger always sends canonical 16-byte trace IDs, so Jaeger-to-Jaeger peers are unaffected. This change takes effect on upgrade only for deployments using third-party gRPC backends or clients that send 8-byte trace IDs. Earlier releases copied 8-byte IDs into `[0:8]`, so third-party implementations that compensated for that `[0:8]` placement may experience missed or incorrect trace lookups after upgrading.
- **Rollback:** Rolling back to the prior release restores copying 8-byte trace IDs into `[0:8]`, which can cause missed lookups for third-party integrations expecting `[8:16]` placement. The write path (`TraceWriter.WriteTraces` and `Handler.Export` over `ptraceotlp`) is unchanged, so stored trace data is not rewritten and remains unchanged across rollback.
