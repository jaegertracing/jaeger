WITH
    argMinIf((s.service_name, s.name), s.start_time, s.parent_span_id = '') AS root_span,
    sumMap([s.service_name], [toUInt64(1)], [toUInt64(s.status_code = 'Error')]) AS services,
    sumMap([s.id, s.parent_span_id], [toUInt64(1), 0], [toUInt64(0), 1]) AS span_id_counts
SELECT
    s.trace_id AS trace_id,
    root_span.1 AS root_service_name,
    root_span.2 AS root_operation_name,
    min(s.start_time) AS min_start_time,
    max(addNanoseconds(s.start_time, s.duration)) AS max_end_time,
    count() AS span_count,
    countIf(s.status_code = 'Error') AS error_span_count,
    arraySum(arrayMap((id, id_span_count, child_count) -> if(id_span_count = 0 AND id != '', child_count, 0), span_id_counts.1, span_id_counts.2, span_id_counts.3)) AS orphan_span_count,
    services.1 AS service_names,
    services.2 AS service_span_counts,
    services.3 AS service_error_span_counts
FROM
    spans s
WHERE (s.trace_id = ? AND s.start_time >= fromUnixTimestamp64Nano(?) AND s.start_time <= fromUnixTimestamp64Nano(?)) OR (s.trace_id = ?)
GROUP BY s.trace_id
