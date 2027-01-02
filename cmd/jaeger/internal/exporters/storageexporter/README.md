# jaeger_storage_exporter

This module implements `exporter.Traces` and writes spans into Jaeger native `spanstore.SpanWriter`, that it obtains from the [jaeger_storage](../../extension/jaegerstorage/) extension. This is primarily needed to wire a memory storage into the exporter pipeline (used for all-in-one), but the design of the exporter is such that it can do this for any V1 storage implementation.

## Configuration

### Basic Configuration

```yaml
exporters:
  jaeger_storage_exporter:
    trace_storage: memstore

extensions:
  jaeger_storage:
    memory:
      memstore:
        max_traces: 100000
```

### Naming the `jaeger_storage` extension

The optional `storage_extension` setting holds the ID of the `jaeger_storage` extension in which the exporter looks up `trace_storage`, such as `jaeger_storage/a`. The exporter also takes its `multi_tenancy` block from that extension. Without the setting the exporter uses the only `jaeger_storage` extension of the configuration, so the setting is needed only when the configuration declares several. [The README of the extension](../../extension/jaegerstorage/README.md#several-jaeger_storage-extensions) has an example.

### Batching

OpenTelemetry has [deprecated the Collector `batch` processor](https://opentelemetry.io/blog/2026/collector-batching-migration/).
Exporter batching defaults are planned for Collector v0.171.0 (February 2027),
and processor removal for v0.177.0 (May 2027). Existing Jaeger configurations
using `batch` remain supported during the migration.

For a pipeline with one storage exporter, remove `batch` from the pipeline's
`processors` list and enable batching in the exporter's `queue`. Except for
remote storage and Cassandra, described below, the shipped storage examples use
a single consumer, 8192 raw-request slots, blocking overflow, and the former
processor's 8192-span or 200ms batching threshold:

```yaml
exporters:
  jaeger_storage_exporter:
    trace_storage: memstore
    queue:
      enabled: true
      sizer: requests
      num_consumers: 1
      queue_size: 8192
      block_on_overflow: true
      wait_for_result: false
      batch:
        enabled: true
        sizer: items
        min_size: 8192
        max_size: 0
        flush_timeout: 200ms
```

The former processor buffered incoming requests separately from its active
batch and freed each input slot when it added that request to the batch. The
replacement queue counts requests until export completes, including those
already in the active batch. Its 8192 slots allow one-span requests to reach the
8192-span threshold. A smaller request queue forces this traffic to wait for
the flush timeout; 10 slots with a 200ms timeout limit it to roughly 50 spans
per second. This capacity is a request count, not a span or memory limit, so
size it for the workload and available memory.

`max_size: 0` leaves the maximum batch size unlimited, matching the former
processor's default. Do not leave it unlimited when the destination limits the
message size: a batch over the limit is rejected as a whole and dropped. A gRPC
server accepts 4 MiB by default, which applies to remote storage and to OTLP
exporters, and the Kafka producer accepts 1000000 bytes by default. The shipped
examples for these destinations therefore use `sizer: bytes` with a `max_size`
below the limit. A single span larger than `max_size` can't be split and is
dropped, even if the destination would have accepted it.

The size is measured in OTLP protobuf before the batch is written, and it can
grow after that. This exporter sanitizes spans after the batch is sized: it fills
in missing service and span names, replaces invalid UTF-8, and adds a warning to
spans that do not end after they start. Lower `max_size` if clients send
multi-megabyte requests with many such spans. The Kafka `otlp_json` encoding is
several times larger than protobuf. Some data grows more than the shipped limit
allows for, such as strings made mostly of control characters and long arrays of
small values, and needs a lower `max_size`.

Acknowledgment occurs on enqueue; this configuration does
not promise durable storage before returning success. The synchronous Kafka and
dead-letter examples instead keep `wait_for_result: true`, retries, and their
byte-sized queue and batch limits.

The Cassandra example, [`config-cassandra.yaml`](../../../config-cassandra.yaml),
differs in another way: its queue has several consumers and no batching. The Cassandra writer stores the spans of a request one at a time,
so it writes a merged batch no faster than the requests that the batch holds.
Without batching, each consumer writes one queued request, so the exporter
writes up to as many requests at the same time as the queue has consumers.

Jaeger's storage exporter calls this setting `queue.batch`; standard OTLP and
Kafka exporters call it `sending_queue.batch`. Their migrated examples retain
the exporter queue defaults (1000 requests and 10 consumers). Queue capacity is
now measured before requests are merged into batches, so 1000 queued requests
can contain fewer spans than 1000 requests already combined by a processor.
Review queue sizing when migrating a busy pipeline.

Pipelines that share batching before storage and spanmetrics use the
`queue_batch` processor, with the storage exporter's queue explicitly disabled.
Use a Jaeger image containing `queue_batch` support (#10145), including a matching
snapshot image until a release includes it. Keep one batching stage per path to
avoid duplicate buffering and latency when exporter batching defaults change.
Omitting `queue` keeps the storage exporter queue disabled; this migration does
not change the exporter's global defaults.

### Retry Configuration

The exporter supports configurable retry behavior for failed exports. By default, retry is disabled. When enabled, the following default settings are used:

- `enabled`: false (disabled by default)
- `initial_interval`: 5s
- `randomization_factor`: 0.5
- `multiplier`: 1.5
- `max_interval`: 30s
- `max_elapsed_time`: 5m

To enable and customize the retry behavior:

```yaml
exporters:
  jaeger_storage_exporter:
    trace_storage: memstore
    retry_on_failure:
      enabled: true  # Explicitly enable retries
      initial_interval: 10s
      max_interval: 1m
      max_elapsed_time: 10m
    queue:
      enabled: true
      num_consumers: 10
      queue_size: 1000
```

### Multi-tenancy

The exporter sets the tenant of the spans that it writes when the
`multi_tenancy` block of the [jaeger_storage](../../extension/jaegerstorage/)
extension is enabled. The tenant is the value of the tenancy header of the
request that brought the spans, `x-tenant` by default. When the `tenants` list
of the block is not empty, the exporter accepts only a tenant of that list. With
an empty list it accepts every non-empty tenant. The exporter passes the tenant
to the storage with the batch. A batch without a tenancy header fails with
`missing tenant header`. A batch whose tenant is not accepted fails with
`unknown tenant`. A batch whose request had the header more than once fails
with `extra tenant header`. The three errors are permanent, so the batch is not
retried. When the block is not enabled, the exporter does not look for a
tenant.

With the block enabled, spans that arrive without the tenancy header are
dropped. This includes the traces that the `jaeger` binary produces about
itself, when it sends them to its own OTLP receiver. They have to be sent with
the tenancy header, like the spans of any other application.

The exporter receives each batch from its queue. The client metadata is the
only part of the request context that a queue or a batcher can be configured to
keep. The pipeline needs these settings to carry the header there:

| Setting | Without it |
| --- | --- |
| `include_metadata: true` on each protocol of each receiver | The receiver does not copy the header into the client metadata, and every export fails with `missing tenant header`. The exception is an OTLP receiver over gRPC in a pipeline that has no `batch` or `queue_batch` processor and no batching or persistent storage in the exporter queue, where the exporter finds the header in the metadata of the gRPC call. |
| the tenancy header in `queue.batch.partition.metadata_keys` of the exporter, when `queue.batch` is enabled | The exporter queue loses the header when it merges requests into one batch, also when the requests are of one tenant, and the export of that batch fails with `missing tenant header`. A request that is flushed alone keeps its header, so the exports start to fail when traffic grows. |
| the tenancy header in `batch.partition.metadata_keys` of a `queue_batch` processor, when the pipeline has one | The processor uses the same queue and batcher code as the exporter queue, with batching enabled by default, and loses the header in the same case: when it merges requests. |
| the tenancy header in `metadata_keys` of a `batch` processor, when the pipeline has one | The processor loses the header for every batch, a batch that holds a single request included, and every export fails with `missing tenant header`. |

Jaeger checks none of these settings when it starts, so a pipeline that lacks
one starts and then fails its exports.

No setting makes the `tail_sampling` processor carry the header. The processor
forwards the spans that it keeps under a new context, which has no client
metadata, so the exporter finds no tenancy header and every export after the
processor fails with `missing tenant header`, whatever `include_metadata` and
`metadata_keys` are set to. A pipeline that ends in this exporter therefore
cannot use `tail_sampling` while the `multi_tenancy` block is enabled.

```yaml
extensions:
  jaeger_storage:
    multi_tenancy:
      enabled: true
      tenants: [acme, globex]
    backends:
      some_storage:
        memory:
          max_traces: 100000

receivers:
  otlp:
    protocols:
      grpc:
        include_metadata: true
      http:
        include_metadata: true

exporters:
  jaeger_storage_exporter:
    trace_storage: some_storage
    queue:
      batch:
        partition:
          metadata_keys: [x-tenant]
```

The sender of the spans receives the error of a rejected batch only when the
exporter has no queue, or when the queue has `wait_for_result: true`. A queue in
its default mode acknowledges a request when it accepts the request, so the
receiver has already answered the sender with success when the exporter rejects
the batch. A `batch` processor in the pipeline has the same effect, because it
answers the receiver when it accepts the spans and sends them on later. The
spans are then dropped, and the sender is not told. The drop
shows in the log of the exporter and in the
`otelcol_exporter_send_failed_spans` metric.
[The connector form](#connector-form-a-dead-letter-output-for-rejected-spans)
returns the error to its caller and does not send the spans to its dead-letter pipeline.

## Connector form: a dead-letter output for rejected spans

`jaeger_storage_exporter` can also be declared under `connectors:`. The collector keeps exporter and connector factories in separate maps and resolves a pipeline entry as a connector only when it is declared in that section, so the same type serves both forms: under `exporters:` it is the plain storage write, and under `connectors:` it is a traces→traces `connector.Traces` that performs the same write and re-emits the spans the storage rejected terminally onto its output pipeline. Wire that pipeline to any standard exporter to get a dead-letter queue for poison spans without a custom sink (RFC 0007 §4.8). One configuration file cannot declare the bare ID `jaeger_storage_exporter` in both sections at once, because the collector rejects the ambiguity; give one of them an instance name such as `jaeger_storage_exporter/dead_letter`.

The connector form runs the storage write inside the same `exporterhelper` pipeline as the exporter, so its `queue` and `retry_on_failure` blocks are the exporter's and mean the same thing. The `queue` block is not a buffer that decouples the receiver from the write: with `wait_for_result: true` it is the blocking batcher of RFC 0007 §4.2, which merges the one-record `ConsumeTraces` calls a Kafka receiver makes into one `_bulk` request and returns that request's result to every caller. An enabled `queue` must therefore set `wait_for_result: true`, and the connector form rejects a configuration that does not, because a queue that acknowledges on enqueue would advance the receiver before the storage has the spans. Leaving `queue` out is also valid: each `ConsumeTraces` call then becomes one write.

The outcome of each batch:

- The write succeeds, or every rejected span was terminal and the dead-letter pipeline accepted them: the connector returns success, so a Kafka receiver with `message_marking.after: true` advances its offset.
- The write fails as a whole, some spans failed transiently, or the dead-letter pipeline rejected the spans: the connector returns the error, so the batch is retried and the offset held. Poison spans go to the dead-letter pipeline only once a retry sees no transient failures, so a retry never sends the same span there twice.

Each span sent to the dead-letter pipeline is a copy of the input span with the attribute `jaeger.storage.rejection_reason` holding the storage's reason, and is logged at warn level with its trace id, span id, and reason. The counter `jaeger_storage_exporter_dead_letter_spans` counts them; it carries no reason label because Elasticsearch reasons embed document ids and would make the label unbounded. The queue and send metrics are the exporter ones (`otelcol_exporter_queue_size`, `otelcol_exporter_sent_spans`, …).

### Configuration

The named `trace_storage` must report the spans it rejects through `tracestore.RejectedSpansError`: for Elasticsearch/OpenSearch that is `write_mode: sync` with `poison_pill_handling: fail`. Against any other storage the connector form writes exactly like the exporter and nothing ever reaches the dead-letter pipeline; under `drop` the writer logs each discarded document instead.

The dead-letter exporter must deliver synchronously (disable its `sending_queue`), otherwise it acknowledges a span the moment it is enqueued and the connector advances the offset before the sink has it. It must also refuse what it does not keep: `otlphttp` treats an OTLP partial-success response as success, so its endpoint has to accept a request whole or reject it, as the stock `otlp` receiver does, and a `kafka` exporter acknowledges only what the broker stored.

```yaml
connectors:
  jaeger_storage_exporter:
    trace_storage: some_storage
    retry_on_failure:
      enabled: true
      max_elapsed_time: 0
    queue:
      wait_for_result: true
      block_on_overflow: true
      sizer: bytes
      num_consumers: 1
      queue_size: 104857600
      batch:
        sizer: bytes
        flush_timeout: 200ms
        min_size: 1048576  # flush at 1 MiB, or when flush_timeout elapses
        max_size: 4194304

service:
  pipelines:
    traces:
      receivers: [kafka]
      processors: []
      exporters: [jaeger_storage_exporter]
    traces/dead_letter:
      receivers: [jaeger_storage_exporter]
      exporters: [kafka/dead_letter]

extensions:
  jaeger_storage:
    backends:
      some_storage:
        elasticsearch:
          server_urls: [http://localhost:9200]
          write_mode: sync
          poison_pill_handling: fail
          bulk_processing:
            max_bytes: 10000000  # at least twice queue.batch.max_size (ADR-014)

exporters:
  kafka/dead_letter:
    brokers: [localhost:9092]
    traces:
      topic: jaeger-spans-dead-letter
    sending_queue:
      enabled: false
    # The exporter sends a batch's rejected spans as one record. A record larger
    # than the producer's limit (1,000,000 bytes by default) fails on every retry
    # and holds the offset, so allow at least the connector's queue.batch.max_size
    # plus the reason attributes, and raise the broker's message.max.bytes to match.
    producer:
      max_message_bytes: 8388608
```

Inside a present `queue` or `batch` block, omitted fields take the exporterhelper defaults, so this example's omitted `partition` is `idle_timeout` 90s, `cache_size` 10000, and empty `metadata_keys`. Omitting the `batch` block itself leaves batching disabled. The example sets `sizer`, `queue_size`, and the batch sizes because none of those defaults count bytes: the queue defaults to the `requests` sizer with a `queue_size` of 1000, and the batch to the `items` sizer with a `min_size` of 8192.

See [`config-kafka-ingester-dead-letter.yaml`](../../../config-kafka-ingester-dead-letter.yaml) for the complete ingester configuration the Kafka end-to-end tests run against.
