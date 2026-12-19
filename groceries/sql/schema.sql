-- Weekly grocery agent — local memory. Driven by the `groceries` skill via db.sh.
-- All inserts come in as JSON (see db.sh `ins`) so product titles never touch SQL strings.
-- Idempotent: safe to re-run.
-- Upgrades: CREATE ... IF NOT EXISTS only adds new tables. Columns added to an existing table
-- must ALSO get a guarded ALTER in db.sh migrate() (pragma table_info check), because this file
-- never alters a table that already exists. db.sh init backs the DB up to logs/ first.
-- Timestamps: UTC ISO 'YYYY-MM-DDTHH:MM:SSZ', filled in SQL (DEFAULT, db.sh start-run/finish-run,
-- db.sh ins for learning.created_at). Never hand-type them.

PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;

-- Key/value config + seeded preferences (budget cap, veg ratio, brand pref,
-- notification channel, pinned always-buys as a JSON array, etc.).
CREATE TABLE IF NOT EXISTS config (
  key   TEXT PRIMARY KEY,
  value TEXT
);

-- One row per weekly agent execution. Create with `db.sh start-run <mode> <slot>`,
-- close with `db.sh finish-run <run_id>`.
CREATE TABLE IF NOT EXISTS run (
  run_id       INTEGER PRIMARY KEY AUTOINCREMENT,
  started_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  finished_at  TEXT,
  season_month INTEGER,                                  -- 1..12, BE season basis used
  target_slot  TEXT,                                     -- delivery slot date this run targets (YYYY-MM-DD)
  mode         TEXT NOT NULL DEFAULT 'manual',           -- manual | auto | dry
  status       TEXT NOT NULL DEFAULT 'proposed',         -- proposed | reconciled | failed
  auth_ok      INTEGER NOT NULL DEFAULT 1,
  notes        TEXT,
  order_id     INTEGER,                                  -- AH order this run fills (migrated); reconcile joins order_snapshot on it
  decayed_at   TEXT                                      -- set by db.sh reconcile when it decayed learnings (migrated; once per run)
);

-- Denormalised product cache so diffs/restock can label without re-fetching.
-- `db.sh ins product` upserts: a missing or null field keeps the stored value.
CREATE TABLE IF NOT EXISTS product (
  product_id     INTEGER PRIMARY KEY,
  title          TEXT NOT NULL,
  brand          TEXT,
  category       TEXT,
  sub_category   TEXT,
  unit_size      TEXT,
  nutri_score    TEXT,
  property_icons TEXT,                                   -- JSON array, e.g. ["vegan","bio"]
  is_vegetarian  INTEGER,                                -- derived; NULL = unknown
  last_price     REAL,
  last_seen      TEXT
);

-- Delivered-order history pulled from AH — the cadence source of truth.
-- Filled by `db.sh ingest` from ah_get_past_orders (snapshot) + ah_get_order_details (order_item).
CREATE TABLE IF NOT EXISTS order_snapshot (
  order_id    INTEGER PRIMARY KEY,
  slot_date   TEXT NOT NULL,                             -- delivery.slot.date (YYYY-MM-DD)
  total_price REAL,
  status      TEXT,                                      -- DELIVERED | CANCELLED | OPEN (both flags false) | CLOSED | EMPTY (legacy)
  imported_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS order_item (
  order_id   INTEGER NOT NULL,
  product_id INTEGER NOT NULL,
  quantity   INTEGER NOT NULL,
  PRIMARY KEY (order_id, product_id)
);
CREATE INDEX IF NOT EXISTS idx_order_item_product ON order_item(product_id);

-- Derived restock model (recomputed each run from order_item, materialised).
CREATE TABLE IF NOT EXISTS restock_model (
  product_id        INTEGER PRIMARY KEY,
  order_count       INTEGER NOT NULL,
  median_interval_d REAL,
  typical_qty       INTEGER NOT NULL,
  last_bought       TEXT NOT NULL,
  next_due          TEXT,
  confidence        TEXT NOT NULL,                       -- high | med | low
  updated_at        TEXT NOT NULL
);

-- Everything PROPOSED this run, with provenance.
CREATE TABLE IF NOT EXISTS proposed_item (
  run_id       INTEGER NOT NULL,
  product_id   INTEGER,                                  -- NULL only for free-text fallback
  free_text    TEXT,
  quantity     INTEGER NOT NULL,
  source       TEXT NOT NULL,                            -- usual|restock|meal|verspakket|extra|surprise|
                                                         -- requested (the user asked this run)|list (from shopping list)|
                                                         -- user_prefill (already in the cart at reopen, kept)
  source_ref   INTEGER,                                  -- meal_id / surprise_id / parent rowid
  reason       TEXT,
  is_available INTEGER,
  PRIMARY KEY (run_id, product_id, source)
);
CREATE INDEX IF NOT EXISTS idx_proposed_run ON proposed_item(run_id);

-- What the user actually had in the order after checkout (for reconciliation; db.sh reconcile copies
-- the delivered order_item lines here).
CREATE TABLE IF NOT EXISTS final_item (
  run_id     INTEGER NOT NULL,
  product_id INTEGER NOT NULL,
  quantity   INTEGER NOT NULL,
  PRIMARY KEY (run_id, product_id)
);

-- Per-run diff: the core learning signal.
CREATE TABLE IF NOT EXISTS run_diff (
  run_id       INTEGER NOT NULL,
  product_id   INTEGER NOT NULL,
  source       TEXT,                                     -- source as proposed (NULL = added by the user)
  verdict      TEXT NOT NULL,                            -- kept|removed|qty_changed|added_by_david|unavailable|
                                                         -- requested_kept|requested_missing|user_prefill (db.sh reconcile;
                                                         -- only kept/qty_changed/removed are scored)
  proposed_qty INTEGER,
  final_qty    INTEGER,
  PRIMARY KEY (run_id, product_id)
);

-- Meal suggestions.
CREATE TABLE IF NOT EXISTS meal (
  meal_id       INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id        INTEGER NOT NULL,
  title         TEXT NOT NULL,
  cuisine       TEXT,                                    -- thai|japanese|korean|indian|...
  is_vegetarian INTEGER NOT NULL DEFAULT 0,
  servings      INTEGER NOT NULL DEFAULT 3,
  est_minutes   INTEGER,
  season_tag    TEXT,                                    -- in-season hero ingredient
  chosen        INTEGER,                                 -- NULL until reconcile
  cooked        INTEGER,                                 -- NULL until feedback
  feedback      TEXT
);

CREATE TABLE IF NOT EXISTS meal_ingredient (
  meal_id    INTEGER NOT NULL,
  raw_name   TEXT NOT NULL,                              -- ingredient as the recipe names it
  product_id INTEGER,                                    -- mapped AH product (NULL if unmatched)
  quantity   INTEGER NOT NULL DEFAULT 1,                 -- units for 3 servings
  optional   INTEGER NOT NULL DEFAULT 0,                 -- pantry staple
  matched    INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (meal_id, raw_name)
);

-- Surprises.
CREATE TABLE IF NOT EXISTS surprise (
  surprise_id INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id      INTEGER NOT NULL,
  product_id  INTEGER NOT NULL,
  reason      TEXT,
  accepted    INTEGER,                                   -- NULL until reconcile
  liked       INTEGER                                    -- NULL until explicit feedback
);

-- Free-form-but-structured learnings the model reads each run.
-- kind: fact (true until contradicted, e.g. "kit 598672 has no steak"), rule (standing household
--   rule), preference (taste/qty, the only kind that decays). kind and superseded_by are migrated.
-- superseded_by: learning_id of the newer row that replaces this one; NULL = current.
-- Pantry (voorraad) lives here too, no separate table: signal='pantry', kind='fact',
--   scope='product' with ref=product_id, or scope='general' with ref=<ingredient name>;
--   detail = what the user confirmed. Not decayed; treat as expired ~8 weeks after created_at.
--   Keep signal='avoid' for real dislikes, not for "already in stock".
-- created_at: omit it in `db.sh ins learning`; it is stamped in SQL.
CREATE TABLE IF NOT EXISTS learning (
  learning_id INTEGER PRIMARY KEY AUTOINCREMENT,
  created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  run_id      INTEGER,
  scope       TEXT NOT NULL,                             -- product|category|cuisine|general
  ref         TEXT,                                      -- product_id | category | cuisine
  signal      TEXT NOT NULL,                             -- avoid|prefer|never_surprise|qty_pref|note|pantry
  detail      TEXT NOT NULL,
  weight      REAL NOT NULL DEFAULT 1,
  kind        TEXT NOT NULL DEFAULT 'preference' CHECK (kind IN ('fact','rule','preference')),
  superseded_by INTEGER
);
CREATE INDEX IF NOT EXISTS idx_learning_scope ON learning(scope, ref);

-- Products the delivery slot will not take. Non-decaying, keyed by id (pattern heuristics such as
-- "loose per-kilo produce fails" stay learning notes). Skip an id when reject_count>=2 or last_seen
-- is within 28 days, unless last_landed is newer than last_seen; after 28 quiet days allow one
-- re-probe. Use substitute_id instead when set.
-- kind: silent_reject (update reported ok, line missing from cart), zero_available (cart shows
--   0 available), not_delivered (in the order but missing from the delivered order).
CREATE TABLE IF NOT EXISTS slot_reject (
  product_id    INTEGER PRIMARY KEY,
  first_seen    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  last_seen     TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  reject_count  INTEGER NOT NULL DEFAULT 1,
  last_landed   TEXT,                                    -- last time this id did land in a cart
  substitute_id INTEGER,                                 -- product to order instead
  kind          TEXT NOT NULL DEFAULT 'silent_reject'
                CHECK (kind IN ('silent_reject','zero_available','not_delivered')),
  note          TEXT
);

-- Extra ingredients a verspakket needs ("Zelf toevoegen" on the sleeve). Non-decaying.
-- Look here before inferring extras. source='sleeve' rows are exact (no "verify" label);
-- 'inferred' rows are guesses. meal_is_vegetarian: 1/0 once the sleeve is known, NULL = unknown
-- (a kit counts toward the veg quota only when 1).
CREATE TABLE IF NOT EXISTS kit_extra (
  kit_product_id     INTEGER NOT NULL,
  product_id         INTEGER NOT NULL,                   -- mapped AH product for the extra
  qty                INTEGER NOT NULL DEFAULT 1,
  raw_text           TEXT,                               -- sleeve wording, e.g. "300 g kipdijfilet"
  source             TEXT NOT NULL CHECK (source IN ('sleeve','inferred')),
  meal_is_vegetarian INTEGER,
  captured_at        TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  PRIMARY KEY (kit_product_id, product_id)
);

-- Cart snapshot right after ah_reopen_order: lines the user (or an earlier run) already had.
-- These are never removed by the run; they show up as proposed_item source='user_prefill'
-- when kept, and reconcile must not count them as added by the user.
CREATE TABLE IF NOT EXISTS preexisting_item (
  run_id     INTEGER NOT NULL,
  product_id INTEGER NOT NULL,
  qty        INTEGER NOT NULL,
  PRIMARY KEY (run_id, product_id)
);

-- Views are dropped and recreated on every `db.sh init`, so a changed definition always lands.
-- learning_family: the supersede key. Rows that share (scope, ref, family) compete and the newest
-- (highest learning_id) wins, so a newer prefer replaces an older avoid (and vice versa) for the
-- same ref in every scope, general included. family is NULL (row stands alone) for an empty ref,
-- facts (except pantry) and notes, so prose notes stay cumulative. A rule competes in its signal's
-- family, so a qty_pref rule replaces an older qty_pref preference (and vice versa).
-- avoid/prefer/never_surprise form one family: a never_surprise also replaces an older avoid.
DROP VIEW IF EXISTS active_learning;
DROP VIEW IF EXISTS learning_family;
CREATE VIEW learning_family AS
  SELECT l.*,
    CASE
      WHEN COALESCE(l.ref, '') = '' THEN NULL
      WHEN l.signal = 'pantry' THEN 'pantry'
      WHEN l.kind = 'fact' THEN NULL
      WHEN l.signal IN ('avoid', 'prefer', 'never_surprise') THEN 'taste'
      WHEN l.signal = 'qty_pref' THEN 'qty'
    END AS family
  FROM learning l;

-- active_learning: what a run should act on. Not superseded, newest of its family, and for
-- preferences weight >= 0.2. Facts, rules and pantry never expire by weight.
-- Read this view, not the learning table.
CREATE VIEW active_learning AS
  SELECT learning_id, created_at, run_id, scope, ref, signal, detail, weight, kind, family
  FROM (
    SELECT f.*, row_number() OVER (
        PARTITION BY f.scope, CAST(f.ref AS TEXT), COALESCE(f.family, 'row' || f.learning_id)
        ORDER BY f.learning_id DESC) AS rn
    FROM learning_family f
    WHERE f.superseded_by IS NULL)
  WHERE rn = 1 AND (kind <> 'preference' OR signal = 'pantry' OR weight >= 0.2);

-- recent_meals: meals of the last 3 real runs (not dry, not failed) that have meals, with their
-- non-optional product ids (variety check before inserting or substituting a meal).
DROP VIEW IF EXISTS recent_meals;
CREATE VIEW recent_meals AS
  SELECT m.run_id, m.meal_id, m.title, m.cuisine, m.is_vegetarian, m.chosen,
    (SELECT group_concat(mi.product_id, ',') FROM meal_ingredient mi
      WHERE mi.meal_id = m.meal_id AND mi.optional = 0 AND mi.product_id IS NOT NULL) AS product_ids
  FROM meal m
  WHERE m.run_id IN (SELECT run_id FROM run
    WHERE mode <> 'dry' AND status <> 'failed' AND run_id IN (SELECT run_id FROM meal)
    ORDER BY run_id DESC LIMIT 3);

-- run_metric: per reconciled real run, how the proposal fared. removed and added_by_david are the
-- learning signals; both should fall over time. avg6_total is the mean of the 6 delivered orders
-- before this one.
DROP VIEW IF EXISTS run_metric;
CREATE VIEW run_metric AS
  SELECT r.run_id, r.target_slot, s.total_price,
    sum(d.verdict IN ('kept','qty_changed')) AS hit,
    sum(d.verdict = 'removed') AS removed,
    sum(d.verdict = 'added_by_david') AS added,
    sum(d.verdict = 'unavailable') AS unavailable,
    (SELECT round(avg(total_price), 2) FROM (SELECT p.total_price FROM order_snapshot p
      WHERE p.status = 'DELIVERED' AND p.slot_date < s.slot_date ORDER BY p.slot_date DESC LIMIT 6)) AS avg6_total
  FROM run r
  JOIN order_snapshot s ON s.order_id = r.order_id AND s.status = 'DELIVERED'
  JOIN run_diff d ON d.run_id = r.run_id
  WHERE r.status = 'reconciled' AND r.mode <> 'dry'
  GROUP BY r.run_id;

-- Recipes for planned meals, served to any client as groceries://recipe/<slug>. Markdown, Dutch
-- ingredient names as in the order, 3 servings.
CREATE TABLE IF NOT EXISTS recipe (
  slug       TEXT PRIMARY KEY,                          -- kebab-case title
  title      TEXT NOT NULL,
  meal_id    INTEGER,
  markdown   TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
