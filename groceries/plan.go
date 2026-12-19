package groceries

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
)

// StandingEntry is one entry of config standing_order.
type StandingEntry struct {
	Label     string   `json:"label"`
	IDs       []int64  `json:"ids"`
	MinQty    int      `json:"min_qty"`
	AvgQty    *float64 `json:"avg_qty,omitempty"`
	SkipUntil string   `json:"skip_until,omitempty"`
}

// StandingLine is what a standing entry asks for in one order.
type StandingLine struct {
	Label string  `json:"label"`
	IDs   []int64 `json:"ids"`
	// Qty is the total over IDs. With several IDs the agent spreads it (see the label's note).
	Qty int `json:"qty"`
	// Final means the qty is not raised to the restock qty (avg_qty entries).
	Final   bool   `json:"final"`
	Skipped bool   `json:"skipped,omitempty"`
	Reason  string `json:"reason"`
}

// StandingOrder evaluates config standing_order for a delivery slot.
//
// An entry with avg_qty orders min_qty when the previous DELIVERED order before the slot had more
// than min_qty of its ids, else min_qty+1. That alternates around min_qty+0.5, the only averages
// in use (1.5 for toilet paper).
func (s *Store) StandingOrder(ctx context.Context, slot string) ([]StandingLine, error) {
	if err := s.checkDate(ctx, "slot", slot); err != nil {
		return nil, err
	}
	raw, err := one[sql.NullString](ctx, s.db, "SELECT value FROM config WHERE key='standing_order'")
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !raw.Valid) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []StandingEntry
	if err := json.Unmarshal([]byte(raw.String), &entries); err != nil {
		return nil, fmt.Errorf("config standing_order: %w", err)
	}
	var out []StandingLine
	for _, e := range entries {
		l := StandingLine{Label: e.Label, IDs: e.IDs, Qty: e.MinQty, Reason: "standing order"}
		if e.SkipUntil != "" && e.SkipUntil >= slot {
			l.Skipped, l.Qty = true, 0
			l.Reason = "standing order, skipped until " + e.SkipUntil
			out = append(out, l)
			continue
		}
		if e.AvgQty != nil && len(e.IDs) > 0 {
			prev, date, err := s.prevDeliveredQty(ctx, slot, e.IDs)
			if err != nil {
				return nil, err
			}
			l.Final = true
			if prev > e.MinQty {
				l.Qty = e.MinQty
			} else {
				l.Qty = e.MinQty + 1
			}
			if math.Abs(*e.AvgQty-float64(e.MinQty)-0.5) > 1e-9 {
				l.Reason = fmt.Sprintf("standing order avg %.2f (only min+0.5 is supported, alternating)", *e.AvgQty)
			} else {
				l.Reason = fmt.Sprintf("standing order avg %g: previous delivered order %s had %d", *e.AvgQty, date, prev)
			}
		}
		out = append(out, l)
	}
	return out, nil
}

func (s *Store) prevDeliveredQty(ctx context.Context, slot string, ids []int64) (int, string, error) {
	b, _ := json.Marshal(ids)
	var date sql.NullString
	var qty int
	err := s.db.QueryRowContext(ctx, `SELECT s.slot_date, COALESCE((SELECT sum(i.quantity) FROM order_item i
			WHERE i.order_id=s.order_id AND i.product_id IN (SELECT value FROM json_each(?))),0)
		FROM order_snapshot s WHERE s.status='DELIVERED' AND s.slot_date < ?
		ORDER BY s.slot_date DESC LIMIT 1`, string(b), slot).Scan(&date, &qty)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "-", nil
	}
	return qty, date.String, err
}

// ToddlerSnack says whether a toddler snack is due: config toddler.snack_ids, none delivered in the
// last snack_every_days days before the slot.
type ToddlerSnack struct {
	Due       bool    `json:"due"`
	SnackIDs  []int64 `json:"snack_ids"`
	LastDate  string  `json:"last_delivered,omitempty"`
	EveryDays int     `json:"every_days"`
}

// Toddler evaluates config toddler for a slot. It returns nil without that config.
func (s *Store) Toddler(ctx context.Context, slot string) (*ToddlerSnack, error) {
	raw, err := one[sql.NullString](ctx, s.db, "SELECT value FROM config WHERE key='toddler'")
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !raw.Valid) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg struct {
		SnackIDs  []int64 `json:"snack_ids"`
		EveryDays int     `json:"snack_every_days"`
	}
	if err := json.Unmarshal([]byte(raw.String), &cfg); err != nil {
		return nil, fmt.Errorf("config toddler: %w", err)
	}
	t := &ToddlerSnack{SnackIDs: cfg.SnackIDs, EveryDays: cfg.EveryDays}
	if len(cfg.SnackIDs) == 0 || cfg.EveryDays <= 0 {
		return t, nil
	}
	b, _ := json.Marshal(cfg.SnackIDs)
	var last sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT max(s.slot_date) FROM order_snapshot s JOIN order_item i USING(order_id)
		WHERE s.status='DELIVERED' AND s.slot_date < ? AND i.product_id IN (SELECT value FROM json_each(?))`, slot, string(b)).Scan(&last); err != nil {
		return nil, err
	}
	t.LastDate = last.String
	due, err := one[bool](ctx, s.db, "SELECT ? IS NULL OR julianday(?) - julianday(?) >= ?", nullStr(last.String), slot, nullStr(last.String), cfg.EveryDays)
	t.Due = due
	return t, err
}

// PayloadLine is one line to send to ah_update_order_items.
type PayloadLine struct {
	ProductID int64 `json:"product_id"`
	Quantity  int   `json:"quantity"`
}

// Payload is the order write for a run, built from its proposed_item rows.
type Payload struct {
	Items []PayloadLine `json:"items"`
	// Substituted maps a rejected id to the substitute that replaced it.
	Substituted map[string]int64 `json:"substituted,omitempty"`
	// Skipped lists ids dropped for a fresh slot reject without a usable substitute.
	Skipped []Rejected `json:"skipped,omitempty"`
	// KeptPreexisting lists ids already in the order at a qty at or above the proposal.
	KeptPreexisting []int64 `json:"kept_preexisting,omitempty"`
}

// BuildPayload merges a run's proposals into one line per product id: the highest qty over its
// sources, except that a standing-order avg qty (reason starting "standing order avg") is final.
// Pre-existing lines are only raised, never lowered or removed, and stay out unless raised.
// Rows with is_available=0 and user_prefill rows are left out. Ids with a fresh slot reject are
// replaced by their substitute, or dropped.
func (s *Store) BuildPayload(ctx context.Context, runID int64) (*Payload, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT product_id, quantity, source, COALESCE(reason,'')
		FROM proposed_item WHERE run_id=? AND product_id IS NOT NULL
		  AND COALESCE(is_available,1) <> 0 AND COALESCE(source,'') <> 'user_prefill'`, runID)
	if err != nil {
		return nil, err
	}
	type agg struct {
		max   int
		final int
	}
	m := map[int64]*agg{}
	var order []int64
	for rows.Next() {
		var pid int64
		var qty sql.NullInt64
		var src sql.NullString
		var reason string
		if err := rows.Scan(&pid, &qty, &src, &reason); err != nil {
			rows.Close()
			return nil, err
		}
		q := int(qty.Int64)
		if !qty.Valid || q < 1 {
			q = 1
		}
		a, ok := m[pid]
		if !ok {
			a = &agg{}
			m[pid] = a
			order = append(order, pid)
		}
		if len(reason) >= 18 && reason[:18] == "standing order avg" {
			a.final = q
		}
		if q > a.max {
			a.max = q
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	pre := map[int64]int{}
	prows, err := s.db.QueryContext(ctx, "SELECT product_id, qty FROM preexisting_item WHERE run_id=?", runID)
	if err != nil {
		return nil, err
	}
	for prows.Next() {
		var pid int64
		var q int
		prows.Scan(&pid, &q)
		pre[pid] = q
	}
	prows.Close()

	skip, _, err := s.FilterRejects(ctx, order)
	if err != nil {
		return nil, err
	}
	rejected := map[int64]Rejected{}
	for _, r := range skip {
		rejected[r.ProductID] = r
	}
	p := &Payload{Items: []PayloadLine{}}
	sent := map[int64]int{}
	var ids []int64
	for _, pid := range order {
		a := m[pid]
		q := a.max
		if a.final > 0 {
			q = a.final
		}
		target := pid
		if r, ok := rejected[pid]; ok {
			sub := int64(0)
			if r.SubstituteID != nil {
				sub = *r.SubstituteID
			}
			if sub == 0 || rejected[sub].ProductID != 0 {
				p.Skipped = append(p.Skipped, r)
				continue
			}
			if sk, _, err := s.FilterRejects(ctx, []int64{sub}); err == nil && len(sk) > 0 {
				p.Skipped = append(p.Skipped, r)
				continue
			}
			if p.Substituted == nil {
				p.Substituted = map[string]int64{}
			}
			p.Substituted[fmt.Sprint(pid)] = sub
			target = sub
		}
		if q > sent[target] {
			if _, seen := sent[target]; !seen {
				ids = append(ids, target)
			}
			sent[target] = q
		}
	}
	for _, pid := range ids {
		q := sent[pid]
		if have, ok := pre[pid]; ok && have >= q {
			p.KeptPreexisting = append(p.KeptPreexisting, pid)
			continue
		}
		p.Items = append(p.Items, PayloadLine{ProductID: pid, Quantity: q})
	}
	sort.Slice(p.KeptPreexisting, func(i, j int) bool { return p.KeptPreexisting[i] < p.KeptPreexisting[j] })
	return p, nil
}

// WriteOutcome is what ah_update_order_items reported, as far as bookkeeping needs it.
type WriteOutcome struct {
	Landed []struct {
		ID  int64 `json:"id"`
		Qty int   `json:"qty"`
	} `json:"landed"`
	Rejected []int64 `json:"rejected"`
	SoldOut  []int64 `json:"sold_out"`
}

// RecordWrite books a write result: rejected ids get a slot reject and is_available=0 on the run's
// proposals, sold-out ids get is_available=0 (temporary, no slot reject), landed ids get
// slot-landed. It returns one line per action.
func (s *Store) RecordWrite(ctx context.Context, runID int64, w WriteOutcome) ([]string, error) {
	var out []string
	for _, pid := range w.Rejected {
		lines, err := s.SlotReject(ctx, pid, 0, "silent_reject", "")
		if err != nil {
			return out, err
		}
		out = append(out, lines...)
		if runID > 0 {
			if _, err := s.db.ExecContext(ctx, "UPDATE proposed_item SET is_available=0 WHERE run_id=? AND product_id=?", runID, pid); err != nil {
				return out, err
			}
		}
	}
	for _, pid := range w.SoldOut {
		if runID > 0 {
			if _, err := s.db.ExecContext(ctx, "UPDATE proposed_item SET is_available=0 WHERE run_id=? AND product_id=?", runID, pid); err != nil {
				return out, err
			}
		}
		out = append(out, fmt.Sprintf("sold-out: %d marked unavailable for run %d", pid, runID))
	}
	for _, l := range w.Landed {
		line, err := s.SlotLanded(ctx, l.ID)
		if err != nil {
			return out, err
		}
		if line != fmt.Sprintf("slot-landed: %d has no slot_reject row, nothing to do", l.ID) {
			out = append(out, line)
		}
	}
	return out, nil
}
