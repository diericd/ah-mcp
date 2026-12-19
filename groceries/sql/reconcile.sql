BEGIN;
UPDATE run SET order_id={{.OID}} WHERE run_id={{.RID}};
DELETE FROM final_item WHERE run_id={{.RID}};
INSERT INTO final_item(run_id, product_id, quantity) SELECT {{.RID}}, product_id, quantity FROM order_item WHERE order_id={{.OID}};
CREATE TEMP TABLE p AS
  SELECT product_id, SUM(quantity) AS q, min(COALESCE(is_available,1)) AS av,
    (SELECT source FROM proposed_item x WHERE x.run_id={{.RID}} AND x.product_id=pi.product_id
     ORDER BY CASE source WHEN 'user_prefill' THEN 0 WHEN 'requested' THEN 1 WHEN 'meal' THEN 2
       WHEN 'verspakket' THEN 3 WHEN 'extra' THEN 4 WHEN 'surprise' THEN 5 WHEN 'restock' THEN 6
       WHEN 'usual' THEN 7 ELSE 8 END LIMIT 1) AS src
  FROM proposed_item pi WHERE run_id={{.RID}} AND product_id IS NOT NULL GROUP BY product_id;
DELETE FROM run_diff WHERE run_id={{.RID}};
INSERT INTO run_diff(run_id, product_id, source, verdict, proposed_qty, final_qty)
  SELECT {{.RID}}, u.product_id, COALESCE(p.src, CASE WHEN pre.product_id IS NOT NULL THEN 'user_prefill' END),
    CASE
      WHEN pre.product_id IS NOT NULL OR p.src='user_prefill' THEN 'user_prefill'
      WHEN p.src='requested' THEN CASE WHEN f.product_id IS NOT NULL THEN 'requested_kept' ELSE 'requested_missing' END
      WHEN p.product_id IS NULL THEN 'added_by_david'
      WHEN f.product_id IS NULL AND (p.av=0 OR sr.product_id IS NOT NULL) THEN 'unavailable'
      WHEN f.product_id IS NULL THEN 'removed'
      WHEN f.quantity=p.q THEN 'kept'
      ELSE 'qty_changed'
    END, p.q, f.quantity
  FROM (SELECT product_id FROM p UNION SELECT product_id FROM final_item WHERE run_id={{.RID}}
        UNION SELECT product_id FROM preexisting_item WHERE run_id={{.RID}}) u
  LEFT JOIN p ON p.product_id=u.product_id
  LEFT JOIN final_item f ON f.run_id={{.RID}} AND f.product_id=u.product_id
  LEFT JOIN preexisting_item pre ON pre.run_id={{.RID}} AND pre.product_id=u.product_id
  LEFT JOIN slot_reject sr ON sr.product_id=u.product_id AND (sr.last_landed IS NULL OR sr.last_landed < sr.last_seen);
UPDATE meal SET chosen=(
  SELECT CASE WHEN count(*)=0 THEN NULL WHEN 2*sum(d.final_qty IS NOT NULL) >= count(*) THEN 1 ELSE 0 END
  FROM meal_ingredient mi LEFT JOIN run_diff d ON d.run_id={{.RID}} AND d.product_id=mi.product_id
  WHERE mi.meal_id=meal.meal_id AND mi.product_id IS NOT NULL AND mi.optional=0
    AND COALESCE(d.verdict,'') <> 'unavailable')
  WHERE run_id={{.RID}};
UPDATE surprise SET accepted=(
  SELECT CASE WHEN d.final_qty IS NOT NULL THEN 1 WHEN d.verdict='unavailable' THEN NULL ELSE 0 END
  FROM run_diff d WHERE d.run_id={{.RID}} AND d.product_id=surprise.product_id)
  WHERE run_id={{.RID}};
CREATE TEMP TABLE sc AS SELECT
  sum(verdict IN ('kept','qty_changed')) AS hit, sum(verdict='removed') AS miss FROM run_diff WHERE run_id={{.RID}};
UPDATE run SET status='reconciled',
  notes=CASE WHEN COALESCE(notes,'') LIKE '%ignored, no learning%' THEN notes
             ELSE COALESCE(notes||' | ','')||'ignored, no learning' END
  WHERE run_id={{.RID}} AND (SELECT 1.0*miss/(hit+miss) > 0.8 FROM sc WHERE hit+miss > 0);
UPDATE run SET status='reconciled' WHERE run_id={{.RID}};
CREATE TEMP TABLE dc AS SELECT decayed_at FROM run WHERE run_id={{.RID}};
UPDATE learning SET weight=weight*0.85
  WHERE kind='preference' AND signal <> 'pantry' AND (SELECT decayed_at FROM dc) IS NULL;
CREATE TEMP TABLE dn AS SELECT changes() AS n;
UPDATE run SET decayed_at={{.NOW}} WHERE run_id={{.RID}} AND decayed_at IS NULL;
COMMIT;
SELECT printf('reconcile: run %d -> order %d DELIVERED %s', {{.RID}}, {{.OID}}, (SELECT slot_date FROM order_snapshot WHERE order_id={{.OID}}));
SELECT printf('verdicts: %s', group_concat(verdict||' '||n, ' | ')) FROM
  (SELECT verdict, count(*) n FROM run_diff WHERE run_id={{.RID}} GROUP BY verdict ORDER BY verdict);
SELECT printf('hit rate: %d/%d = %.2f (kept+qty_changed over kept+qty_changed+removed)', hit, hit+miss, 1.0*hit/(hit+miss))
  FROM sc WHERE hit+miss > 0;
SELECT printf('metric: removed %d, added_by_david %d, total %.2f vs avg6 %s', removed, added, total_price, COALESCE(avg6_total,'-'))
  FROM run_metric WHERE run_id={{.RID}};
SELECT 'SAFETY VALVE: removed > 80% of scored proposals; write NO learning' FROM sc WHERE hit+miss > 0 AND 1.0*miss/(hit+miss) > 0.8;
SELECT printf('%-18s %8d %-11s %3s -> %-3s %s', d.verdict, d.product_id, COALESCE(d.source,'-'),
    COALESCE(d.proposed_qty,'-'), COALESCE(d.final_qty,'-'), COALESCE(pr.title,'?'))
  FROM run_diff d LEFT JOIN product pr USING(product_id)
  WHERE d.run_id={{.RID}} AND d.verdict NOT IN ('kept','user_prefill')
  ORDER BY CASE d.verdict WHEN 'removed' THEN 0 WHEN 'qty_changed' THEN 1 WHEN 'added_by_david' THEN 2
    WHEN 'unavailable' THEN 3 WHEN 'requested_missing' THEN 4 ELSE 5 END, d.source, d.product_id;
SELECT printf('meal %d chosen=%s %s', meal_id, COALESCE(chosen,'NULL'), title) FROM meal WHERE run_id={{.RID}} ORDER BY meal_id;
SELECT printf('surprise %d pid %d accepted=%s', surprise_id, product_id, COALESCE(accepted,'NULL')) FROM surprise WHERE run_id={{.RID}} ORDER BY surprise_id;
SELECT printf('not_delivered? candidates (agent decides on slot-reject): %s', group_concat(product_id, ','))
  FROM run_diff WHERE run_id={{.RID}} AND verdict='requested_missing' HAVING count(*) > 0;
SELECT CASE WHEN (SELECT decayed_at FROM dc) IS NULL THEN printf('decay: x0.85 on %d preference row(s)', (SELECT n FROM dn))
  ELSE printf('decay: already applied at %s, skipped', (SELECT decayed_at FROM dc)) END;
