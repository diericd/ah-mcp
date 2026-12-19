package groceries

import (
	"context"
	"path/filepath"
	"testing"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(context.Background(), filepath.Join(dir, "g.db"), filepath.Join(dir, "logs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func mustExec(t *testing.T, s *Store, q string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func TestStandingOrderAvgAlternates(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	mustExec(t, s, `INSERT INTO config(key,value) VALUES ('standing_order',
		'[{"label":"tp","ids":[595310],"min_qty":1,"avg_qty":1.5},{"label":"melk","ids":[108654],"min_qty":1},{"label":"n","ids":[1],"min_qty":1,"skip_until":"2026-12-24"}]')`)
	mustExec(t, s, `INSERT INTO order_snapshot(order_id, slot_date, status, imported_at) VALUES (1,'2026-12-03','DELIVERED','x'),(2,'2026-12-10','DELIVERED','x')`)
	mustExec(t, s, `INSERT INTO order_item(order_id, product_id, quantity) VALUES (1,595310,2)`)

	qty := func(slot string) map[string]StandingLine {
		t.Helper()
		lines, err := s.StandingOrder(ctx, slot)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]StandingLine{}
		for _, l := range lines {
			m[l.Label] = l
		}
		return m
	}
	// Previous delivered order (10 Dec) had none: order 2.
	got := qty("2026-12-24")
	if got["tp"].Qty != 2 || !got["tp"].Final {
		t.Errorf("after an order without tp: got %+v, want qty 2 final", got["tp"])
	}
	if got["melk"].Qty != 1 || got["melk"].Final {
		t.Errorf("melk: %+v", got["melk"])
	}
	if !got["n"].Skipped || got["n"].Qty != 0 {
		t.Errorf("skip_until not honoured: %+v", got["n"])
	}
	// Previous delivered order had 2: order 1.
	mustExec(t, s, `INSERT INTO order_snapshot(order_id, slot_date, status, imported_at) VALUES (3,'2026-12-24','DELIVERED','x')`)
	mustExec(t, s, `INSERT INTO order_item(order_id, product_id, quantity) VALUES (3,595310,2)`)
	if got := qty("2026-12-31"); got["tp"].Qty != 1 {
		t.Errorf("after an order with 2: got %d, want 1", got["tp"].Qty)
	}
	// Previous delivered order had 1: order 2.
	mustExec(t, s, `INSERT INTO order_snapshot(order_id, slot_date, status, imported_at) VALUES (4,'2026-12-31','DELIVERED','x')`)
	mustExec(t, s, `INSERT INTO order_item(order_id, product_id, quantity) VALUES (4,595310,1)`)
	if got := qty("2027-01-07"); got["tp"].Qty != 2 {
		t.Errorf("after an order with 1: got %d, want 2", got["tp"].Qty)
	}
	if got := qty("2026-12-31"); got["n"].Skipped {
		t.Errorf("skip_until in the past still skips")
	}
}

func TestToddlerSnackDue(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	mustExec(t, s, `INSERT INTO config(key,value) VALUES ('toddler','{"snack_ids":[184618],"snack_every_days":42}')`)
	mustExec(t, s, `INSERT INTO order_snapshot(order_id, slot_date, status, imported_at) VALUES (1,'2026-11-26','DELIVERED','x')`)
	mustExec(t, s, `INSERT INTO order_item(order_id, product_id, quantity) VALUES (1,184618,1)`)
	if tt, err := s.Toddler(ctx, "2026-12-24"); err != nil || tt.Due {
		t.Errorf("28 days after a snack: due=%v err=%v, want not due", tt.Due, err)
	}
	if tt, err := s.Toddler(ctx, "2027-01-07"); err != nil || !tt.Due || tt.LastDate != "2026-11-26" {
		t.Errorf("42 days after a snack: %+v err=%v, want due", tt, err)
	}
}

func TestBuildPayload(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	mustExec(t, s, `INSERT INTO run(run_id, started_at, target_slot, mode) VALUES (1,'x','2026-12-24','manual')`)
	mustExec(t, s, `INSERT INTO proposed_item(run_id, product_id, quantity, source, reason, is_available) VALUES
		(1, 10, 1, 'meal', '', NULL),
		(1, 10, 3, 'restock', 'every ~7d', NULL),
		(1, 595310, 2, 'restock', 'every ~14d', NULL),
		(1, 595310, 1, 'usual', 'standing order avg 1.5: previous delivered order had 2', NULL),
		(1, 20, 1, 'meal', '', 0),
		(1, 30, 2, 'user_prefill', '', NULL),
		(1, 40, 1, 'meal', '', NULL),
		(1, 50, 2, 'restock', '', NULL),
		(1, 60, 1, 'meal', '', NULL),
		(1, 61, 1, 'meal', '', NULL)`)
	mustExec(t, s, `INSERT INTO preexisting_item(run_id, product_id, qty) VALUES (1, 30, 2), (1, 50, 3), (1, 40, 0)`)
	// 60 is rejected with substitute 62; 61 is rejected without one.
	mustExec(t, s, `INSERT INTO slot_reject(product_id, substitute_id, kind, reject_count) VALUES (60, 62, 'silent_reject', 2), (61, NULL, 'silent_reject', 2)`)

	p, err := s.BuildPayload(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]int{}
	for _, l := range p.Items {
		got[l.ProductID] = l.Quantity
	}
	want := map[int64]int{10: 3, 595310: 1, 40: 1, 62: 1}
	if len(got) != len(want) {
		t.Errorf("items %v, want %v", got, want)
	}
	for id, q := range want {
		if got[id] != q {
			t.Errorf("id %d qty %d, want %d (items %v)", id, got[id], q, got)
		}
	}
	if len(p.KeptPreexisting) != 1 || p.KeptPreexisting[0] != 50 {
		t.Errorf("kept_preexisting %v, want [50]", p.KeptPreexisting)
	}
	if p.Substituted["60"] != 62 {
		t.Errorf("substituted %v, want 60->62", p.Substituted)
	}
	if len(p.Skipped) != 1 || p.Skipped[0].ProductID != 61 {
		t.Errorf("skipped %v, want 61", p.Skipped)
	}
}

func TestRecordWrite(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	mustExec(t, s, `INSERT INTO run(run_id, started_at, target_slot, mode) VALUES (1,'x','2026-12-24','manual')`)
	mustExec(t, s, `INSERT INTO proposed_item(run_id, product_id, quantity, source) VALUES (1, 7, 1, 'meal'), (1, 8, 1, 'meal')`)
	mustExec(t, s, `INSERT INTO slot_reject(product_id, kind, reject_count) VALUES (9, 'silent_reject', 1)`)
	var w WriteOutcome
	w.Rejected = []int64{7}
	w.SoldOut = []int64{8}
	w.Landed = append(w.Landed, struct {
		ID  int64 `json:"id"`
		Qty int   `json:"qty"`
	}{9, 1})
	if _, err := s.RecordWrite(ctx, 1, w); err != nil {
		t.Fatal(err)
	}
	var n int
	s.db.QueryRow("SELECT count(*) FROM proposed_item WHERE run_id=1 AND is_available=0").Scan(&n)
	if n != 2 {
		t.Errorf("unavailable rows %d, want 2", n)
	}
	s.db.QueryRow("SELECT count(*) FROM slot_reject WHERE product_id=7").Scan(&n)
	if n != 1 {
		t.Errorf("no slot_reject for rejected 7")
	}
	s.db.QueryRow("SELECT count(*) FROM slot_reject WHERE product_id=9 AND last_landed IS NOT NULL").Scan(&n)
	if n != 1 {
		t.Errorf("landed 9 not stamped")
	}
	if _, keep, _ := s.FilterRejects(ctx, []int64{9}); len(keep) != 1 {
		t.Errorf("landed id still skipped")
	}
}
