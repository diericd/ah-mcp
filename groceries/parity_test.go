package groceries

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestParityWithDBSh runs the same commands through the groceries skill's db.sh and through this
// package, each on its own copy of a real database, and compares output and table contents.
// It runs only when GROCERIES_PARITY_DB (a database to copy) and GROCERIES_DBSH (db.sh) are set.
func TestParityWithDBSh(t *testing.T) {
	src, dbsh := os.Getenv("GROCERIES_PARITY_DB"), os.Getenv("GROCERIES_DBSH")
	if src == "" || dbsh == "" {
		t.Skip("set GROCERIES_PARITY_DB and GROCERIES_DBSH to run")
	}
	ctx := context.Background()
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.db"), filepath.Join(dir, "b.db")
	for _, dst := range []string{a, b} {
		copyDB(t, src, dst)
	}
	sh := func(args ...string) []string {
		cmd := exec.Command(dbsh, args...)
		cmd.Env = append(os.Environ(), "GROCERIES_DB="+a, "GROCERIES_LOGS="+filepath.Join(dir, "logs-a"))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("db.sh %v: %v\n%s", args, err, out)
		}
		return splitOut(string(out))
	}
	s, err := Open(ctx, b, filepath.Join(dir, "logs-b"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	same := func(name string, want, got []string) {
		t.Helper()
		w := strings.Join(want, "\n")
		w = strings.ReplaceAll(w, `db.sh t "`, `groceries_query "`)
		g := strings.Join(got, "\n")
		if w != g {
			t.Errorf("%s differs\n--- db.sh\n%s\n--- go\n%s", name, w, g)
		}
	}

	got, err := s.Context(ctx)
	if err != nil {
		t.Fatal(err)
	}
	same("context", sh("context"), got)

	slot := time.Now().AddDate(0, 0, 5).Format("2006-01-02")
	got, err = s.Restock(ctx, slot)
	if err != nil {
		t.Fatal(err)
	}
	same("restock "+slot, sh("restock", slot), got)
	got, err = s.Restock(ctx, "2026-10-01")
	if err != nil {
		t.Fatal(err)
	}
	same("restock past", sh("restock", "2026-10-01"), got)

	ids := queryInts(t, src, "SELECT product_id FROM slot_reject UNION SELECT product_id FROM product ORDER BY 1 LIMIT 400")
	skip, keep, err := s.FilterRejects(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	idj, _ := json.Marshal(ids)
	same("filter-rejects", sh("filter-rejects", string(idj)), FilterRejectsLines(skip, keep))

	for _, rid := range queryInts(t, src, "SELECT run_id FROM run WHERE status='reconciled' AND mode<>'dry' ORDER BY run_id") {
		got, err := s.Reconcile(ctx, rid, true)
		if err != nil {
			t.Fatalf("reconcile %d: %v", rid, err)
		}
		same(fmt.Sprintf("reconcile %d", rid), sh("reconcile", fmt.Sprint(rid), "--force"), got)
	}

	learn := `[{"scope":"product","ref":"595310","signal":"qty_pref","kind":"preference","weight":0.5,"detail":"parity prefer qty 1"},
{"scope":"general","ref":"parity","signal":"note","kind":"rule","detail":"parity rule"}]`
	got, err = s.AddLearning(ctx, learn)
	if err != nil {
		t.Fatal(err)
	}
	same("add-learning", shIn(t, dbsh, a, dir, learn, "add-learning", "-"), got)

	ingest := `[{"id":999000001,"date":"2099-01-02","status_code":10,"total_price":0},
{"id":999000001,"state":"OPEN","items":[{"product_id":595310,"quantity":1,"name":"parity tp","price":2.95},{"product_id":595310,"quantity":1},{"product_id":42,"quantity":2,"name":"parity new","price":1}]}]`
	got, err = s.Ingest(ctx, ingest)
	if err != nil {
		t.Fatal(err)
	}
	same("ingest", shIn(t, dbsh, a, dir, ingest, "ingest", "-"), got)

	got, err = s.SlotReject(ctx, 42, 595310, "not_delivered", "parity")
	if err != nil {
		t.Fatal(err)
	}
	same("slot-reject", sh("slot-reject", "42", "595310", "not_delivered", "parity"), got)
	line, err := s.SlotLanded(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	same("slot-landed", sh("slot-landed", "42"), []string{line})

	for _, table := range []string{"config", "run", "product", "order_snapshot", "order_item", "restock_model",
		"proposed_item", "final_item", "run_diff", "meal", "meal_ingredient", "surprise", "learning",
		"slot_reject", "kit_extra", "preexisting_item"} {
		q := "SELECT * FROM " + table + " ORDER BY 1,2"
		if table == "config" {
			q = "SELECT * FROM config ORDER BY 1"
		}
		if w, g := dumpTable(t, a, q), dumpTable(t, b, q); w != g {
			t.Errorf("table %s differs after the same commands", table)
		}
	}
}

func shIn(t *testing.T, dbsh, db, dir, input string, args ...string) []string {
	t.Helper()
	cmd := exec.Command(dbsh, args...)
	cmd.Env = append(os.Environ(), "GROCERIES_DB="+db, "GROCERIES_LOGS="+filepath.Join(dir, "logs-a"))
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("db.sh %v: %v\n%s", args, err, out)
	}
	return splitOut(string(out))
}

func splitOut(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

var stamp = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ`)

func dumpTable(t *testing.T, db, q string) string {
	t.Helper()
	out, err := exec.Command("sqlite3", "-json", db, q).Output()
	if err != nil {
		t.Fatalf("sqlite3 %s: %v", q, err)
	}
	return stamp.ReplaceAllString(string(out), "TS")
}

func queryInts(t *testing.T, db, q string) []int64 {
	t.Helper()
	out, err := exec.Command("sqlite3", db, q).Output()
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, l := range splitOut(string(out)) {
		var v int64
		fmt.Sscan(l, &v)
		ids = append(ids, v)
	}
	return ids
}

func copyDB(t *testing.T, src, dst string) {
	t.Helper()
	// VACUUM INTO gives a consistent copy that includes the WAL.
	if out, err := exec.Command("sqlite3", src, "VACUUM INTO '"+dst+"'").CombinedOutput(); err != nil {
		t.Fatalf("copy: %v %s", err, out)
	}
	f, _ := os.Open(dst)
	io.Copy(io.Discard, f)
	f.Close()
}
