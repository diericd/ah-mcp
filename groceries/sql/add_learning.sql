BEGIN;
CREATE TEMP TABLE pre AS SELECT COALESCE(max(learning_id),0) AS m FROM learning;
{{.INSERT}}
CREATE TEMP TABLE sup AS
  SELECT o.learning_id AS old_id, max(n.learning_id) AS new_id
  FROM learning_family n JOIN learning_family o
    ON n.family = o.family AND n.scope = o.scope AND CAST(n.ref AS TEXT) = CAST(o.ref AS TEXT)
   AND n.learning_id > o.learning_id
  WHERE n.learning_id > (SELECT m FROM pre) AND o.superseded_by IS NULL
  GROUP BY o.learning_id;
UPDATE learning SET superseded_by=(SELECT new_id FROM sup WHERE sup.old_id=learning.learning_id)
  WHERE learning_id IN (SELECT old_id FROM sup);
COMMIT;
SELECT printf('add-learning: %d %s/%s %s %s w=%g', learning_id, scope, COALESCE(ref,'-'), kind, signal, weight)
  FROM learning WHERE learning_id > (SELECT m FROM pre) ORDER BY learning_id;
SELECT printf('superseded: %d (%s) -> %d', sup.old_id, l.signal, sup.new_id)
  FROM sup JOIN learning l ON l.learning_id=sup.old_id ORDER BY sup.old_id;
