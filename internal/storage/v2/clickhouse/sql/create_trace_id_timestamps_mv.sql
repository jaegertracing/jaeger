CREATE MATERIALIZED VIEW IF NOT EXISTS trace_id_timestamps_mv
TO trace_id_timestamps{{ .LocalTableSuffix }}
AS
SELECT
    trace_id,
    min(start_time) AS start,
    max(fromUnixTimestamp64Nano(toUnixTimestamp64Nano(start_time) + if(duration < 0 OR toUnixTimestamp64Nano(start_time) > toInt64(9223372036854775807) - duration, 0, {{ if gt .TTLSeconds 0 }}if(toUnixTimestamp64Nano(start_time) > toInt64(9223372036854775807) - duration - toInt64({{ .TTLSeconds }}) * toInt64(1000000000), greatest(0, toInt64(9223372036854775807) - toInt64({{ .TTLSeconds }}) * toInt64(1000000000) - toUnixTimestamp64Nano(start_time)), duration){{ else }}duration{{ end }}))) AS end
FROM spans{{ .LocalTableSuffix }}
GROUP BY trace_id;
