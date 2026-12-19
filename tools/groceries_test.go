package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/mrserzhan/ah-mcp/groceries"
)

// grocServer registers the groceries tools next to stub AH tools that return canned JSON and
// record what they were sent.
func grocServer(t *testing.T, stubs map[string]func(args map[string]any) string) (*server.MCPServer, *groceries.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := groceries.Open(context.Background(), filepath.Join(dir, "g.db"), filepath.Join(dir, "logs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := server.NewMCPServer("test", "0")
	for name, fn := range stubs {
		fn := fn
		s.AddTool(mcp.NewTool(name), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fn(req.GetArguments())), nil
		})
	}
	guide := filepath.Join(dir, "guide.md")
	os.WriteFile(guide, []byte("# guide\nstep 1"), 0o600)
	RegisterGroceriesTools(s, st, guide)
	return s, st
}

func callText(t *testing.T, s *server.MCPServer, name string, args map[string]any) (string, bool) {
	t.Helper()
	tool := s.GetTool(name)
	if tool == nil {
		t.Fatalf("tool %s not registered", name)
	}
	var req mcp.CallToolRequest
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := tool.Handler(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func TestGroceriesWriteOrderBooksOutcome(t *testing.T) {
	var sent map[string]any
	s, st := grocServer(t, map[string]func(map[string]any) string{
		"ah_update_order_items": func(a map[string]any) string {
			sent = a
			return `{"order_id":77,"landed":[{"id":10,"qty":3}],"rejected":[20]}`
		},
	})
	out, isErr := callText(t, s, "groceries_start_run", map[string]any{"mode": "manual", "slot": "2099-01-02"})
	if isErr {
		t.Fatal(out)
	}
	out, isErr = callText(t, s, "groceries_insert", map[string]any{"table": "proposed_item", "rows": []any{
		map[string]any{"run_id": 1, "product_id": 10, "quantity": 1, "source": "meal"},
		map[string]any{"run_id": 1, "product_id": 10, "quantity": 3, "source": "restock"},
		map[string]any{"run_id": 1, "product_id": 20, "quantity": 1, "source": "meal"},
	}})
	if isErr {
		t.Fatal(out)
	}
	out, isErr = callText(t, s, "groceries_write_order", map[string]any{"run_id": 1, "order_id": 77})
	if isErr {
		t.Fatal(out)
	}
	if sent["order_id"] != 77 {
		t.Errorf("order_id sent %v, want 77", sent["order_id"])
	}
	items, _ := json.Marshal(sent["items"])
	if string(items) != `[{"product_id":10,"quantity":3},{"product_id":20,"quantity":1}]` {
		t.Errorf("items sent %s", items)
	}
	rows, err := st.Query(context.Background(), "SELECT product_id, reject_count FROM slot_reject")
	if err != nil || len(rows) != 1 || rows[0]["product_id"] != int64(20) {
		t.Errorf("slot_reject rows %v err %v, want 20", rows, err)
	}
	rows, _ = st.Query(context.Background(), "SELECT count(*) n FROM proposed_item WHERE product_id=20 AND is_available=0")
	if rows[0]["n"] != int64(1) {
		t.Errorf("rejected proposal not marked unavailable: %v", rows)
	}
	if !strings.Contains(out, `"booked"`) {
		t.Errorf("result lacks booked: %s", out)
	}
}

func TestGroceriesSyncOrders(t *testing.T) {
	var asked []any
	s, st := grocServer(t, map[string]func(map[string]any) string{
		"ah_get_past_orders": func(map[string]any) string {
			return `[{"id":5,"date":"2026-12-10","status_code":60,"total_price":100},{"id":6,"date":"2026-12-17","status_code":99}]`
		},
		"ah_get_order_details": func(a map[string]any) string {
			asked = append(asked, a["order_id"])
			return `{"id":5,"state":"DELIVERED","items":[{"product_id":595310,"quantity":2,"name":"tp","price":2.95}]}`
		},
	})
	out, isErr := callText(t, s, "groceries_sync_orders", nil)
	if isErr {
		t.Fatal(out)
	}
	if len(asked) != 1 || asked[0] != int64(5) {
		t.Errorf("details asked for %v, want only delivered order 5", asked)
	}
	rows, _ := st.Query(context.Background(), "SELECT order_id, product_id, quantity FROM order_item")
	if len(rows) != 1 || rows[0]["quantity"] != int64(2) {
		t.Errorf("order_item %v", rows)
	}
	// A second sync finds nothing missing.
	asked = nil
	callText(t, s, "groceries_sync_orders", nil)
	if len(asked) != 0 {
		t.Errorf("second sync asked details again: %v", asked)
	}
}

func TestGroceriesGuideAndPrompt(t *testing.T) {
	s, _ := grocServer(t, nil)
	out, isErr := callText(t, s, "groceries_guide", nil)
	if isErr || !strings.Contains(out, "step 1") {
		t.Errorf("guide: %q err=%v", out, isErr)
	}
	out, isErr = callText(t, s, "groceries_update", map[string]any{"table": "config", "key": "standing_order",
		"set": map[string]any{"value": []any{map[string]any{"label": "tp", "ids": []any{595310}, "min_qty": 1, "avg_qty": 1.5}}}})
	if isErr {
		t.Fatal(out)
	}
	out, isErr = callText(t, s, "groceries_plan_base", map[string]any{"slot": "2099-01-02"})
	if isErr || !strings.Contains(out, `"qty":2`) || !strings.Contains(out, `"final":true`) {
		t.Errorf("plan_base: %s", out)
	}
	out, isErr = callText(t, s, "groceries_update", map[string]any{"table": "run", "key": "1", "set": map[string]any{"bogus": 1}})
	if !isErr || !strings.Contains(out, "not updatable") {
		t.Errorf("bogus column accepted: %s", out)
	}
}
