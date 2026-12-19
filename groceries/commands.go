package groceries

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// ErrUsage marks a bad argument (db.sh exit 2).
var ErrUsage = errors.New("usage")

func usage(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrUsage, fmt.Sprintf(format, a...))
}

var isoDate = regexp.MustCompile(`^[0-9]{4}-[0-1][0-9]-[0-3][0-9]$`)

func (s *Store) checkDate(ctx context.Context, name, d string) error {
	if !isoDate.MatchString(d) {
		return usage("%s must be YYYY-MM-DD", name)
	}
	var ok bool
	if err := s.db.QueryRowContext(ctx, "SELECT date(?) IS ?", d, d).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return usage("not a real date: %s", d)
	}
	return nil
}

// inputSrc is the SQL expression the scripts read their JSON input from. The input goes into a
// TEMP table first through a bound parameter, so it is never spliced into SQL.
const inputSrc = `(SELECT v FROM input)`

func loadInput(ctx context.Context, conn *sql.Conn, input string) error {
	if _, err := conn.ExecContext(ctx, "CREATE TEMP TABLE input(v TEXT)"); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, "INSERT INTO input VALUES (?)", input)
	return err
}

func (s *Store) withInput(ctx context.Context, input string, fn func(*sql.Conn) ([]string, error)) ([]string, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := loadInput(ctx, conn, input); err != nil {
		return nil, err
	}
	return fn(conn)
}

func one[T any](ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, query string, args ...any) (T, error) {
	var v T
	err := q.QueryRowContext(ctx, query, args...).Scan(&v)
	return v, err
}

// StartRun creates a run row and returns its id.
func (s *Store) StartRun(ctx context.Context, mode, slot string) (int64, error) {
	if !slices.Contains([]string{"manual", "auto", "dry"}, mode) {
		return 0, usage("mode must be manual|auto|dry")
	}
	if err := s.checkDate(ctx, "slot", slot); err != nil {
		return 0, err
	}
	return one[int64](ctx, s.db, `INSERT INTO run(started_at, season_month, target_slot, mode)
		VALUES (`+now+`, CAST(strftime('%m','now') AS INTEGER), ?, ?) RETURNING run_id`, slot, mode)
}

// FinishRun stamps run.finished_at.
func (s *Store) FinishRun(ctx context.Context, runID int64) error {
	res, err := s.db.ExecContext(ctx, "UPDATE run SET finished_at="+now+" WHERE run_id=?", runID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("finish-run: no run %d", runID)
	}
	return nil
}

// Ingest stores an ah_get_past_orders list and/or ah_get_order_details object(s).
func (s *Store) Ingest(ctx context.Context, input string) ([]string, error) {
	return s.withInput(ctx, input, func(conn *sql.Conn) ([]string, error) {
		ok, err := one[bool](ctx, conn, "SELECT COALESCE(json_valid("+inputSrc+") AND json_type("+inputSrc+") IN ('array','object'), 0)")
		if err != nil || !ok {
			return nil, errors.New("ingest: input is not a JSON array or object")
		}
		elems := "json_each(CASE json_type(" + inputSrc + ") WHEN 'object' THEN json_array(json(" + inputSrc + ")) ELSE " + inputSrc + " END)"
		bad, err := one[int](ctx, conn, "SELECT count(*) FROM "+elems+" WHERE COALESCE(CAST(json_extract(value,'$.id') AS INTEGER),0) <= 0")
		if err != nil {
			return nil, err
		}
		if bad > 0 {
			return nil, errors.New("ingest: every element needs a numeric id")
		}
		script, err := render("ingest.sql", map[string]any{"ELEMS": elems})
		if err != nil {
			return nil, err
		}
		return runOn(ctx, conn, script)
	})
}

// Reconcile diffs a run against its delivered order. See the skill's STEP 2.
func (s *Store) Reconcile(ctx context.Context, runID int64, force bool) ([]string, error) {
	var mode, status, oid, pending sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT mode, status, COALESCE(order_id,
			(SELECT CASE WHEN count(*)=1 THEN max(order_id) END FROM order_snapshot s
			 WHERE s.slot_date=run.target_slot AND s.status IN ('DELIVERED','CANCELLED')),''),
			(SELECT group_concat(order_id || ' ' || COALESCE(status,'?'), ', ') FROM order_snapshot s
			 WHERE s.slot_date=run.target_slot AND COALESCE(s.status,'') NOT IN ('DELIVERED','CANCELLED'))
			FROM run WHERE run_id=?`, runID).Scan(&mode, &status, &oid, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("reconcile: no run %d", runID)
	}
	if err != nil {
		return nil, err
	}
	if mode.String == "dry" {
		return nil, fmt.Errorf("reconcile: run %d is a dry run, nothing to reconcile", runID)
	}
	if status.String == "reconciled" && !force {
		return nil, fmt.Errorf("reconcile: run %d is already reconciled; pass force to redo it (decay is not reapplied)", runID)
	}
	if oid.String == "" && pending.String != "" {
		return nil, fmt.Errorf("reconcile: run %d: order not delivered yet (%s on its target_slot)", runID, pending.String)
	}
	if oid.String == "" {
		return nil, fmt.Errorf("reconcile: run %d has no order_id and no unique DELIVERED/CANCELLED order on its target_slot; set run.order_id", runID)
	}
	var orderID int64
	fmt.Sscan(oid.String, &orderID)
	st, err := one[sql.NullString](ctx, s.db, "SELECT status FROM order_snapshot WHERE order_id=?", orderID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !st.Valid) {
		return nil, fmt.Errorf("reconcile: order %d not in order_snapshot; ingest the past_orders list first", orderID)
	}
	if err != nil {
		return nil, err
	}
	switch st.String {
	case "CANCELLED":
		_, err := s.db.ExecContext(ctx, `UPDATE run SET order_id=?, status='reconciled',
			notes=CASE WHEN COALESCE(notes,'') LIKE '%order cancelled, no learning%' THEN notes
			ELSE COALESCE(notes||' | ','')||'order cancelled, no learning' END WHERE run_id=?`, orderID, runID)
		if err != nil {
			return nil, err
		}
		return []string{fmt.Sprintf("reconcile: run %d -> order %d CANCELLED; marked reconciled, no diff, no learning, no decay", runID, orderID)}, nil
	case "DELIVERED":
	default:
		return nil, fmt.Errorf("reconcile: order %d is %s: order not delivered yet", orderID, st.String)
	}
	n, err := one[int](ctx, s.db, "SELECT count(*) FROM order_item WHERE order_id=?", orderID)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("reconcile: order %d has no order_item lines; ingest its ah_get_order_details first", orderID)
	}
	script, err := render("reconcile.sql", map[string]any{"RID": runID, "OID": orderID})
	if err != nil {
		return nil, err
	}
	return s.run(ctx, script)
}

// SlotReject records or increments a slot reject. substitute 0 and kind "" leave them unchanged.
func (s *Store) SlotReject(ctx context.Context, pid, substitute int64, kind, note string) ([]string, error) {
	if pid <= 0 {
		return nil, usage("pid must be a positive integer")
	}
	if kind != "" && !slices.Contains([]string{"silent_reject", "zero_available", "not_delivered"}, kind) {
		return nil, usage("kind must be silent_reject|zero_available|not_delivered")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_, err = conn.ExecContext(ctx, `INSERT INTO slot_reject(product_id, substitute_id, kind, note)
			VALUES (?1, ?2, COALESCE(?3,'silent_reject'), ?4)
			ON CONFLICT(product_id) DO UPDATE SET reject_count=reject_count+1, last_seen=`+now+`,
				substitute_id=COALESCE(excluded.substitute_id, substitute_id),
				kind=COALESCE(?3, kind), note=COALESCE(excluded.note, note)`,
		pid, nullInt(substitute), nullStr(kind), nullStr(note))
	if err != nil {
		return nil, err
	}
	line, err := one[string](ctx, conn, `SELECT printf('slot-reject: %d count=%d kind=%s substitute=%s', product_id, reject_count, kind,
				COALESCE(substitute_id,'-')) FROM slot_reject WHERE product_id=?`, pid)
	return []string{line}, err
}

// SlotLanded stamps slot_reject.last_landed, so the id is no longer skipped.
func (s *Store) SlotLanded(ctx context.Context, pid int64) (string, error) {
	res, err := s.db.ExecContext(ctx, "UPDATE slot_reject SET last_landed="+now+" WHERE product_id=?", pid)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return fmt.Sprintf("slot-landed: %d", pid), nil
	}
	return fmt.Sprintf("slot-landed: %d has no slot_reject row, nothing to do", pid), nil
}

// Rejected is a product id that filter-rejects tells to skip.
type Rejected struct {
	ProductID    int64  `json:"product_id"`
	SubstituteID *int64 `json:"substitute_id,omitempty"`
	Kind         string `json:"kind"`
	RejectCount  int    `json:"reject_count"`
	LastSeen     string `json:"last_seen"`
}

// FilterRejects splits ids into those to skip (a fresh slot reject) and those to keep, in input order.
func (s *Store) FilterRejects(ctx context.Context, ids []int64) (skip []Rejected, keep []int64, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.product_id, r.substitute_id, r.kind, r.reject_count, r.last_seen
		FROM slot_reject r WHERE `+skipReject)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	m := map[int64]Rejected{}
	for rows.Next() {
		var r Rejected
		var sub sql.NullInt64
		if err := rows.Scan(&r.ProductID, &sub, &r.Kind, &r.RejectCount, &r.LastSeen); err != nil {
			return nil, nil, err
		}
		if sub.Valid {
			r.SubstituteID = &sub.Int64
		}
		m[r.ProductID] = r
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	seen := map[int64]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if r, ok := m[id]; ok {
			skip = append(skip, r)
		} else {
			keep = append(keep, id)
		}
	}
	return skip, keep, nil
}

// FilterRejectsLines formats FilterRejects like db.sh filter-rejects.
func FilterRejectsLines(skip []Rejected, keep []int64) []string {
	var out []string
	for _, r := range skip {
		sub := "-"
		if r.SubstituteID != nil {
			sub = fmt.Sprint(*r.SubstituteID)
		}
		out = append(out, fmt.Sprintf("skip %d -> %s (%s, rejects=%d, last_seen=%s)", r.ProductID, sub, r.Kind, r.RejectCount, r.LastSeen))
	}
	k := "-"
	if len(keep) > 0 {
		parts := make([]string, len(keep))
		for i, id := range keep {
			parts[i] = fmt.Sprint(id)
		}
		k = strings.Join(parts, ",")
	}
	return append(out, "keep "+k)
}

// Restock recomputes the restock model for a target slot and returns the proposal lines.
func (s *Store) Restock(ctx context.Context, slot string) ([]string, error) {
	if err := s.checkDate(ctx, "target_slot", slot); err != nil {
		return nil, err
	}
	future, err := one[bool](ctx, s.db, "SELECT ? >= date('now')", slot)
	if err != nil {
		return nil, err
	}
	var pre []string
	upd := ""
	if future {
		upd = `DELETE FROM restock_model;
INSERT INTO restock_model(product_id, order_count, median_interval_d, typical_qty, last_bought, next_due, confidence, updated_at)
  SELECT product_id, buys, med, qty, last_bought, next_due, confidence, ` + now + ` FROM m;`
	} else {
		pre = append(pre, fmt.Sprintf("restock: target %s is in the past, restock_model left unchanged", slot))
	}
	script, err := render("restock.sql", map[string]any{"T": slot, "UPD": upd})
	if err != nil {
		return nil, err
	}
	lines, err := s.run(ctx, script)
	return append(pre, lines...), err
}

// Context returns the plain-text memory digest read at the start of a run.
func (s *Store) Context(ctx context.Context) ([]string, error) {
	script, err := render("context.sql", nil)
	if err != nil {
		return nil, err
	}
	return s.run(ctx, script)
}

// Schema lists every table and view as name(col,...).
func (s *Store) Schema(ctx context.Context) ([]string, error) {
	return s.run(ctx, `SELECT m.name||'('||group_concat(p.name,',')||')'
		FROM sqlite_master m JOIN pragma_table_info(m.name) p
		WHERE m.type IN ('table','view') AND m.name NOT LIKE 'sqlite_%'
		GROUP BY m.name ORDER BY m.name;
`)
}

// Tables that Insert may write. The rest are written by commands only.
var insertTables = []string{"config", "product", "meal", "meal_ingredient", "proposed_item",
	"surprise", "kit_extra", "preexisting_item", "learning"}

// Insert writes a JSON array of row objects into table; product upserts and keeps fields not sent.
// It returns the number of rows written and the ids of new rows (rowid), in input order.
func (s *Store) Insert(ctx context.Context, table, input string) (int64, []int64, error) {
	if !slices.Contains(insertTables, table) {
		return 0, nil, usage("insert: table must be one of %s", strings.Join(insertTables, ", "))
	}
	if table == "learning" {
		return 0, nil, usage("insert: use add-learning for learning rows")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer conn.Close()
	if err := loadInput(ctx, conn, input); err != nil {
		return 0, nil, err
	}
	sqlText, err := insertSQL(ctx, conn, table, inputSrc)
	if err != nil {
		return 0, nil, err
	}
	pre, err := one[int64](ctx, conn, "SELECT COALESCE(max(rowid),0) FROM "+table)
	if err != nil {
		return 0, nil, err
	}
	res, err := conn.ExecContext(ctx, sqlText)
	if err != nil {
		return 0, nil, err
	}
	n, _ := res.RowsAffected()
	var ids []int64
	rows, err := conn.QueryContext(ctx, "SELECT rowid FROM "+table+" WHERE rowid > ? ORDER BY rowid", pre)
	if err != nil {
		return n, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	return n, ids, rows.Err()
}

// insertSQL validates a JSON array of row objects (src is an SQL expression yielding its text) and
// returns the INSERT. Port of db.sh ins_sql.
func insertSQL(ctx context.Context, conn *sql.Conn, table, src string) (string, error) {
	ok, _ := one[bool](ctx, conn, "SELECT COALESCE(json_valid("+src+") AND json_type("+src+")='array' AND json_array_length("+src+")>0, 0)")
	if !ok {
		return "", usage("input is not a non-empty JSON array")
	}
	bad, err := one[sql.NullString](ctx, conn, "SELECT group_concat(key, ',') FROM json_each("+src+") WHERE type <> 'object'")
	if err != nil {
		return "", err
	}
	if bad.Valid {
		return "", usage("array element(s) at index %s are not JSON objects", bad.String)
	}
	if table == "product" {
		bad, err := one[sql.NullString](ctx, conn, "SELECT group_concat(key, ',') FROM json_each("+src+`)
			WHERE COALESCE(json_type(value,'$.product_id'),'') NOT IN ('integer','text')
			   OR CAST(json_extract(value,'$.product_id') AS INTEGER) <= 0
			   OR CAST(CAST(json_extract(value,'$.product_id') AS INTEGER) AS TEXT) <> json_extract(value,'$.product_id')`)
		if err != nil {
			return "", err
		}
		if bad.Valid {
			return "", usage("product row(s) at index %s need a positive integer product_id", bad.String)
		}
	}
	unknown, err := one[sql.NullString](ctx, conn, "SELECT group_concat(DISTINCT je2.key) FROM json_each("+src+") je1, json_each(je1.value) je2 WHERE je2.key NOT IN (SELECT name FROM pragma_table_info(?))", table)
	if err != nil {
		return "", err
	}
	if unknown.Valid {
		return "", usage("unknown column(s) for %s: %s", table, unknown.String)
	}
	rows, err := conn.QueryContext(ctx, "SELECT DISTINCT je2.key FROM json_each("+src+") je1, json_each(je1.value) je2")
	if err != nil {
		return "", err
	}
	var keys []string
	for rows.Next() {
		var k string
		rows.Scan(&k)
		keys = append(keys, k)
	}
	rows.Close()
	if len(keys) == 0 {
		return "", usage("rows have no keys, nothing to insert")
	}
	always := map[string]string{"learning": "created_at", "product": "title"}[table]
	if always != "" && !slices.Contains(keys, always) {
		keys = append(keys, always)
	}
	var cols, exprs, sets []string
	for _, k := range keys {
		e := fmt.Sprintf(`json_extract(value,'$."%s"')`, k)
		switch table + "." + k {
		case "learning.created_at":
			e = "COALESCE(" + e + "," + now + ")"
		case "product.title":
			e = "COALESCE(" + e + ",(SELECT title FROM product WHERE product_id=json_extract(value,'$.product_id')))"
		}
		cols = append(cols, k)
		exprs = append(exprs, e)
		if k != "product_id" {
			sets = append(sets, fmt.Sprintf("%s=COALESCE(excluded.%s,%s)", k, k, k))
		}
	}
	if table == "product" {
		act := "NOTHING"
		if len(sets) > 0 {
			act = "UPDATE SET " + strings.Join(sets, ",")
		}
		return fmt.Sprintf("INSERT INTO product(%s) SELECT %s FROM json_each(%s) WHERE true ON CONFLICT(product_id) DO %s",
			strings.Join(cols, ","), strings.Join(exprs, ","), src, act), nil
	}
	return fmt.Sprintf("INSERT OR REPLACE INTO %s(%s) SELECT %s FROM json_each(%s)",
		table, strings.Join(cols, ","), strings.Join(exprs, ","), src), nil
}

var signals = []string{"avoid", "prefer", "never_surprise", "qty_pref", "note", "pantry"}

// AddLearning writes learning rows (a JSON object or array). Newer rows supersede older live rows
// of the same (scope, ref, family).
func (s *Store) AddLearning(ctx context.Context, input string) ([]string, error) {
	return s.withInput(ctx, input, func(conn *sql.Conn) ([]string, error) {
		ok, _ := one[bool](ctx, conn, "SELECT COALESCE(json_valid("+inputSrc+") AND json_type("+inputSrc+") IN ('array','object'), 0)")
		if !ok {
			return nil, errors.New("add-learning: input is not a JSON object or array")
		}
		if _, err := conn.ExecContext(ctx, "CREATE TEMP TABLE src AS SELECT CASE json_type(v) WHEN 'object' THEN json_array(json(v)) ELSE v END AS v FROM input"); err != nil {
			return nil, err
		}
		src := "(SELECT v FROM src)"
		n, err := one[int](ctx, conn, "SELECT count(*) FROM json_each("+src+") e, json_each(e.value) k WHERE k.key IN ('learning_id','superseded_by','created_at')")
		if err != nil {
			return nil, err
		}
		if n > 0 {
			return nil, usage("add-learning: learning_id, superseded_by and created_at are set by the server, leave them out")
		}
		n, err = one[int](ctx, conn, "SELECT count(*) FROM json_each("+src+`)
			WHERE COALESCE(json_extract(value,'$.scope'),'') <> 'general'
			  AND COALESCE(CAST(json_extract(value,'$.ref') AS TEXT),'') = ''`)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			return nil, usage("add-learning: product/category/cuisine rows need a ref (product_id, category or cuisine)")
		}
		bad, err := one[sql.NullString](ctx, conn, "SELECT group_concat(quote(json_extract(value,'$.signal')), ',') FROM json_each("+src+") WHERE COALESCE(json_extract(value,'$.signal'),'') NOT IN ('"+strings.Join(signals, "','")+"')")
		if err != nil {
			return nil, err
		}
		if bad.Valid {
			return nil, usage("add-learning: signal must be %s, got %s", strings.Join(signals, "|"), bad.String)
		}
		bad, err = one[sql.NullString](ctx, conn, "SELECT group_concat(COALESCE(json_extract(value,'$.ref'),'-'), ',') FROM json_each("+src+`)
			WHERE COALESCE(json_extract(value,'$.kind'),'preference') = 'preference'
			  AND json_extract(value,'$.signal') <> 'pantry'
			  AND (json_type(value,'$.weight') NOT IN ('integer','real','null') OR COALESCE(json_extract(value,'$.weight'),1) < 0.2)`)
		if err != nil {
			return nil, err
		}
		if bad.Valid {
			return nil, usage("add-learning: preference weight must be >= 0.2 (ref %s)", bad.String)
		}
		ins, err := insertSQL(ctx, conn, "learning", src)
		if err != nil {
			return nil, err
		}
		script, err := render("add_learning.sql", map[string]any{"INSERT": ins + ";"})
		if err != nil {
			return nil, err
		}
		return runOn(ctx, conn, script)
	})
}

// Query runs one read-only statement and returns its rows as JSON objects.
func (s *Store) Query(ctx context.Context, query string) ([]map[string]any, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA query_only = ON"); err != nil {
		return nil, err
	}
	defer conn.ExecContext(context.Background(), "PRAGMA query_only = OFF")
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	out := []map[string]any{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(cols))
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				row[c] = string(b)
			} else {
				row[c] = vals[i]
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// updatable lists the columns Update may set, per table, and each table's key column.
var updatable = map[string]struct {
	key  string
	cols []string
}{
	"run":             {"run_id", []string{"order_id", "status", "auth_ok", "notes"}},
	"meal":            {"meal_id", []string{"cooked", "feedback", "title", "cuisine", "is_vegetarian", "season_tag", "est_minutes"}},
	"meal_ingredient": {"rowid", []string{"product_id", "matched", "quantity", "optional", "raw_name"}},
	"proposed_item":   {"rowid", []string{"is_available", "quantity", "reason"}},
	"product":         {"product_id", []string{"title", "is_vegetarian", "category", "sub_category", "unit_size"}},
	"config":          {"key", []string{"value"}},
}

// Update sets whitelisted columns on one row. set maps column to value; JSON objects and arrays
// are stored as JSON text.
func (s *Store) Update(ctx context.Context, table string, key any, set map[string]any) (int64, error) {
	u, ok := updatable[table]
	if !ok {
		tables := make([]string, 0, len(updatable))
		for t := range updatable {
			tables = append(tables, t)
		}
		sort.Strings(tables)
		return 0, usage("update: table must be one of %s", strings.Join(tables, ", "))
	}
	if len(set) == 0 {
		return 0, usage("update: nothing to set")
	}
	cols := make([]string, 0, len(set))
	for c := range set {
		if !slices.Contains(u.cols, c) {
			return 0, usage("update: %s.%s is not updatable (allowed: %s)", table, c, strings.Join(u.cols, ", "))
		}
		cols = append(cols, c)
	}
	sort.Strings(cols)
	var parts []string
	var args []any
	for _, c := range cols {
		v := set[c]
		switch v.(type) {
		case map[string]any, []any:
			b, _ := json.Marshal(v)
			v = string(b)
		}
		parts = append(parts, c+"=?")
		args = append(args, v)
	}
	args = append(args, key)
	q := fmt.Sprintf("UPDATE %s SET %s WHERE %s=?", table, strings.Join(parts, ", "), u.key)
	if table == "config" {
		q = "INSERT INTO config(key, value) VALUES (?2, ?1) ON CONFLICT(key) DO UPDATE SET value=excluded.value"
		if len(cols) != 1 {
			return 0, usage("update: config takes only value")
		}
	}
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func nullInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullStr(v string) any {
	if v == "" {
		return nil
	}
	return v
}
