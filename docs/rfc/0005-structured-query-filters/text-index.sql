SELECT version();

-- a, b, c: hoisted columns, declared as Jaeger declares one: each copies key k of the group src,
-- and is NULL in a row whose src has no such key.
-- m, mv, r: map layout; r has no index. n, p: nested layout.
-- e: events in the map layout. en: events in the nested layout.
-- ClickHouse refuses a second text index on one expression (T10), so each index on a column itself
-- has its own column. Indexes on different expressions of one column share the column.
CREATE TABLE t (
  id UInt64,
  src Map(String, String),
  a  Nullable(String) MATERIALIZED if(mapContains(src, 'k'), src['k'], NULL) CODEC(ZSTD(1)),
  b  Nullable(String) MATERIALIZED if(mapContains(src, 'k'), src['k'], NULL) CODEC(ZSTD(1)),
  c  Nullable(String) MATERIALIZED if(mapContains(src, 'k'), src['k'], NULL) CODEC(ZSTD(1)),
  r  Map(String, String),
  m  Map(String, String),
  mv Map(String, String),
  n  Nested(key String, value String),
  p  Nested(key String, value String),
  e  Array(Tuple(name String, m Map(String, String))),
  en Array(Tuple(name String, attrs Nested(key String, value String))),
  INDEX a_lower  lower(a)                                          TYPE text(tokenizer = 'splitByNonAlpha'),
  INDEX a_tokens tokens(lower(assumeNotNull(a)))                   TYPE text(tokenizer = 'array'),
  INDEX b_plain  b                                                 TYPE text(tokenizer = 'splitByNonAlpha'),
  INDEX c_pre    c                                                 TYPE text(tokenizer = 'splitByNonAlpha', preprocessor = lower(c)),
  INDEX m_key    lower(m['k'])                                     TYPE text(tokenizer = 'splitByNonAlpha'),
  INDEX mv_vals  mapValues(mv)                                     TYPE text(tokenizer = 'splitByNonAlpha'),
  INDEX mv_lower arrayMap(x -> lower(x), mapValues(mv))            TYPE text(tokenizer = 'splitByNonAlpha'),
  INDEX n_vals   n.value                                           TYPE text(tokenizer = 'splitByNonAlpha'),
  INDEX n_lower  arrayMap(x -> lower(x), n.value)                  TYPE text(tokenizer = 'splitByNonAlpha'),
  INDEX p_pre    p.value                                           TYPE text(tokenizer = 'splitByNonAlpha', preprocessor = lower(p.value)),
  INDEX e_lower  arrayMap(x -> lower(tupleElement(x, 'm')['k']), e) TYPE text(tokenizer = 'splitByNonAlpha'),
  INDEX en_lower arrayFlatten(arrayMap(x -> arrayMap(v -> lower(v), tupleElement(x, 'attrs').value), en)) TYPE text(tokenizer = 'splitByNonAlpha')
) ENGINE = MergeTree ORDER BY id SETTINGS index_granularity = 100;

-- 10,000 rows in 100 granules. Three rows of one granule hold both searched words: row 5000 in
-- the searched order, row 5002 in the opposite order, and row 5003 in the searched order with two
-- spaces between them. fulltext matches the three rows, and phrase matches rows 5000 and 5003.
-- In every third row src has no key k, so a, b and c are NULL there.
INSERT INTO t (id, src, r, m, mv, n.key, n.value, p.key, p.value, e, en)
SELECT number, if(number % 3 = 0, map(), map('k', s)), map('k', s), map('k', s), map('k', s), ['k'], [s], ['k'], [s], [('x', map('k', s))], [('x', [('k', s)])]
FROM (
  SELECT number,
    multiIf(number = 5000, 'Alpha Beta gamma', number = 5002, 'beta alpha', number = 5003, 'alpha  beta', concat('word', toString(number))) AS s
  FROM numbers(10000)
);
OPTIMIZE TABLE t FINAL;

SELECT 'T1a fulltext, hoisted column, index on lower(a)';
SELECT 'count', count() FROM t WHERE a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta']);
SELECT 'T1b fulltext, hoisted column, the condition of T1a joined by AND with another condition';
SELECT 'count', count() FROM t WHERE id % 2 = 0 AND (a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta']));
EXPLAIN indexes = 1 SELECT count() FROM t WHERE id % 2 = 0 AND (a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta']));
SELECT 'T1c fulltext, hoisted column OR map key, index on lower(a), no index on r';
SELECT 'count', count() FROM t WHERE (a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta'])) OR (mapContains(r, 'k') AND hasAllTokens(lower(r['k']), ['alpha', 'beta']));
EXPLAIN indexes = 1 SELECT count() FROM t WHERE (a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta'])) OR (mapContains(r, 'k') AND hasAllTokens(lower(r['k']), ['alpha', 'beta']));
SELECT 'T1d fulltext, hoisted column OR map key, indexes on lower(a) and on lower(m[k])';
SELECT 'count', count() FROM t WHERE (a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta'])) OR (mapContains(m, 'k') AND hasAllTokens(lower(m['k']), ['alpha', 'beta']));
EXPLAIN indexes = 1 SELECT count() FROM t WHERE (a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta'])) OR (mapContains(m, 'k') AND hasAllTokens(lower(m['k']), ['alpha', 'beta']));

-- g has the hoisted column and the index of T1a. Every row of one granule, rows 5000 to 5099,
-- holds the searched words, and no other row does. A plan that took the rows of NOT from the
-- index could leave that granule out. 10,000 rows in 100 granules.
CREATE TABLE g (
  id UInt64,
  src Map(String, String),
  a  Nullable(String) MATERIALIZED if(mapContains(src, 'k'), src['k'], NULL) CODEC(ZSTD(1)),
  INDEX a_lower lower(a) TYPE text(tokenizer = 'splitByNonAlpha')
) ENGINE = MergeTree ORDER BY id SETTINGS index_granularity = 100;
INSERT INTO g (id, src)
SELECT number, multiIf(intDiv(number, 100) = 50, map('k', 'Alpha Beta gamma'), number % 3 = 0, map(), map('k', concat('word', toString(number))))
FROM numbers(10000);
OPTIMIZE TABLE g FINAL;

SELECT 'T1e fulltext, hoisted column, the condition of T1a under NOT, one granule holds only matching rows';
SELECT 'count', count() FROM g WHERE NOT (a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta']));
EXPLAIN indexes = 1 SELECT count() FROM g WHERE NOT (a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta']));
SELECT 'T1f control: the condition of T1a without NOT, on the table of T1e';
SELECT 'count', count() FROM g WHERE a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM g WHERE a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta']);
SELECT 'T1g fulltext, hoisted column, the condition of T1a joined by OR with a condition on the primary key';
SELECT 'count', count() FROM t WHERE (a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta'])) OR id = 7;
EXPLAIN indexes = 1 SELECT count() FROM t WHERE (a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta'])) OR id = 7;

SELECT 'T2a fulltext, hoisted column, index on b';
SELECT 'count', count() FROM t WHERE b IS NOT NULL AND hasAllTokens(lower(b), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE b IS NOT NULL AND hasAllTokens(lower(b), ['alpha', 'beta']);
SELECT 'T2b fulltext, hoisted column, index on c with preprocessor lower(c)';
SELECT 'count', count() FROM t WHERE c IS NOT NULL AND hasAllTokens(lower(c), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE c IS NOT NULL AND hasAllTokens(lower(c), ['alpha', 'beta']);
SELECT 'T2c control, not emitted: hasAllTokens(c, ...) without lower, same index';
SELECT 'count', count() FROM t WHERE c IS NOT NULL AND hasAllTokens(c, ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE c IS NOT NULL AND hasAllTokens(c, ['alpha', 'beta']);

SELECT 'T3 fulltext, map key, index on lower(m[k])';
SELECT 'count', count() FROM t WHERE mapContains(m, 'k') AND hasAllTokens(lower(m['k']), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE mapContains(m, 'k') AND hasAllTokens(lower(m['k']), ['alpha', 'beta']);

SELECT 'T4 fulltext, map key, indexes on mapValues(mv) and on its lowercased values';
SELECT 'count', count() FROM t WHERE mapContains(mv, 'k') AND hasAllTokens(lower(mv['k']), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE mapContains(mv, 'k') AND hasAllTokens(lower(mv['k']), ['alpha', 'beta']);

SELECT 'T5a fulltext, nested layout, indexes on n.value and on its lowercased values';
SELECT 'count', count() FROM t WHERE arrayExists((key, value) -> key = 'k' AND hasAllTokens(lower(value), ['alpha', 'beta']), n.key, n.value);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE arrayExists((key, value) -> key = 'k' AND hasAllTokens(lower(value), ['alpha', 'beta']), n.key, n.value);
SELECT 'T5b fulltext, nested layout, index on p.value with preprocessor lower(p.value)';
SELECT 'count', count() FROM t WHERE arrayExists((key, value) -> key = 'k' AND hasAllTokens(lower(value), ['alpha', 'beta']), p.key, p.value);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE arrayExists((key, value) -> key = 'k' AND hasAllTokens(lower(value), ['alpha', 'beta']), p.key, p.value);
SELECT 'T5c fulltext, event attribute, map layout, index on the lowercased value of the key in every event';
SELECT 'count', count() FROM t WHERE arrayExists(x -> mapContains(x.m, 'k') AND hasAllTokens(lower(x.m['k']), ['alpha', 'beta']), e);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE arrayExists(x -> mapContains(x.m, 'k') AND hasAllTokens(lower(x.m['k']), ['alpha', 'beta']), e);
SELECT 'T5d fulltext, event attribute, nested layout, index on the lowercased values of every event';
SELECT 'count', count() FROM t WHERE arrayExists(x -> arrayExists((key, value) -> key = 'k' AND hasAllTokens(lower(value), ['alpha', 'beta']), x.attrs.key, x.attrs.value), en);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE arrayExists(x -> arrayExists((key, value) -> key = 'k' AND hasAllTokens(lower(value), ['alpha', 'beta']), x.attrs.key, x.attrs.value), en);
SELECT 'T5e control, not emitted: hasAllTokens on the indexed array expression of n';
SELECT 'count', count() FROM t WHERE hasAllTokens(arrayMap(x -> lower(x), n.value), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE hasAllTokens(arrayMap(x -> lower(x), n.value), ['alpha', 'beta']);
SELECT 'T5f control, not emitted: hasAllTokens on the indexed array expression of en';
SELECT 'count', count() FROM t WHERE hasAllTokens(arrayFlatten(arrayMap(x -> arrayMap(v -> lower(v), tupleElement(x, 'attrs').value), en)), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE hasAllTokens(arrayFlatten(arrayMap(x -> arrayMap(v -> lower(v), tupleElement(x, 'attrs').value), en)), ['alpha', 'beta']);
SELECT 'T5g control, not emitted: hasAllTokens on an array whose two values hold one searched word each';
SELECT hasAllTokens(['alpha one', 'beta two'], ['alpha', 'beta']);

SELECT 'T6a phrase, hoisted column, indexes on lower(a) and on tokens(lower(assumeNotNull(a)))';
SELECT 'count', count() FROM t WHERE a IS NOT NULL AND hasSubstr(tokens(lower(assumeNotNull(a))), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE a IS NOT NULL AND hasSubstr(tokens(lower(assumeNotNull(a))), ['alpha', 'beta']);
SELECT 'T6b phrase, map key, index on lower(m[k])';
SELECT 'count', count() FROM t WHERE mapContains(m, 'k') AND hasSubstr(tokens(lower(assumeNotNull(m['k']))), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE mapContains(m, 'k') AND hasSubstr(tokens(lower(assumeNotNull(m['k']))), ['alpha', 'beta']);
SELECT 'T6c phrase, nested layout, indexes of T5a';
SELECT 'count', count() FROM t WHERE arrayExists((key, value) -> key = 'k' AND hasSubstr(tokens(lower(assumeNotNull(value))), ['alpha', 'beta']), n.key, n.value);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE arrayExists((key, value) -> key = 'k' AND hasSubstr(tokens(lower(assumeNotNull(value))), ['alpha', 'beta']), n.key, n.value);
SELECT 'T6d phrase, event attribute, map layout, index of T5c';
SELECT 'count', count() FROM t WHERE arrayExists(x -> mapContains(x.m, 'k') AND hasSubstr(tokens(lower(assumeNotNull(x.m['k']))), ['alpha', 'beta']), e);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE arrayExists(x -> mapContains(x.m, 'k') AND hasSubstr(tokens(lower(assumeNotNull(x.m['k']))), ['alpha', 'beta']), e);
SELECT 'T6e phrase, event attribute, nested layout, index of T5d';
SELECT 'count', count() FROM t WHERE arrayExists(x -> arrayExists((key, value) -> key = 'k' AND hasSubstr(tokens(lower(assumeNotNull(value))), ['alpha', 'beta']), x.attrs.key, x.attrs.value), en);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE arrayExists(x -> arrayExists((key, value) -> key = 'k' AND hasSubstr(tokens(lower(assumeNotNull(value))), ['alpha', 'beta']), x.attrs.key, x.attrs.value), en);
SELECT 'T6f the phrase condition of T6a joined by AND with the fulltext condition of T1a';
SELECT 'count', count() FROM t WHERE a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta']) AND hasSubstr(tokens(lower(assumeNotNull(a))), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM t WHERE a IS NOT NULL AND hasAllTokens(lower(a), ['alpha', 'beta']) AND hasSubstr(tokens(lower(assumeNotNull(a))), ['alpha', 'beta']);

SELECT 'T7 text index on a Nullable(String) expression: type of the indexed expression, then the index as stored';
SELECT toTypeName(lower(a)) FROM t LIMIT 1;
SELECT name, expr, type_full FROM system.data_skipping_indices WHERE table = 't' AND name = 'a_lower';

-- s, v and u are hoisted columns that hold the same values: each copies key k of the group src.
-- Row 5000 joins two of the searched words with a hyphen. The indexes on lower(s) and lower(v)
-- differ in the tokenizer only, and u has no index. 10,000 rows in 100 granules.
CREATE TABLE w (
  id UInt64,
  src Map(String, String),
  s  Nullable(String) MATERIALIZED if(mapContains(src, 'k'), src['k'], NULL) CODEC(ZSTD(1)),
  v  Nullable(String) MATERIALIZED if(mapContains(src, 'k'), src['k'], NULL) CODEC(ZSTD(1)),
  u  Nullable(String) MATERIALIZED if(mapContains(src, 'k'), src['k'], NULL) CODEC(ZSTD(1)),
  INDEX s_string lower(s) TYPE text(tokenizer = 'splitByString'),
  INDEX v_alpha  lower(v) TYPE text(tokenizer = 'splitByNonAlpha')
) ENGINE = MergeTree ORDER BY id SETTINGS index_granularity = 100;
INSERT INTO w (id, src)
SELECT number, map('k', if(number = 5000, 'Alpha-Beta gamma', concat('word', toString(number)))) FROM numbers(10000);
OPTIMIZE TABLE w FINAL;

SELECT 'T8a fulltext, hoisted column, index on lower(s) with tokenizer splitByString';
SELECT 'count', count() FROM w WHERE s IS NOT NULL AND hasAllTokens(lower(s), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM w WHERE s IS NOT NULL AND hasAllTokens(lower(s), ['alpha', 'beta']);
SELECT 'T8b fulltext, hoisted column, same values, index on lower(v) with tokenizer splitByNonAlpha';
SELECT 'count', count() FROM w WHERE v IS NOT NULL AND hasAllTokens(lower(v), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM w WHERE v IS NOT NULL AND hasAllTokens(lower(v), ['alpha', 'beta']);
SELECT 'T8c fulltext, hoisted column, same values, no index';
SELECT 'count', count() FROM w WHERE u IS NOT NULL AND hasAllTokens(lower(u), ['alpha', 'beta']);
EXPLAIN indexes = 1 SELECT count() FROM w WHERE u IS NOT NULL AND hasAllTokens(lower(u), ['alpha', 'beta']);
SELECT 'T8d the word alpha-beta, index on lower(s) with tokenizer splitByString';
SELECT 'count', count() FROM w WHERE s IS NOT NULL AND hasAllTokens(lower(s), ['alpha-beta']);
EXPLAIN indexes = 1 SELECT count() FROM w WHERE s IS NOT NULL AND hasAllTokens(lower(s), ['alpha-beta']);
SELECT 'T8e the word alpha-beta, same values, no index';
SELECT 'count', count() FROM w WHERE u IS NOT NULL AND hasAllTokens(lower(u), ['alpha-beta']);
EXPLAIN indexes = 1 SELECT count() FROM w WHERE u IS NOT NULL AND hasAllTokens(lower(u), ['alpha-beta']);
