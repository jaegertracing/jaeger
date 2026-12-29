-- Despite its name, `end` holds the latest `start_time`, not the end of the trace
-- (start_time + duration). Nothing reads it as the extent of the trace; GetTraces
-- and FindTraces uses (start, end) to filter rows and prune partitions/granules by `start_time`.
CREATE MATERIALIZED VIEW IF NOT EXISTS trace_id_timestamps_mv
TO trace_id_timestamps{{ .LocalTableSuffix }}
AS
SELECT
    trace_id,
    min(start_time) AS start,
    max(start_time) AS end
FROM spans{{ .LocalTableSuffix }}
GROUP BY trace_id;
