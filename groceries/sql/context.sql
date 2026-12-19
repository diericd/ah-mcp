-- Signal detail: drop a leading '<product name> <own id>' (and a short '(price)' after it), since
-- the line already carries the id, then keep the first sentence, at most 100 chars (70 for the
-- category/cuisine/general prose patterns).
CREATE TEMP TABLE sig0 AS
  SELECT scope, ref, signal, weight, replace(replace(detail, char(10), ' '), char(13), ' ') AS detail,
    CASE WHEN scope = 'product' THEN instr(detail, ref) END AS p
  FROM active_learning WHERE kind = 'preference' AND signal IN ('avoid','never_surprise','qty_pref','prefer');
CREATE TEMP TABLE sig1 AS
  SELECT *, CASE WHEN p BETWEEN 1 AND 60 AND instr(substr(detail, 1, p - 1), ':') = 0
      AND substr(detail, p + length(ref), 1) NOT GLOB '[0-9]' AND (p = 1 OR substr(detail, p - 1, 1) = ' ')
    THEN ltrim(substr(detail, p + length(ref)), ' :;,-') ELSE detail END AS d0
  FROM sig0;
CREATE TEMP TABLE sig AS
  SELECT scope, ref, signal, weight,
    substr(substr(d, 1, instr(d || '. ', '. ')), 1, CASE scope WHEN 'product' THEN 60 ELSE 60 END) AS detail
  FROM (SELECT *, CASE WHEN d0 LIKE '(%' AND instr(d0, ')') BETWEEN 2 AND 20
      THEN ltrim(substr(d0, instr(d0, ')') + 1), ' :;,-') ELSE d0 END AS d FROM sig1);
CREATE TEMP TABLE rr AS
  SELECT run_id FROM run WHERE status <> 'failed'
    AND run_id IN (SELECT run_id FROM meal UNION SELECT run_id FROM surprise)
  ORDER BY run_id DESC LIMIT 2;
SELECT '== config';
SELECT key || ': ' || substr(replace(COALESCE(value,''), char(10), ' '), 1, 160) FROM config ORDER BY key;
SELECT '== rules+facts (id kind scope/ref | signal | detail)';
SELECT COALESCE(group_concat(line, char(10)), '(none)') FROM (
  SELECT printf('%d %s %s/%s | %s | %s', learning_id, kind, scope, COALESCE(ref,'-'), signal,
    substr(substr(replace(detail, char(10), ' '), 1, instr(replace(detail, char(10), ' ') || '. ', '. ')),
      1, CASE kind WHEN 'rule' THEN 120 ELSE 70 END)) AS line
  FROM active_learning WHERE kind IN ('fact','rule') AND signal <> 'pantry'
    AND NOT (scope = 'product' AND kind = 'fact' AND (
      CAST(ref AS INTEGER) IN (SELECT product_id FROM slot_reject)
      OR CAST(ref AS INTEGER) IN (SELECT kit_product_id FROM kit_extra)))
  ORDER BY scope, ref, learning_id);
SELECT printf('(%d product facts covered by slot_reject/kit_extra hidden: groceries_query "SELECT learning_id, ref, detail FROM active_learning WHERE kind=''fact'' AND scope=''product''")', count(*))
  FROM active_learning WHERE scope = 'product' AND kind = 'fact' AND (
    CAST(ref AS INTEGER) IN (SELECT product_id FROM slot_reject)
    OR CAST(ref AS INTEGER) IN (SELECT kit_product_id FROM kit_extra)) HAVING count(*) > 0;
SELECT '== signals, per scope/signal (ref | w | 1st sentence; product avoid/never_surprise/prefer as id lists, reasons: groceries_query "SELECT ref, signal, detail FROM active_learning WHERE ref=''<id>''")';
SELECT line FROM (
  SELECT scope, signal, 0 AS o, '' AS r, printf('-- %s %s', scope, signal) AS line FROM sig GROUP BY scope, signal
  UNION ALL
  SELECT scope, signal, 1, '', 'ids: ' || group_concat(ref, ',') FROM sig
    WHERE scope = 'product' AND signal IN ('prefer','avoid','never_surprise') AND ref GLOB '[0-9]*' GROUP BY scope, signal
  UNION ALL
  SELECT scope, signal, 1, COALESCE(ref,''), printf('%s | %.2f | %s', COALESCE(NULLIF(ref,''),'-'), weight, detail)
    FROM sig WHERE NOT (scope = 'product' AND signal IN ('prefer','avoid','never_surprise') AND ref GLOB '[0-9]*'))
ORDER BY CASE scope WHEN 'product' THEN 0 WHEN 'category' THEN 1 WHEN 'cuisine' THEN 2 ELSE 3 END,
  CASE signal WHEN 'avoid' THEN 0 WHEN 'never_surprise' THEN 1 WHEN 'qty_pref' THEN 2 ELSE 3 END, o, r;
SELECT '== pantry (ref | detail | confirmed_at)';
SELECT COALESCE(group_concat(line, char(10)), '(none)') FROM (
  SELECT printf('%s | %s | %s%s', COALESCE(ref,'-'), substr(replace(detail, char(10), ' '), 1, 80), created_at,
    CASE WHEN created_at < strftime('%Y-%m-%d','now','-56 days') THEN ' STALE' ELSE '' END) AS line
  FROM active_learning WHERE signal = 'pantry' ORDER BY created_at DESC);
SELECT '== slot_reject skip (pid -> sub | kind xN | last)';
SELECT COALESCE(group_concat(line, char(10)), '(none)') FROM (
  SELECT printf('%d -> %s | %s x%d | %s', r.product_id, COALESCE(r.substitute_id,'-'), r.kind,
    r.reject_count, substr(r.last_seen,1,10)) AS line
  FROM slot_reject r WHERE {{.SKIP}} ORDER BY r.product_id);
SELECT '== kit_extra (kit: source veg | pid x qty)';
SELECT COALESCE(group_concat(line, char(10)), '(none)') FROM (
  SELECT printf('%d %s: %s veg=%s | %s', k.kit_product_id, substr(COALESCE(p.title,'?'),1,40), min(k.source),
    COALESCE(max(k.meal_is_vegetarian),'?'), group_concat(k.product_id || 'x' || k.qty, ' ')) AS line
  FROM kit_extra k LEFT JOIN product p ON p.product_id = k.kit_product_id
  GROUP BY k.kit_product_id ORDER BY k.kit_product_id);
SELECT '== last 2 runs (meal [cuisine] | pids; surprise)';
SELECT line FROM (
  SELECT r.run_id, 0 AS o, 0 AS i, printf('run %d %s %s %s', r.run_id, COALESCE(r.target_slot,'-'), r.mode, r.status) AS line
    FROM run r WHERE r.run_id IN (SELECT run_id FROM rr)
  UNION ALL
  SELECT m.run_id, 1, m.meal_id, printf('  meal %s [%s]%s | %s', m.title, COALESCE(m.cuisine,'-'),
      CASE WHEN m.is_vegetarian THEN ' veg' ELSE '' END,
      COALESCE((SELECT group_concat(mi.product_id, ',') FROM meal_ingredient mi
        WHERE mi.meal_id = m.meal_id AND mi.optional = 0 AND mi.product_id IS NOT NULL), '-'))
    FROM meal m WHERE m.run_id IN (SELECT run_id FROM rr)
  UNION ALL
  SELECT s.run_id, 2, s.surprise_id, printf('  surprise %d %s accepted=%s', s.product_id,
      substr(COALESCE(p.title,'?'),1,40), COALESCE(s.accepted,'?'))
    FROM surprise s LEFT JOIN product p USING(product_id) WHERE s.run_id IN (SELECT run_id FROM rr))
ORDER BY run_id DESC, o, i;
SELECT '== trend (run slot | removed added unavail | total vs avg6)';
SELECT COALESCE(group_concat(line, char(10)), '(no reconciled runs)') FROM (
  SELECT printf('%d %s | %d %d %d | %.2f vs %s', run_id, target_slot, removed, added, unavailable,
    total_price, COALESCE(avg6_total,'-')) AS line
  FROM (SELECT * FROM run_metric ORDER BY run_id DESC LIMIT 6) ORDER BY run_id);
SELECT printf('== hidden notes: %d active (read: groceries_query "SELECT learning_id, scope, ref, detail FROM active_learning WHERE signal=''note''")', count(*))
  FROM active_learning WHERE signal = 'note';
