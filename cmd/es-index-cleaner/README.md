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

If Jaeger writes monthly or yearly indices (`rotation.periodic.date_layout` set to
`2006-01` or `2006`), pass the same layout with `--index-date-layout`. The date is
then read from the index name, and an index is deleted only once the whole month
or year it covers is older than the given number of days. For example, to delete
monthly indices whose month ended more than 60 days ago:

```
docker run -it --rm --net=host \
  jaegertracing/jaeger-es-index-cleaner:latest \
  60 \
  http://localhost:9200 \
  --index-date-layout=2006-01
```

Another alternative is to use [Elasticsearch Curator][curator].

[curator]: https://www.elastic.co/guide/en/elasticsearch/client/curator/current/about.html
