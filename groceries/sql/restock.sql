CREATE TEMP TABLE b AS
  SELECT oi.product_id AS pid, s.slot_date AS d, sum(oi.quantity) AS q
  FROM order_item oi JOIN order_snapshot s USING(order_id)
  WHERE s.status='DELIVERED' AND s.slot_date <= '{{.T}}' GROUP BY 1, 2;
CREATE TEMP TABLE g AS
  SELECT pid, gap, row_number() OVER (PARTITION BY pid ORDER BY gap) AS r, count(*) OVER (PARTITION BY pid) AS n
  FROM (SELECT pid, julianday(d) - julianday(lag(d) OVER (PARTITION BY pid ORDER BY d)) AS gap FROM b)
  WHERE gap IS NOT NULL;
CREATE TEMP TABLE st AS
  SELECT pid, avg(CASE WHEN r IN ((n+1)/2, (n+2)/2) THEN gap END) AS med,
    max(CASE WHEN r = (n+3)/4 THEN gap END) AS q1, max(CASE WHEN r = (3*n+3)/4 THEN gap END) AS q3
  FROM g GROUP BY pid;
CREATE TEMP TABLE m AS
  SELECT b.pid AS product_id, count(*) AS buys, st.med, st.q1, st.q3,
    max(1, (sum(b.q) + count(*)/2) / count(*)) AS qty,
    max(b.d) AS last_bought, date(julianday(max(b.d)) + st.med) AS next_due,
    CASE WHEN count(*) >= 6 AND st.med > 0 AND (st.q3 - st.q1) / st.med < 0.3 THEN 'high'
         WHEN count(*) >= 3 THEN 'med' ELSE 'low' END AS confidence,
    julianday('{{.T}}') - julianday(max(b.d)) > 3 * st.med AS dormant
  FROM b JOIN st ON st.pid = b.pid GROUP BY b.pid;
CREATE TEMP TABLE x AS
  SELECT CAST(ref AS INTEGER) AS pid, group_concat(DISTINCT signal) AS why FROM active_learning
    WHERE scope='product' AND signal IN ('avoid','never_surprise') GROUP BY 1
  UNION ALL SELECT CAST(ref AS INTEGER), 'no_restock' FROM active_learning
    WHERE scope='product' AND signal='note' AND instr(lower(detail), 'no restock') > 0
  UNION ALL SELECT r.product_id, 'slot_reject' FROM slot_reject r WHERE {{.SKIP}};
CREATE TEMP TABLE c AS
  SELECT m.*, (SELECT group_concat(why) FROM x WHERE x.pid = m.product_id) AS blocked,
    m.confidence IN ('med','high') AND NOT m.dormant AND m.next_due <= date('{{.T}}','+2 days') AS due
  FROM m;
-- Newest active product qty_pref; n is set only when its detail holds the structured
-- 'prefer qty <N>' (what reconcile writes) with a plain integer N in 1..20, else it stays a hint.
CREATE TEMP TABLE q AS
  SELECT pid, learning_id, ref, detail,
    CASE WHEN r GLOB '[1-9]*' AND CAST(r AS INTEGER) <= 20
      AND substr(r, length(CAST(r AS INTEGER)) + 1, 1) NOT GLOB '[0-9]'
      AND substr(r, length(CAST(r AS INTEGER)) + 1, 2) NOT GLOB '.[0-9]'
      AND substr(r, length(CAST(r AS INTEGER)) + 1, 2) NOT GLOB ',[0-9]'
    THEN CAST(r AS INTEGER) END AS n
  FROM (SELECT CAST(a.ref AS INTEGER) AS pid, a.learning_id, a.ref, a.detail,
      CASE WHEN instr(lower(a.detail), 'prefer qty ') > 0
        THEN substr(a.detail, instr(lower(a.detail), 'prefer qty ') + 11) END AS r,
      row_number() OVER (PARTITION BY CAST(a.ref AS INTEGER) ORDER BY a.learning_id DESC) AS rn
    FROM active_learning a WHERE a.scope = 'product' AND a.signal = 'qty_pref')
  WHERE rn = 1;
BEGIN;
{{.UPD}}
COMMIT;
SELECT printf('restock: target %s | model %d products (high %d, med %d, low %d) | due %d, blocked %d, proposing %d (cap 8)',
  '{{.T}}', count(*), sum(confidence='high'), sum(confidence='med'), sum(confidence='low'),
  sum(due), sum(due AND blocked IS NOT NULL), min(8, sum(due AND blocked IS NULL))) FROM c;
SELECT printf('propose %d qty %d %s due %s | every ~%dd, last %s | %s%s', c.product_id, COALESCE(q.n, c.qty),
    c.confidence, c.next_due, CAST(round(c.med) AS INTEGER), c.last_bought, COALESCE(p.title,'?'),
    CASE WHEN q.n IS NOT NULL THEN printf(' | qty from qty_pref %d (model %d)', q.learning_id, c.qty)
      ELSE COALESCE(' | qty_pref: ' || substr(ltrim(CASE WHEN instr(q.detail, q.ref) BETWEEN 1 AND 60
        THEN substr(q.detail, instr(q.detail, q.ref) + length(q.ref)) ELSE q.detail END, ' :;,-'), 1, 60), '') END)
  FROM c LEFT JOIN product p USING(product_id) LEFT JOIN q ON q.pid = c.product_id
  WHERE c.due AND c.blocked IS NULL
  ORDER BY c.confidence='high' DESC, (julianday('{{.T}}') - julianday(c.next_due)) / c.med, c.buys DESC, c.product_id LIMIT 8;
SELECT printf('still buying? %d %s (every ~%dd, last %s, %d buys)', c.product_id, COALESCE(p.title,'?'),
    CAST(round(c.med) AS INTEGER), c.last_bought, c.buys)
  FROM c LEFT JOIN product p USING(product_id)
  WHERE c.dormant AND c.confidence IN ('med','high') AND c.blocked IS NULL
  ORDER BY c.last_bought DESC, c.product_id;
SELECT 'blocked (due, not proposed): ' || group_concat(product_id || ' ' || blocked, ', ')
  FROM (SELECT product_id, blocked FROM c WHERE due AND blocked IS NOT NULL ORDER BY product_id) HAVING count(*) > 0;
