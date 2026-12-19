CREATE TEMP TABLE o AS
  SELECT CAST(json_extract(e.value,'$.id') AS INTEGER) AS order_id,
         CASE WHEN json_extract(e.value,'$.date') GLOB '[0-9][0-9][0-9][0-9]-[0-1][0-9]-[0-3][0-9]'
              THEN json_extract(e.value,'$.date') END AS slot_date,
         json_extract(e.value,'$.date') AS raw_date,
         json_extract(e.value,'$.total_price') AS total_price,
         CASE WHEN json_extract(e.value,'$.status_code') = 99 THEN 'CANCELLED'
              WHEN json_extract(e.value,'$.status_code') = 60 THEN 'DELIVERED'
              WHEN json_extract(e.value,'$.status_code') = 10 THEN 'OPEN'
              WHEN json_extract(e.value,'$.cancelled') THEN 'CANCELLED'
              WHEN json_extract(e.value,'$.state') IN ('DELIVERED','CANCELLED') THEN json_extract(e.value,'$.state')
              WHEN json_type(e.value,'$.state') = 'text' THEN 'OPEN'
              WHEN json_extract(e.value,'$.delivered') THEN 'DELIVERED'
              WHEN json_type(e.value,'$.cancelled') = 'false' AND json_type(e.value,'$.delivered') = 'false' THEN 'OPEN'
              WHEN json_type(e.value,'$.cancelled') IS NOT NULL OR json_type(e.value,'$.delivered') IS NOT NULL THEN 'CLOSED'
         END AS status,
         COALESCE(json_array_length(e.value,'$.items'), 0) > 0 AS has_items,
         e.value AS v
  FROM {{.ELEMS}} e;
BEGIN;
INSERT INTO order_snapshot(order_id, slot_date, total_price, status, imported_at)
  SELECT order_id, slot_date, total_price, status, {{.NOW}} FROM o WHERE slot_date IS NOT NULL AND true
  ON CONFLICT(order_id) DO UPDATE SET slot_date=excluded.slot_date,
    total_price=COALESCE(excluded.total_price,total_price), status=COALESCE(excluded.status,status);
-- Orders that are CANCELLED here or in the stored snapshot.
CREATE TEMP TABLE cx AS
  SELECT order_id FROM o WHERE status='CANCELLED'
  UNION SELECT order_id FROM order_snapshot WHERE status='CANCELLED' AND order_id IN (SELECT order_id FROM o);
CREATE TEMP TABLE li AS
  SELECT o.order_id, CAST(json_extract(i.value,'$.product_id') AS INTEGER) AS product_id,
         json_extract(i.value,'$.quantity') AS quantity, json_extract(i.value,'$.name') AS name,
         json_extract(i.value,'$.price') AS price
  FROM o, json_each(o.v,'$.items') i WHERE o.has_items AND o.order_id NOT IN (SELECT order_id FROM cx);
DELETE FROM order_item WHERE order_id IN (SELECT order_id FROM li UNION SELECT order_id FROM cx);
INSERT INTO order_item(order_id, product_id, quantity)
  SELECT order_id, product_id, SUM(quantity) FROM li WHERE product_id > 0
  GROUP BY order_id, product_id HAVING SUM(quantity) > 0;
INSERT INTO product(product_id, title, last_price, last_seen)
  SELECT * FROM (
    SELECT li.product_id,
           COALESCE(max(li.name),(SELECT title FROM product p WHERE p.product_id=li.product_id)) AS title,
           max(li.price), max(s.slot_date)
    FROM li LEFT JOIN order_snapshot s ON s.order_id=li.order_id
    WHERE li.product_id > 0 GROUP BY li.product_id)
  WHERE title IS NOT NULL
  ON CONFLICT(product_id) DO UPDATE SET title=excluded.title,
    last_price=COALESCE(excluded.last_price,last_price),
    last_seen=CASE WHEN excluded.last_seen > COALESCE(last_seen,'') THEN excluded.last_seen ELSE last_seen END;
COMMIT;
SELECT printf('ingest: %d snapshot(s), %d line(s) in %d order(s), %d product id(s)',
  (SELECT count(*) FROM o WHERE slot_date IS NOT NULL),
  (SELECT count(*) FROM order_item WHERE order_id IN (SELECT order_id FROM li)),
  (SELECT count(DISTINCT order_id) FROM li),
  (SELECT count(DISTINCT product_id) FROM li WHERE product_id > 0));
SELECT printf('note: order %d is CANCELLED, its items were not stored (snapshot only)', order_id)
  FROM cx WHERE order_id IN (SELECT order_id FROM o WHERE has_items);
SELECT printf('note: order %d has an empty items array, existing lines kept', order_id)
  FROM o WHERE json_type(v,'$.items') = 'array' AND NOT has_items;
SELECT printf('warn: order %d has a non-ISO date %s, snapshot skipped', order_id, quote(raw_date))
  FROM o WHERE raw_date IS NOT NULL AND slot_date IS NULL;
SELECT printf('warn: order %d has items but no order_snapshot row; ingest ah_get_past_orders too', order_id)
  FROM (SELECT DISTINCT order_id FROM li) WHERE order_id NOT IN (SELECT order_id FROM order_snapshot);
SELECT printf('warn: product %d has no name and no product row', product_id)
  FROM li WHERE product_id > 0 AND name IS NULL AND product_id NOT IN (SELECT product_id FROM product) GROUP BY product_id;
