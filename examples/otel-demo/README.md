# Hosted OpenTelemetry demo (moved)

The hosted OpenTelemetry Demo stack (Jaeger with OpenSearch storage, OpenSearch
Dashboards, HotROD and the OpenTelemetry Demo storefront under
`*.demo.jaegertracing.io`) is configured and operated from
[jaegertracing/jaeger-demo](https://github.com/jaegertracing/jaeger-demo).
Its Helm values, ingress, OpenSearch maintenance scripts and workflows are no
longer in this repository.

This repository builds and publishes the Jaeger and HotROD images and owns
product releases and integration tests. jaegertracing/jaeger-demo owns the
hosted configuration and its deployment releases.

- [Public endpoints](https://github.com/jaegertracing/jaeger-demo#public-endpoints)
- [OTel stack](https://github.com/jaegertracing/jaeger-demo/blob/main/examples/otel-demo/README.md)
- [OpenSearch storage maintenance](https://github.com/jaegertracing/jaeger-demo/blob/main/docs/releases.md#opensearch-storage-maintenance)
- [Releases, verification and rollback](https://github.com/jaegertracing/jaeger-demo/blob/main/docs/releases.md)
- [Migration record](https://github.com/jaegertracing/jaeger-demo/blob/main/docs/MIGRATION.md)

To run Jaeger locally, use the [HotROD example](../hotrod/README.md), the
[OpenSearch Docker Compose files](../../docker-compose/opensearch/), or
[docker-compose/monitor](../../docker-compose/monitor/README.md) for Service
Performance Monitoring.
