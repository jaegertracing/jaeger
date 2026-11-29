# jaeger-es-index-cleaner

It is common to only keep observability data for a limited time.
However, Elasticsearch does not support expiring of old data via TTL.
To help with this task, `jaeger-es-index-cleaner` can be used to purge
old Jaeger indices. For example, to delete indices older than 14 days:

```
docker run -it --rm --net=host -e ROLLOVER=true \
  jaegertracing/jaeger-es-index-cleaner:latest \
  14 \
  http://localhost:9200
```

### Monthly and yearly indices

By default the cleaner looks for daily indices (`jaeger-span-2024-03-15`) and
deletes those created before the cutoff. If the storage writes indices with a
different `rotation.periodic.date_layout`, pass the same layout with
`--index-date-layout` (or the `INDEX_DATE_LAYOUT` environment variable), e.g.
`2006-01` for monthly or `2006` for yearly indices. The layout may use the
year (`2006`), month (`01`), day (`02`) and hour (`15`) joined by separators.

With a layout set, an index is deleted only once the whole period in its name
is older than the retention. With 7 days of retention, `jaeger-span-2024-01`
covers January up to 1 February 00:00 UTC, so it is kept until that moment is
7 days behind the cutoff (around 8 February), and the index of the current
month is never deleted. `--index-date-separator` is not used then, and
the flag cannot be combined with `--rollover` or `--archive`.

```
docker run -it --rm --net=host -e INDEX_DATE_LAYOUT=2006-01 \
  jaegertracing/jaeger-es-index-cleaner:latest \
  30 \
  http://localhost:9200
```

Another alternative is to use [Elasticsearch Curator][curator].

[curator]: https://www.elastic.co/guide/en/elasticsearch/client/curator/current/about.html
