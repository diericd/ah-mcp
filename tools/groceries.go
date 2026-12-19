package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/mrserzhan/ah-mcp/groceries"
)

// GroceriesInstructions is the server instruction text when the groceries tools are on.
const GroceriesInstructions = "Grocery agent: for a weekly grocery run, get the `groceries` prompt (or read " +
	"groceries://guide) and follow it. groceries_* tools hold the household memory: orders, runs, " +
	"proposals, learnings, rules and recipes. Never check out an order: the user pays in the app."

// RegisterGroceriesTools registers the groceries memory tools, the groceries prompt and the
// recipe and context resources. promptPath is a markdown file with the agent's instructions;
// it holds household details, so it stays outside the binary and the repo.
func RegisterGroceriesTools(s *server.MCPServer, st *groceries.Store, promptPath string) {
	g := &grocTools{s: s, st: st, promptPath: promptPath}
	g.memoryTools()
	g.planTools()
	g.orderTools()
	g.recipeTools()
	g.prompt()
}

type grocTools struct {
	s          *server.MCPServer
	st         *groceries.Store
	promptPath string
}

func lines(l []string, err error) (*mcp.CallToolResult, error) {
	if err != nil {
		return errResult(strings.TrimSpace(strings.Join(append(l, err.Error()), "\n"))), nil
	}
	if len(l) == 0 {
		return mcp.NewToolResultText("(no output)"), nil
	}
	return mcp.NewToolResultText(strings.Join(l, "\n")), nil
}

// rawJSON returns argument key as JSON text, whether it came as a native value or a JSON string.
func rawJSON(req mcp.CallToolRequest, key string) (string, error) {
	v, ok := req.GetArguments()[key]
	if !ok || v == nil {
		return "", fmt.Errorf("%s is required", key)
	}
	if s, isStr := v.(string); isStr {
		s = strings.TrimSpace(s)
		if json.Valid([]byte(s)) {
			return s, nil
		}
		return "", fmt.Errorf("%s must be JSON", key)
	}
	b, err := json.Marshal(v)
	return string(b), err
}

func argString(req mcp.CallToolRequest, key string) string {
	v, _ := req.GetArguments()[key].(string)
	return strings.TrimSpace(v)
}

func argBool(req mcp.CallToolRequest, key string) bool {
	switch v := req.GetArguments()[key].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

func argIDs(req mcp.CallToolRequest, key string) ([]int64, error) {
	arr, err := parseArray(key, req.GetArguments()[key])
	if err != nil {
		return nil, err
	}
	out := make([]int64, 0, len(arr))
	for i, v := range arr {
		n, err := toInt(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("%s[%d] must be a positive product id", key, i)
		}
		out = append(out, int64(n))
	}
	return out, nil
}

func (g *grocTools) memoryTools() {
	g.s.AddTool(mcp.NewTool("groceries_context",
		mcp.WithTitleAnnotation("Groceries: Memory Digest"),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDescription("Plain-text digest of the household memory for the start of a run: config, binding rules and facts, "+
			"taste signals, pantry, slot rejects, kit extras, the last 2 runs and the removal trend. "+
			"Rows under '== rules+facts' override defaults in the groceries prompt."),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return lines(g.st.Context(ctx))
	})

	g.s.AddTool(mcp.NewTool("groceries_query",
		mcp.WithTitleAnnotation("Groceries: Read-only SQL"),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDescription("Run one read-only SQL statement on the groceries database and get rows as JSON. "+
			"Read learnings from the active_learning view, never the learning table. "+
			"Without sql it returns the schema (one line per table: name(col,...))."),
		mcp.WithString("sql", mcp.Description("One SELECT (or WITH) statement.")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		q := argString(req, "sql")
		if q == "" {
			return lines(g.st.Schema(ctx))
		}
		rows, err := g.st.Query(ctx, q)
		if err != nil {
			return errResult(err.Error()), nil
		}
		return jsonResult(rows)
	})

	g.s.AddTool(mcp.NewTool("groceries_start_run",
		mcp.WithTitleAnnotation("Groceries: Start Run"),
		mcp.WithDescription("Create a run row for this grocery run and return its run_id. slot is the delivery date of the target order."),
		mcp.WithString("mode", mcp.Required(), mcp.Enum("manual", "auto", "dry")),
		mcp.WithString("slot", mcp.Required(), mcp.Description("Delivery date YYYY-MM-DD.")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, err := g.st.StartRun(ctx, argString(req, "mode"), argString(req, "slot"))
		if err != nil {
			return errResult(err.Error()), nil
		}
		return jsonResult(map[string]int64{"run_id": id})
	})

	g.s.AddTool(mcp.NewTool("groceries_finish_run",
		mcp.WithTitleAnnotation("Groceries: Finish Run"),
		mcp.WithDescription("Stamp the run as finished."),
		mcp.WithNumber("run_id", mcp.Required()),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, err := argInt(req, "run_id", 0)
		if err != nil || id <= 0 {
			return errResult("run_id is required"), nil
		}
		if err := g.st.FinishRun(ctx, int64(id)); err != nil {
			return errResult(err.Error()), nil
		}
		return mcp.NewToolResultText(fmt.Sprintf("finished: run %d", id)), nil
	})

	g.s.AddTool(mcp.NewTool("groceries_insert",
		mcp.WithTitleAnnotation("Groceries: Insert Rows"),
		mcp.WithDescription("Insert rows into one table: meal, meal_ingredient, proposed_item, surprise, kit_extra, "+
			"preexisting_item, product (upsert, send only the fields you have) or config. "+
			"Rows are an array of objects keyed by column name (see groceries_query without sql). "+
			"Returns the count and the new rowids in input order (meal rowid = meal_id). "+
			"Learnings go through groceries_add_learning."),
		mcp.WithString("table", mcp.Required()),
		mcp.WithArray("rows", mcp.Required(), mcp.Items(map[string]any{"type": "object"})),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		rows, err := rawJSON(req, "rows")
		if err != nil {
			return errResult(err.Error()), nil
		}
		n, ids, err := g.st.Insert(ctx, argString(req, "table"), rows)
		if err != nil {
			return errResult(err.Error()), nil
		}
		return jsonResult(map[string]any{"rows": n, "rowids": ids})
	})

	g.s.AddTool(mcp.NewTool("groceries_update",
		mcp.WithTitleAnnotation("Groceries: Update One Row"),
		mcp.WithDescription("Set whitelisted columns on one row. Tables and keys: run (run_id: order_id, status, auth_ok, notes), "+
			"meal (meal_id: cooked, feedback, title, cuisine, is_vegetarian, season_tag, est_minutes), "+
			"meal_ingredient (rowid: product_id, matched, quantity, optional, raw_name), "+
			"proposed_item (rowid: is_available, quantity, reason), product (product_id: title, is_vegetarian, category, sub_category, unit_size), "+
			"config (key: value; objects and arrays are stored as JSON, e.g. the full standing_order array)."),
		mcp.WithString("table", mcp.Required()),
		mcp.WithString("key", mcp.Required(), mcp.Description("Key value of the row: run_id, meal_id, rowid, product_id or config key.")),
		mcp.WithObject("set", mcp.Required(), mcp.Description(`Columns to set, e.g. {"cooked": 1, "feedback": "lekker"}.`)),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		raw, err := rawJSON(req, "set")
		if err != nil {
			return errResult(err.Error()), nil
		}
		var set map[string]any
		if err := json.Unmarshal([]byte(raw), &set); err != nil {
			return errResult("set must be an object"), nil
		}
		var key any = req.GetArguments()["key"]
		if s, ok := key.(string); ok && argString(req, "table") != "config" {
			if n, err := toInt(s); err == nil {
				key = n
			}
		}
		if f, ok := key.(float64); ok {
			key = int64(f)
		}
		n, err := g.st.Update(ctx, argString(req, "table"), key, set)
		if err != nil {
			return errResult(err.Error()), nil
		}
		return jsonResult(map[string]int64{"rows": n})
	})

	g.s.AddTool(mcp.NewTool("groceries_add_learning",
		mcp.WithTitleAnnotation("Groceries: Add Learning"),
		mcp.WithDescription("Write learning rows. Each: scope (product|category|cuisine|general), ref (product id, category or cuisine; "+
			"required unless general), signal (avoid|prefer|never_surprise|qty_pref|note|pantry), kind (fact|rule|preference, default "+
			"preference; only preference decays, weight >= 0.2), detail, weight, run_id. A newer row replaces older live rows of the same "+
			"(scope, ref, family): taste = avoid|prefer|never_surprise, qty = qty_pref, pantry. "+
			"\"Always buy X\" belongs in config standing_order, not here."),
		mcp.WithArray("rows", mcp.Required(), mcp.Items(map[string]any{"type": "object"})),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		rows, err := rawJSON(req, "rows")
		if err != nil {
			return errResult(err.Error()), nil
		}
		return lines(g.st.AddLearning(ctx, rows))
	})
}

func (g *grocTools) planTools() {
	g.s.AddTool(mcp.NewTool("groceries_restock",
		mcp.WithTitleAnnotation("Groceries: Restock Proposals"),
		mcp.WithDescription("Recompute the restock model from delivered orders and list what is due by the slot: "+
			"'propose <id> qty <n> ...' lines (high confidence first, max 8), 'still buying?' lines and blocked ids. "+
			"A past slot is a what-if and leaves the model unchanged."),
		mcp.WithString("slot", mcp.Required(), mcp.Description("Delivery date YYYY-MM-DD.")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return lines(g.st.Restock(ctx, argString(req, "slot")))
	})

	g.s.AddTool(mcp.NewTool("groceries_plan_base",
		mcp.WithTitleAnnotation("Groceries: Standing Order and Toddler Snack"),
		mcp.WithDescription("Evaluate config standing_order and toddler for the slot. "+
			"With run_id it also records every single-id standing line as a proposed_item (source usual); "+
			"entries with several ids (e.g. flavours) come back with recorded=false for you to spread over the ids. "+
			"An avg_qty line is final: groceries_build_payload does not raise it to the restock qty."),
		mcp.WithString("slot", mcp.Required(), mcp.Description("Delivery date YYYY-MM-DD.")),
		mcp.WithNumber("run_id", mcp.Description("Run to record the standing lines on.")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		slot := argString(req, "slot")
		runID, err := argInt(req, "run_id", 0)
		if err != nil {
			return errResult(err.Error()), nil
		}
		standing, err := g.st.StandingOrder(ctx, slot)
		if err != nil {
			return errResult(err.Error()), nil
		}
		type line struct {
			groceries.StandingLine
			Recorded bool `json:"recorded"`
		}
		out := make([]line, 0, len(standing))
		var rows []map[string]any
		for _, l := range standing {
			rec := runID > 0 && !l.Skipped && len(l.IDs) == 1 && l.Qty > 0
			if rec {
				rows = append(rows, map[string]any{"run_id": runID, "product_id": l.IDs[0], "quantity": l.Qty,
					"source": "usual", "source_ref": l.Label, "reason": l.Reason})
			}
			out = append(out, line{l, rec})
		}
		if len(rows) > 0 {
			b, _ := json.Marshal(rows)
			if _, _, err := g.st.Insert(ctx, "proposed_item", string(b)); err != nil {
				return errResult("recording standing lines: " + err.Error()), nil
			}
		}
		toddler, err := g.st.Toddler(ctx, slot)
		if err != nil {
			return errResult(err.Error()), nil
		}
		return jsonResult(map[string]any{"standing_order": out, "toddler_snack": toddler})
	})

	g.s.AddTool(mcp.NewTool("groceries_filter_rejects",
		mcp.WithTitleAnnotation("Groceries: Filter Slot Rejects"),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDescription("Split product ids into skip (a fresh slot reject: 2+ rejects or seen within 28 days, not landed since; "+
			"with its substitute if known) and keep."),
		mcp.WithArray("product_ids", mcp.Required(), mcp.Items(map[string]any{"type": "number"})),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ids, err := argIDs(req, "product_ids")
		if err != nil {
			return errResult(err.Error()), nil
		}
		skip, keep, err := g.st.FilterRejects(ctx, ids)
		if err != nil {
			return errResult(err.Error()), nil
		}
		return jsonResult(map[string]any{"skip": skip, "keep": keep})
	})

	g.s.AddTool(mcp.NewTool("groceries_slot_reject",
		mcp.WithTitleAnnotation("Groceries: Record Slot Reject"),
		mcp.WithDescription("Record (or count again) a product the delivery slot does not deliver. groceries_write_order records "+
			"rejects itself; use this for not_delivered verdicts from reconcile or a substitute id."),
		mcp.WithNumber("product_id", mcp.Required()),
		mcp.WithNumber("substitute_id"),
		mcp.WithString("kind", mcp.Enum("silent_reject", "zero_available", "not_delivered")),
		mcp.WithString("note"),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		pid, err := argInt(req, "product_id", 0)
		if err != nil {
			return errResult(err.Error()), nil
		}
		sub, err := argInt(req, "substitute_id", 0)
		if err != nil {
			return errResult(err.Error()), nil
		}
		return lines(g.st.SlotReject(ctx, int64(pid), int64(sub), argString(req, "kind"), argString(req, "note")))
	})

	g.s.AddTool(mcp.NewTool("groceries_build_payload",
		mcp.WithTitleAnnotation("Groceries: Build Order Payload"),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDescription("Merge the run's proposed_item rows into the order write: one line per product id at the highest qty "+
			"over its sources (a standing-order avg qty is final), slot rejects replaced by their substitute or dropped, "+
			"pre-existing lines only raised, never lowered. Rows with is_available=0 and user_prefill rows are left out. "+
			"Record preexisting_item rows first. groceries_write_order calls this itself when it gets no items."),
		mcp.WithNumber("run_id", mcp.Required()),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		runID, err := argInt(req, "run_id", 0)
		if err != nil || runID <= 0 {
			return errResult("run_id is required"), nil
		}
		p, err := g.st.BuildPayload(ctx, int64(runID))
		if err != nil {
			return errResult(err.Error()), nil
		}
		return jsonResult(p)
	})
}

// call runs another registered tool in-process and returns its text.
func (g *grocTools) call(ctx context.Context, name string, args map[string]any) (string, error) {
	t := g.s.GetTool(name)
	if t == nil {
		return "", fmt.Errorf("tool %s is not registered", name)
	}
	var req mcp.CallToolRequest
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := t.Handler(ctx, req)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	if res.IsError {
		return "", errors.New(b.String())
	}
	return b.String(), nil
}

func (g *grocTools) orderTools() {
	g.s.AddTool(mcp.NewTool("groceries_sync_orders",
		mcp.WithTitleAnnotation("Groceries: Sync Orders From AH"),
		mcp.WithDescription("Fetch past orders from AH and store them, then fetch and store the lines of every DELIVERED order "+
			"that has none yet. Run it before groceries_reconcile and groceries_restock."),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		list, err := g.call(ctx, "ah_get_past_orders", map[string]any{"limit": 20})
		if err != nil {
			return errResult("ah_get_past_orders: " + err.Error()), nil
		}
		out, err := g.st.Ingest(ctx, list)
		if err != nil {
			return lines(out, err)
		}
		missing, err := g.st.Query(ctx, `SELECT s.order_id FROM order_snapshot s WHERE status='DELIVERED'
			AND NOT EXISTS (SELECT 1 FROM order_item i WHERE i.order_id=s.order_id) ORDER BY s.slot_date DESC`)
		if err != nil {
			return lines(out, err)
		}
		for _, row := range missing {
			id := row["order_id"]
			det, err := g.call(ctx, "ah_get_order_details", map[string]any{"order_id": id})
			if err != nil {
				out = append(out, fmt.Sprintf("warn: order %v details: %v", id, err))
				continue
			}
			l, err := g.st.Ingest(ctx, det)
			out = append(out, l...)
			if err != nil {
				out = append(out, fmt.Sprintf("warn: order %v: %v", id, err))
			}
		}
		gap, err := g.st.Query(ctx, `SELECT a.slot_date AS from_date, b.slot_date AS to_date FROM
			(SELECT slot_date, row_number() OVER (ORDER BY slot_date) n FROM order_snapshot WHERE status='DELIVERED') a
			JOIN (SELECT slot_date, row_number() OVER (ORDER BY slot_date) n FROM order_snapshot WHERE status='DELIVERED') b ON b.n=a.n+1
			WHERE julianday(b.slot_date)-julianday(a.slot_date) > 7
			  AND NOT EXISTS (SELECT 1 FROM order_snapshot c WHERE c.status='CANCELLED' AND c.slot_date > a.slot_date AND c.slot_date < b.slot_date)
			  AND b.slot_date >= date('now','-35 days')`)
		if err == nil {
			for _, r := range gap {
				out = append(out, fmt.Sprintf("gap: no delivery between %v and %v (missed delivery or a store run skews restock)", r["from_date"], r["to_date"]))
			}
		}
		return lines(out, nil)
	})

	g.s.AddTool(mcp.NewTool("groceries_reconcile",
		mcp.WithTitleAnnotation("Groceries: Reconcile Run"),
		mcp.WithDescription("Diff a run's proposals against its DELIVERED order: final_item, run_diff, meal.chosen, surprise.accepted, "+
			"and one decay of preference learnings. Prints verdicts, hit rate and the removed / qty_changed / added_by_david lines "+
			"to learn from. Writes no learning itself. A SAFETY VALVE line means: write no learning for that run."),
		mcp.WithNumber("run_id", mcp.Required()),
		mcp.WithBoolean("force", mcp.Description("Redo an already reconciled run (decay is not applied twice).")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		runID, err := argInt(req, "run_id", 0)
		if err != nil || runID <= 0 {
			return errResult("run_id is required"), nil
		}
		return lines(g.st.Reconcile(ctx, int64(runID), argBool(req, "force")))
	})

	g.s.AddTool(mcp.NewTool("groceries_write_order",
		mcp.WithTitleAnnotation("Groceries: Write Run To Order"),
		mcp.WithDescription("Write the run to the AH order through ah_update_order_items and book the outcome: rejected ids get a slot "+
			"reject and is_available=0 on their proposals, sold-out ids get is_available=0, landed ids clear their slot reject. "+
			"Without items it sends groceries_build_payload(run_id). Quantities are absolute. "+
			"It never checks out: the order stays open for the user."),
		mcp.WithNumber("run_id", mcp.Required()),
		mcp.WithNumber("order_id", mcp.Required(), mcp.Description("Modifiable order id; reopened if it is not the active one.")),
		mcp.WithArray("items", mcp.Description(`Optional explicit lines [{"product_id": 1, "quantity": 2}] (e.g. substitutes, or qty 0 to zero your own rejects).`),
			mcp.Items(itemSchema("product_id", "quantity"))),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		runID, err := argInt(req, "run_id", 0)
		if err != nil || runID <= 0 {
			return errResult("run_id is required"), nil
		}
		orderID, err := argInt(req, "order_id", 0)
		if err != nil || orderID <= 0 {
			return errResult("order_id is required"), nil
		}
		var items any = req.GetArguments()["items"]
		var payload *groceries.Payload
		if items == nil {
			payload, err = g.st.BuildPayload(ctx, int64(runID))
			if err != nil {
				return errResult(err.Error()), nil
			}
			if len(payload.Items) == 0 {
				return jsonResult(map[string]any{"payload": payload, "note": "nothing to send"})
			}
			items = payload.Items
		}
		raw, err := g.call(ctx, "ah_update_order_items", map[string]any{"order_id": orderID, "items": toAny(items)})
		if err != nil {
			return errResult("ah_update_order_items: " + err.Error()), nil
		}
		var w groceries.WriteOutcome
		if err := json.Unmarshal([]byte(raw), &w); err != nil {
			return errResult("could not read the write result, nothing booked: " + err.Error() + "\n" + raw), nil
		}
		booked, err := g.st.RecordWrite(ctx, int64(runID), w)
		res := map[string]any{"result": json.RawMessage(raw), "booked": booked}
		if payload != nil {
			res["payload"] = payload
		}
		if err != nil {
			res["booking_error"] = err.Error()
		}
		return jsonResult(res)
	})
}

// toAny round-trips v through JSON so typed slices reach the handler as []any of map[string]any.
func toAny(v any) any {
	b, _ := json.Marshal(v)
	var out any
	json.Unmarshal(b, &out)
	return out
}

func (g *grocTools) recipeTools() {
	g.s.AddTool(mcp.NewTool("groceries_save_recipe",
		mcp.WithTitleAnnotation("Groceries: Save Recipe"),
		mcp.WithDescription("Store or replace a recipe (markdown). It is then readable from any client as groceries://recipe/<slug>."),
		mcp.WithString("slug", mcp.Required(), mcp.Description("kebab-case title")),
		mcp.WithString("title", mcp.Required()),
		mcp.WithString("markdown", mcp.Required()),
		mcp.WithNumber("meal_id"),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		meal, err := argInt(req, "meal_id", 0)
		if err != nil {
			return errResult(err.Error()), nil
		}
		slug := argString(req, "slug")
		if err := g.st.SaveRecipe(ctx, slug, argString(req, "title"), req.GetString("markdown", ""), int64(meal)); err != nil {
			return errResult(err.Error()), nil
		}
		return mcp.NewToolResultText("saved: groceries://recipe/" + slug), nil
	})

	g.s.AddTool(mcp.NewTool("groceries_get_recipe",
		mcp.WithTitleAnnotation("Groceries: Get Recipe"),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDescription("Without slug: list stored recipes. With slug: the recipe markdown."),
		mcp.WithString("slug"),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		slug := argString(req, "slug")
		if slug == "" {
			l, err := g.st.ListRecipes(ctx)
			if err != nil {
				return errResult(err.Error()), nil
			}
			return jsonResult(l)
		}
		r, err := g.st.GetRecipe(ctx, slug)
		if err != nil {
			return errResult(err.Error()), nil
		}
		return mcp.NewToolResultText(r.Markdown), nil
	})

	g.s.AddResourceTemplate(mcp.NewResourceTemplate("groceries://recipe/{slug}", "Recipe",
		mcp.WithTemplateDescription("A stored recipe, markdown."), mcp.WithTemplateMIMEType("text/markdown")),
		func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			slug := strings.TrimPrefix(req.Params.URI, "groceries://recipe/")
			r, err := g.st.GetRecipe(ctx, slug)
			if err != nil {
				return nil, err
			}
			return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, MIMEType: "text/markdown", Text: r.Markdown}}, nil
		})

	g.s.AddResource(mcp.NewResource("groceries://context", "Groceries memory digest",
		mcp.WithResourceDescription("Same text as groceries_context."), mcp.WithMIMEType("text/plain")),
		func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			l, err := g.st.Context(ctx)
			if err != nil {
				return nil, err
			}
			return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, MIMEType: "text/plain", Text: strings.Join(l, "\n")}}, nil
		})
}

// guide reads the prompt file fresh on every call, so an edit needs no restart.
func (g *grocTools) guide() (string, error) {
	if g.promptPath == "" {
		return "", errors.New("no grocery guide configured: set GROCERIES_PROMPT_PATH to the guide markdown")
	}
	b, err := os.ReadFile(g.promptPath)
	if err != nil {
		return "", fmt.Errorf("grocery guide: %w", err)
	}
	return string(b), nil
}

func (g *grocTools) prompt() {
	g.s.AddPrompt(mcp.NewPrompt("groceries",
		mcp.WithPromptDescription("Weekly grocery run: restock, standing order, meals, surprises, write the AH order, summary and recipes."),
		mcp.WithArgument("mode", mcp.ArgumentDescription("empty = real run, dry, reconcile, login or config")),
		mcp.WithArgument("constraints", mcp.ArgumentDescription("Free-text constraints for this run")),
	), func(ctx context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		text, err := g.guide()
		if err != nil {
			return nil, err
		}
		mode := strings.TrimSpace(req.Params.Arguments["mode"])
		if mode == "" {
			mode = "(none: real run)"
		}
		text += "\n\n---\nThis run: mode " + mode
		if c := strings.TrimSpace(req.Params.Arguments["constraints"]); c != "" {
			text += "; constraints: " + c
		}
		return mcp.NewGetPromptResult("Grocery run", []mcp.PromptMessage{
			mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent(text)),
		}), nil
	})

	g.s.AddResource(mcp.NewResource("groceries://guide", "Grocery agent guide",
		mcp.WithResourceDescription("The groceries prompt text, for clients that do not show MCP prompts."), mcp.WithMIMEType("text/markdown")),
		func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			text, err := g.guide()
			if err != nil {
				return nil, err
			}
			return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, MIMEType: "text/markdown", Text: text}}, nil
		})

	g.s.AddTool(mcp.NewTool("groceries_guide",
		mcp.WithTitleAnnotation("Groceries: Agent Guide"),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDescription("The full instructions for a grocery run (same text as the groceries prompt). Read it first when the user asks "+
			"to do the groceries, fill the AH order or plan meals."),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		text, err := g.guide()
		if err != nil {
			return errResult(err.Error()), nil
		}
		return mcp.NewToolResultText(text), nil
	})
}
