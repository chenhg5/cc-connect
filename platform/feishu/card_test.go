package feishu

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

func decodeRenderedCard(t *testing.T, card *core.Card) map[string]any {
	t.Helper()

	var got map[string]any
	if err := json.Unmarshal([]byte(renderCard(card, "")), &got); err != nil {
		t.Fatalf("renderCard JSON decode failed: %v", err)
	}
	return got
}

func TestRenderCardMap_EqualColumnsActionsUseColumnSet(t *testing.T) {
	buttons := []core.CardButton{
		core.PrimaryBtn("Session Management", "nav:/help session"),
		core.DefaultBtn("Agent Configuration", "nav:/help agent"),
		core.DefaultBtn("Tools & Automation", "nav:/help tools"),
		core.DefaultBtn("System", "nav:/help system"),
	}
	card := core.NewCard().ButtonsEqual(buttons...).Build()
	got := decodeRenderedCard(t, card)

	elements, ok := got["elements"].([]any)
	if !ok || len(elements) != 1 {
		t.Fatalf("elements = %#v, want one element", got["elements"])
	}
	columnSet, ok := elements[0].(map[string]any)
	if !ok {
		t.Fatalf("first element = %#v, want object", elements[0])
	}
	if tag := columnSet["tag"]; tag != "column_set" {
		t.Fatalf("tag = %#v, want column_set", tag)
	}
	columns, ok := columnSet["columns"].([]any)
	if !ok || len(columns) != len(buttons) {
		t.Fatalf("columns = %#v, want %d columns", columnSet["columns"], len(buttons))
	}

	for i, want := range buttons {
		col, ok := columns[i].(map[string]any)
		if !ok {
			t.Fatalf("column %d = %#v, want object", i, columns[i])
		}
		if width := col["width"]; width != "weighted" {
			t.Fatalf("column %d width = %#v, want weighted", i, width)
		}
		if weight := col["weight"]; weight != float64(1) {
			t.Fatalf("column %d weight = %#v, want 1", i, weight)
		}
		innerElems, ok := col["elements"].([]any)
		if !ok || len(innerElems) != 1 {
			t.Fatalf("column %d elements = %#v, want one button", i, col["elements"])
		}
		btn, ok := innerElems[0].(map[string]any)
		if !ok {
			t.Fatalf("column %d button = %#v, want object", i, innerElems[0])
		}
		if tag := btn["tag"]; tag != "button" {
			t.Fatalf("column %d tag = %#v, want button", i, tag)
		}
		text, ok := btn["text"].(map[string]any)
		if !ok || text["content"] != want.Text {
			t.Fatalf("column %d text = %#v, want %q", i, btn["text"], want.Text)
		}
		if btnType := btn["type"]; btnType != want.Type {
			t.Fatalf("column %d type = %#v, want %q", i, btnType, want.Type)
		}
		value, ok := btn["value"].(map[string]any)
		if !ok || value["action"] != want.Value {
			t.Fatalf("column %d value = %#v, want %q", i, btn["value"], want.Value)
		}
	}
}

func TestRenderCardMap_TwoEqualColumnsUseBisectAndCenteredButtons(t *testing.T) {
	buttons := []core.CardButton{
		core.PrimaryBtn("Session Management", "nav:/help session"),
		core.DefaultBtn("Agent Configuration", "nav:/help agent"),
	}
	card := core.NewCard().ButtonsEqual(buttons...).Build()
	got := decodeRenderedCard(t, card)

	elements, ok := got["elements"].([]any)
	if !ok || len(elements) != 1 {
		t.Fatalf("elements = %#v, want one element", got["elements"])
	}
	columnSet, ok := elements[0].(map[string]any)
	if !ok {
		t.Fatalf("first element = %#v, want object", elements[0])
	}
	if flexMode := columnSet["flex_mode"]; flexMode != "bisect" {
		t.Fatalf("flex_mode = %#v, want bisect", flexMode)
	}
	columns, ok := columnSet["columns"].([]any)
	if !ok || len(columns) != len(buttons) {
		t.Fatalf("columns = %#v, want %d columns", columnSet["columns"], len(buttons))
	}
	for i := range buttons {
		col, ok := columns[i].(map[string]any)
		if !ok {
			t.Fatalf("column %d = %#v, want object", i, columns[i])
		}
		if align := col["horizontal_align"]; align != "center" {
			t.Fatalf("column %d horizontal_align = %#v, want center", i, align)
		}
		innerElems, ok := col["elements"].([]any)
		if !ok || len(innerElems) != 1 {
			t.Fatalf("column %d elements = %#v, want one button", i, col["elements"])
		}
		btn, ok := innerElems[0].(map[string]any)
		if !ok {
			t.Fatalf("column %d button = %#v, want object", i, innerElems[0])
		}
		if width := btn["width"]; width != "fill" {
			t.Fatalf("column %d button width = %#v, want fill", i, width)
		}
	}
}

func TestRenderCardMap_DefaultActionsStayActionRow(t *testing.T) {
	buttons := []core.CardButton{
		core.PrimaryBtn("Yes", "act:/yes"),
		core.DefaultBtn("No", "act:/no"),
	}
	card := core.NewCard().Buttons(buttons...).Build()
	got := decodeRenderedCard(t, card)

	elements, ok := got["elements"].([]any)
	if !ok || len(elements) != 1 {
		t.Fatalf("elements = %#v, want one element", got["elements"])
	}
	actionRow, ok := elements[0].(map[string]any)
	if !ok {
		t.Fatalf("first element = %#v, want object", elements[0])
	}
	if tag := actionRow["tag"]; tag != "action" {
		t.Fatalf("tag = %#v, want action", tag)
	}
	actions, ok := actionRow["actions"].([]any)
	if !ok || len(actions) != len(buttons) {
		t.Fatalf("actions = %#v, want %d buttons", actionRow["actions"], len(buttons))
	}
	for i, want := range buttons {
		btn, ok := actions[i].(map[string]any)
		if !ok {
			t.Fatalf("button %d = %#v, want object", i, actions[i])
		}
		if tag := btn["tag"]; tag != "button" {
			t.Fatalf("button %d tag = %#v, want button", i, tag)
		}
		text, ok := btn["text"].(map[string]any)
		if !ok || text["content"] != want.Text {
			t.Fatalf("button %d text = %#v, want %q", i, btn["text"], want.Text)
		}
		if btnType := btn["type"]; btnType != want.Type {
			t.Fatalf("button %d type = %#v, want %q", i, btnType, want.Type)
		}
		value, ok := btn["value"].(map[string]any)
		if !ok || value["action"] != want.Value {
			t.Fatalf("button %d value = %#v, want %q", i, btn["value"], want.Value)
		}
	}
}

func TestRenderCardMap_DeleteModeUsesCheckerForm(t *testing.T) {
	card := core.NewCard().
		Title("删除会话", "carmine").
		ListItemBtn("☑ **1.** One · **10** msgs · 03-13 20:00", "已选择", "primary", "act:/delete-mode toggle session-1").
		ListItemBtn("▶ **2.** Active · **30** msgs · 03-13 20:01", "当前会话", "primary", "act:/delete-mode noop session-2").
		ListItemBtn("◻ **3.** Three · **20** msgs · 03-13 20:02", "选择", "default", "act:/delete-mode toggle session-3").
		Note("2 selected").
		Buttons(
			core.DangerBtn("删除已选", "act:/delete-mode confirm"),
			core.DefaultBtn("取消", "act:/delete-mode cancel"),
		).
		Buttons(core.DefaultBtn("下一页 →", "act:/delete-mode page 2")).
		Build()

	got := decodeRenderedCard(t, card)
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal rendered card failed: %v", err)
	}
	s := string(raw)
	if !strings.Contains(s, `"tag":"form"`) || !strings.Contains(s, `"tag":"checker"`) {
		t.Fatalf("expected form+checker rendering, got %s", s)
	}
	if got := strings.Count(s, `"tag":"checker"`); got != 2 {
		t.Fatalf("checker count = %d, want 2, got %s", got, s)
	}
	if !strings.Contains(s, deleteModeCheckerName("session-1")) {
		t.Fatalf("selectable session checker missing, got %s", s)
	}
	if strings.Contains(s, deleteModeCheckerName("session-2")) {
		t.Fatalf("active session should not render checker, got %s", s)
	}
	if !strings.Contains(s, deleteModeCheckerName("session-3")) {
		t.Fatalf("second selectable session checker missing, got %s", s)
	}
	activeIdx := strings.Index(s, `▶ **2.** Active`)
	firstIdx := strings.Index(s, deleteModeCheckerName("session-1"))
	thirdIdx := strings.Index(s, deleteModeCheckerName("session-3"))
	if activeIdx < 0 || firstIdx < 0 || thirdIdx < 0 {
		t.Fatalf("missing expected order markers in rendered card: %s", s)
	}
	if !(firstIdx < activeIdx && activeIdx < thirdIdx) {
		t.Fatalf("row order changed unexpectedly, got %s", s)
	}
	if !strings.Contains(s, `"name":"delete_mode_form"`) {
		t.Fatalf("expected form name for feishu validation, got %s", s)
	}
	if !strings.Contains(s, `"name":"delete_mode_submit"`) || !strings.Contains(s, `"name":"delete_mode_cancel"`) {
		t.Fatalf("expected button names inside form, got %s", s)
	}
	if !strings.Contains(s, `"form_action_type":"submit"`) || !strings.Contains(s, `act:/delete-mode form-submit`) {
		t.Fatalf("expected form submit action, got %s", s)
	}
	if strings.Contains(s, `act:/delete-mode toggle`) {
		t.Fatalf("expected no toggle buttons in rendered card, got %s", s)
	}
}

func TestRenderCardMap_InjectsSessionKeyIntoCallbacks(t *testing.T) {
	card := core.NewCard().
		Buttons(core.PrimaryBtn("Open", "nav:/help session")).
		ListItem("Choose", "Confirm", "act:/confirm").
		Select("Pick one", []core.CardSelectOption{{Text: "A", Value: "askq:0:1"}}, "").
		Build()

	got := renderCardMap(card, "feishu:oc_chat:root:om_root")
	elements, ok := got["elements"].([]map[string]any)
	if !ok || len(elements) != 3 {
		t.Fatalf("elements = %#v, want 3 elements", got["elements"])
	}

	actionRow := elements[0]
	actions := actionRow["actions"].([]map[string]any)
	firstButton := actions[0]
	value := firstButton["value"].(map[string]string)
	if value["session_key"] != "feishu:oc_chat:root:om_root" {
		t.Fatalf("button session_key = %#v, want thread session key", value["session_key"])
	}

	listRow := elements[1]
	columns := listRow["columns"].([]map[string]any)
	actionCol := columns[1]
	listBtn := actionCol["elements"].([]map[string]any)[0]
	listValue := listBtn["value"].(map[string]string)
	if listValue["session_key"] != "feishu:oc_chat:root:om_root" {
		t.Fatalf("list item session_key = %#v, want thread session key", listValue["session_key"])
	}

	selectRow := elements[2]
	selectActions := selectRow["actions"].([]map[string]any)
	selectValue := selectActions[0]["value"].(map[string]string)
	if selectValue["session_key"] != "feishu:oc_chat:root:om_root" {
		t.Fatalf("select session_key = %#v, want thread session key", selectValue["session_key"])
	}
}

// TestRenderCardMap_CollapsiblePanelUsesCardV1Padding guards the unified task
// card: this renderer emits Card JSON 1.0, whose collapsible_panel only accepts
// one or four padding values ([0,28]px). The 2.0-style two-value shorthand
// ("4px 8px") makes every card update fail with 230099 / ErrCode 10002 /
// "invalid padding", freezing the progress card and dropping the final reply
// to a plain message.
func TestRenderCardMap_CollapsiblePanelUsesCardV1Padding(t *testing.T) {
	card := &core.Card{
		Header: &core.CardHeader{Title: "⏳ 正在处理 · 0:29", Color: "blue"},
		Elements: []core.CardElement{
			core.CardMarkdown{Content: "**排查中** · 中文命令 /tmp/脚本.js ✅"},
			core.CardCollapsible{
				Title:    "排查过程 · 2 步",
				Lines:    []string{"第 1 步 · grep 中文关键词 ✅", "第 2 步 · 输出 emoji 🚀"},
				Expanded: true,
			},
			core.CardActions{Buttons: []core.CardButton{core.Btn("⏹ 停止", "danger", "cmd:/stop")}},
		},
	}

	raw := renderCard(card, "feishu:oc_chat:root:om_root")
	if !utf8.ValidString(raw) {
		t.Fatalf("rendered card is not valid UTF-8: %q", raw)
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("renderCard JSON decode failed: %v", err)
	}
	elements, ok := got["elements"].([]any)
	if !ok || len(elements) != 3 {
		t.Fatalf("elements = %#v, want 3 elements", got["elements"])
	}
	panel, ok := elements[1].(map[string]any)
	if !ok || panel["tag"] != "collapsible_panel" {
		t.Fatalf("elements[1] = %#v, want collapsible_panel", elements[1])
	}
	padding, ok := panel["padding"].(string)
	if !ok {
		t.Fatalf("panel padding = %#v, want string", panel["padding"])
	}
	if !isCardV1Padding(padding) {
		t.Fatalf("panel padding = %q, Card JSON 1.0 requires one or four <n>px values in [0,28]", padding)
	}
}

// isCardV1Padding reports whether s is a legal Card JSON 1.0 padding value:
// one value ("4px") or four values ("4px 8px 4px 8px"), each within [0,28]px.
func isCardV1Padding(s string) bool {
	parts := strings.Split(s, " ")
	if len(parts) != 1 && len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if !strings.HasSuffix(p, "px") {
			return false
		}
		n, err := strconv.Atoi(strings.TrimSuffix(p, "px"))
		if err != nil || n < 0 || n > 28 {
			return false
		}
	}
	return true
}

func TestRenderCardMap_CollapsibleStructuredRows(t *testing.T) {
	card := &core.Card{
		Elements: []core.CardElement{
			core.CardCollapsible{
				Title: "排查过程 · 2 步",
				Rows: []core.CardCollapsibleRow{
					{Name: "Bash", Text: "grep 门店导出日志"},
					{Text: "先查日志确认导出任务。"},
				},
				Expanded: true,
			},
		},
	}

	got := decodeRenderedCard(t, card)
	elements, ok := got["elements"].([]any)
	if !ok || len(elements) != 1 {
		t.Fatalf("elements = %#v, want one panel", got["elements"])
	}
	panel, ok := elements[0].(map[string]any)
	if !ok || panel["tag"] != "collapsible_panel" {
		t.Fatalf("element = %#v, want collapsible_panel", elements[0])
	}
	inner, ok := panel["elements"].([]any)
	if !ok || len(inner) != 2 {
		t.Fatalf("panel elements = %#v, want a row and a narrative", panel["elements"])
	}

	row, ok := inner[0].(map[string]any)
	if !ok || row["tag"] != "div" {
		t.Fatalf("row = %#v, want div", inner[0])
	}
	fields, ok := row["fields"].([]any)
	if !ok || len(fields) != 2 {
		t.Fatalf("fields = %#v, want name + text", row["fields"])
	}
	nameCell := fields[0].(map[string]any)["text"].(map[string]any)
	if content, _ := nameCell["content"].(string); !strings.Contains(content, "Bash") {
		t.Fatalf("name cell = %#v, want Bash", nameCell)
	}
	textCell := fields[1].(map[string]any)["text"].(map[string]any)
	if content, _ := textCell["content"].(string); !strings.Contains(content, "grep 门店导出日志") {
		t.Fatalf("text cell = %#v, want the step summary", textCell)
	}

	narrative, ok := inner[1].(map[string]any)
	if !ok || narrative["tag"] != "markdown" {
		t.Fatalf("narrative = %#v, want markdown", inner[1])
	}
}

func TestDropOldestProcessRow(t *testing.T) {
	card := &core.Card{Elements: []core.CardElement{
		core.CardCollapsible{Rows: []core.CardCollapsibleRow{{Name: "A"}, {Name: "B"}}},
	}}
	if !dropOldestProcessRow(card) {
		t.Fatal("dropOldestProcessRow() = false, want true")
	}
	panel, ok := card.Elements[0].(core.CardCollapsible)
	if !ok || len(panel.Rows) != 1 || panel.Rows[0].Name != "B" {
		t.Fatalf("panel rows = %+v, want the oldest row dropped", panel.Rows)
	}
	if dropOldestProcessRow(&core.Card{}) {
		t.Fatal("dropOldestProcessRow() on a row-less card = true, want false")
	}
}

func TestRenderCardTrimsProcessRowsOverBudget(t *testing.T) {
	long := strings.Repeat("长", 400)
	rows := make([]core.CardCollapsibleRow, 40)
	for i := range rows {
		rows[i] = core.CardCollapsibleRow{Name: "Bash", Text: long}
	}
	card := &core.Card{Elements: []core.CardElement{
		core.CardMarkdown{Content: "答案"},
		core.CardCollapsible{Title: "排查过程", Rows: rows},
	}}
	out := renderCard(card, "")
	if len(out) > maxTaskCardJSONBytes {
		t.Fatalf("rendered card = %d bytes, want <= %d", len(out), maxTaskCardJSONBytes)
	}
	panel, ok := card.Elements[1].(core.CardCollapsible)
	if !ok || len(panel.Rows) >= 40 {
		t.Fatalf("panel rows = %d, want the oldest rows trimmed", len(panel.Rows))
	}
	body, ok := card.Elements[0].(core.CardMarkdown)
	if !ok || body.Content != "答案" {
		t.Fatalf("body = %+v, want the answer kept intact", card.Elements[0])
	}
}

func TestRenderCardMapV2UnifiedStructure(t *testing.T) {
	card := &core.Card{
		Version: "2.0",
		Header:  &core.CardHeader{Title: "✅ 问答 · 已完成 · 0:45", Color: "green"},
		Elements: []core.CardElement{
			core.CardMarkdown{Content: "结论：**X**\n\n| a | b |\n|---|---|\n| 1 | 2 |"},
			core.CardCollapsible{
				Title:    "排查过程 · 1 步",
				Rows:     []core.CardCollapsibleRow{{Name: "Bash", Text: "grep"}},
				Expanded: false,
			},
			core.CardActions{Buttons: []core.CardButton{core.Btn("撤销知识库写入", "default", "kb-revert:keep:/tmp/x")}},
		},
	}
	got := decodeRenderedCard(t, card)
	if got["schema"] != "2.0" {
		t.Fatalf("schema = %#v, want 2.0", got["schema"])
	}
	if _, ok := got["elements"]; ok {
		t.Fatal("2.0 card must not carry top-level elements")
	}
	body, ok := got["body"].(map[string]any)
	if !ok {
		t.Fatalf("body = %#v, want an object", got["body"])
	}
	elems, ok := body["elements"].([]any)
	if !ok || len(elems) != 3 {
		t.Fatalf("body elements = %#v, want markdown + panel + button", body["elements"])
	}
	if md, ok := elems[0].(map[string]any); !ok || md["tag"] != "markdown" {
		t.Fatalf("first element = %#v, want markdown", elems[0])
	}
	if panel, ok := elems[1].(map[string]any); !ok || panel["tag"] != "collapsible_panel" {
		t.Fatalf("second element = %#v, want collapsible_panel", elems[1])
	}
	btn, ok := elems[2].(map[string]any)
	if !ok || btn["tag"] != "button" {
		t.Fatalf("third element = %#v, want button", elems[2])
	}
	behaviors, ok := btn["behaviors"].([]any)
	if !ok || len(behaviors) != 1 {
		t.Fatalf("button behaviors = %#v, want one callback", btn["behaviors"])
	}
	behavior := behaviors[0].(map[string]any)
	if behavior["type"] != "callback" {
		t.Fatalf("behavior type = %#v, want callback", behavior["type"])
	}
	value, ok := behavior["value"].(map[string]any)
	if !ok || value["action"] != "kb-revert:keep:/tmp/x" {
		t.Fatalf("behavior value = %#v, want the action", behavior["value"])
	}
}

func TestRenderCardMapV2StatusIcons(t *testing.T) {
	card := &core.Card{
		Version: "2.0",
		Elements: []core.CardElement{
			core.CardCollapsible{
				Title: "排查过程 · 2 步",
				Rows: []core.CardCollapsibleRow{
					{Name: "Bash", Text: "grep", Status: "done"},
					{Name: "Read", Text: "配置", Status: "running"},
				},
				Expanded: true,
			},
		},
	}
	got := decodeRenderedCard(t, card)
	body := got["body"].(map[string]any)
	elems := body["elements"].([]any)
	panel := elems[0].(map[string]any)
	rows := panel["elements"].([]any)
	rowLine := func(row any) string {
		cell := row.(map[string]any)
		if cell["tag"] == "column_set" {
			cell = cell["columns"].([]any)[0].(map[string]any)["elements"].([]any)[0].(map[string]any)
		}
		text, _ := cell["text"].(map[string]any)
		content, _ := text["content"].(string)
		return content
	}
	if got := rowLine(rows[0]); !strings.Contains(got, "✓") || !strings.Contains(got, "Bash") {
		t.Fatalf("first row = %q, want muted ✓ Bash", got)
	}
	if got := rowLine(rows[1]); !strings.Contains(got, "◐") || !strings.Contains(got, "Read") {
		t.Fatalf("second row = %q, want muted ◐ Read", got)
	}
}

func TestRenderCardMapV2FooterRow(t *testing.T) {
	card := &core.Card{Version: "2.0", Elements: []core.CardElement{
		core.CardFooter{
			Text:   "deepseek-flash · ⏱ 31s",
			Button: &core.CardButton{Text: "撤销知识库写入", Value: "kb-revert:keep:/tmp/x"},
		},
	}}
	got := decodeRenderedCard(t, card)
	body := got["body"].(map[string]any)
	elems := body["elements"].([]any)
	row := elems[0].(map[string]any)
	if row["tag"] != "column_set" {
		t.Fatalf("footer = %#v, want column_set", row)
	}
	columns := row["columns"].([]any)
	if len(columns) != 2 {
		t.Fatalf("footer columns = %d, want 2", len(columns))
	}
	left := columns[0].(map[string]any)["elements"].([]any)[0].(map[string]any)
	text := left["content"].(string)
	if !strings.Contains(text, "deepseek-flash") || !strings.Contains(text, "grey") {
		t.Fatalf("footer text = %q, want grey model line", text)
	}
	right := columns[1].(map[string]any)["elements"].([]any)[0].(map[string]any)
	if right["tag"] != "button" {
		t.Fatalf("footer action = %#v, want button", right)
	}
	if _, ok := right["behaviors"].([]any); !ok {
		t.Fatalf("footer button = %#v, want callback behaviors", right)
	}
}

func TestRenderCardMapV2LongProcessRowIsSingleElement(t *testing.T) {
	// Above the column budget the panel must go back to one element per step;
	// a multi-column layout at this size is what triggered 11310.
	rows := make([]core.CardCollapsibleRow, maxColumnProcessRows+1)
	for i := range rows {
		rows[i] = core.CardCollapsibleRow{Name: "Bash", Text: "grep", Status: "done", Time: "0:12"}
	}
	card := &core.Card{Version: "2.0", Elements: []core.CardElement{
		core.CardCollapsible{Title: "p", Expanded: true, Rows: rows},
	}}
	got := decodeRenderedCard(t, card)
	body := got["body"].(map[string]any)
	panel := body["elements"].([]any)[0].(map[string]any)
	rowsOut := panel["elements"].([]any)
	if len(rowsOut) != len(rows) {
		t.Fatalf("panel elements = %d, want one element per step", len(rowsOut))
	}
	row := rowsOut[0].(map[string]any)
	if row["tag"] != "div" {
		t.Fatalf("row = %#v, want a single div", row)
	}
	line := row["text"].(map[string]any)["content"].(string)
	if !strings.Contains(line, "0:12") || !strings.Contains(line, "grey") || !strings.Contains(line, "Bash") || !strings.Contains(line, "grep") {
		t.Fatalf("row line = %q, want grey time + tool + summary", line)
	}
}

func TestRenderCardMapV2ProcessElementBudget(t *testing.T) {
	rows := make([]core.CardCollapsibleRow, 23)
	for i := range rows {
		rows[i] = core.CardCollapsibleRow{Name: "Bash", Text: "grep", Status: "done", Time: "0:12"}
	}
	card := &core.Card{Version: "2.0", Elements: []core.CardElement{
		core.CardCollapsible{Title: "排查过程 · 23 步", Rows: rows, Expanded: true},
	}}
	got := decodeRenderedCard(t, card)
	body := got["body"].(map[string]any)
	panel := body["elements"].([]any)[0].(map[string]any)
	if n := len(panel["elements"].([]any)); n != 23 {
		t.Fatalf("panel elements = %d, want 23 (one per step)", n)
	}
	for i, raw := range panel["elements"].([]any) {
		if tag := raw.(map[string]any)["tag"]; tag != "div" {
			t.Fatalf("step %d tag = %v, want single div (11310 guard)", i, tag)
		}
	}
	raw := renderCard(card, "")
	if len(raw) > maxTaskCardJSONBytes {
		t.Fatalf("card = %d bytes, want <= %d", len(raw), maxTaskCardJSONBytes)
	}
}

func TestRenderCardMapV2FooterButtonOnlyIsRightAligned(t *testing.T) {
	card := &core.Card{Version: "2.0", Elements: []core.CardElement{
		core.CardFooter{Button: &core.CardButton{Text: "撤销", Value: "kb-revert:keep:/tmp/x"}},
	}}
	got := decodeRenderedCard(t, card)
	body := got["body"].(map[string]any)
	row := body["elements"].([]any)[0].(map[string]any)
	columns := row["columns"].([]any)
	if len(columns) != 2 {
		t.Fatalf("columns = %d, want spacer + button", len(columns))
	}
	last := columns[len(columns)-1].(map[string]any)["elements"].([]any)[0].(map[string]any)
	if last["tag"] != "button" {
		t.Fatalf("last column = %#v, want the button", last)
	}
}

func TestRenderCardMapV1CardFooter(t *testing.T) {
	card := &core.Card{Elements: []core.CardElement{
		core.CardFooter{Text: "footer", Button: &core.CardButton{Text: "btn", Value: "v"}},
	}}
	got := decodeRenderedCard(t, card)
	elems := got["elements"].([]any)
	if len(elems) != 2 {
		t.Fatalf("elements = %d, want note + action", len(elems))
	}
	note := elems[0].(map[string]any)
	if note["tag"] != "note" {
		t.Fatalf("first = %#v, want note", note)
	}
	action := elems[1].(map[string]any)
	if action["tag"] != "action" {
		t.Fatalf("second = %#v, want action", action)
	}
}

// Small panels use the two-column layout so every summary starts at the same
// x (and wrapped summary lines stay under the command, not at the card edge).
func TestRenderCardMapV2ProcessRowsAlignSummaries(t *testing.T) {
	card := &core.Card{Version: "2.0", Elements: []core.CardElement{
		core.CardCollapsible{
			Title: "排查过程 · 2 步",
			Rows: []core.CardCollapsibleRow{
				{Name: "Bash", Text: "for kw in a b; do echo $kw; done 单确认校验", Status: "done", Time: "0:12"},
				{Name: "Log", Text: "单确认校验", Status: "done", Time: "0:13"},
				{Text: "两步都已完成。", Time: "0:14"},
			},
		},
	}}
	got := decodeRenderedCard(t, card)
	body := got["body"].(map[string]any)
	panel := body["elements"].([]any)[0].(map[string]any)
	rows := panel["elements"].([]any)
	if len(rows) != 3 {
		t.Fatalf("panel elements = %d, want 3", len(rows))
	}

	for i, wantText := range []string{"Bash", "Log"} {
		row, ok := rows[i].(map[string]any)
		if !ok || row["tag"] != "column_set" {
			t.Fatalf("step row %d = %#v, want column_set", i, rows[i])
		}
		columns := row["columns"].([]any)
		if len(columns) != 2 {
			t.Fatalf("step row %d columns = %d, want 2", i, len(columns))
		}
		prefix := columns[0].(map[string]any)["elements"].([]any)[0].(map[string]any)
		prefixText := prefix["text"].(map[string]any)["content"].(string)
		if !strings.Contains(prefixText, wantText) {
			t.Fatalf("prefix = %q, want tool %q", prefixText, wantText)
		}
		summary := columns[1].(map[string]any)["elements"].([]any)[0].(map[string]any)
		summaryText := summary["text"].(map[string]any)["content"].(string)
		if want := mutedMarkdown(cardTextForTest(i)); summaryText != want {
			t.Fatalf("summary %d = %q, want muted %q", i, summaryText, want)
		}
	}
	narrative, ok := rows[2].(map[string]any)
	if !ok || narrative["tag"] != "column_set" {
		t.Fatalf("narrative row = %#v, want column_set aligned with the steps", rows[2])
	}
	cols := narrative["columns"].([]any)
	prefix := cols[0].(map[string]any)["elements"].([]any)[0].(map[string]any)["text"].(map[string]any)["content"].(string)
	if !strings.Contains(prefix, "0:14") || !strings.Contains(prefix, "·") {
		t.Fatalf("narrative prefix = %q, want time + dot", prefix)
	}
	narrativeText := cols[1].(map[string]any)["elements"].([]any)[0].(map[string]any)["text"].(map[string]any)["content"].(string)
	if !strings.Contains(narrativeText, "两步都已完成。") {
		t.Fatalf("narrative text = %q, want the paragraph", narrativeText)
	}
}

func cardTextForTest(i int) string {
	if i == 0 {
		return "for kw in a b; do echo $kw; done 单确认校验"
	}
	return "单确认校验"
}

// The panel title renders as markdown so the whole header inherits the muted
// grey.
func TestRenderCardMapV2ProcessTitleIsMutedMarkdown(t *testing.T) {
	card := &core.Card{Version: "2.0", Elements: []core.CardElement{
		core.CardCollapsible{
			Title: "▶ 排查过程 · 1 步",
			Rows: []core.CardCollapsibleRow{
				{Name: "Bash", Text: "grep", Status: "done", Time: "0:12"},
			},
		},
	}}
	got := decodeRenderedCard(t, card)
	body := got["body"].(map[string]any)
	panel := body["elements"].([]any)[0].(map[string]any)
	headerTitle := panel["header"].(map[string]any)["title"].(map[string]any)
	if headerTitle["tag"] != "markdown" {
		t.Fatalf("panel title tag = %v, want markdown", headerTitle["tag"])
	}
	title := headerTitle["content"].(string)
	if !strings.Contains(title, "grey") || !strings.Contains(title, "排查过程") {
		t.Fatalf("panel title = %q, want muted grey + title", title)
	}
	elems := panel["elements"].([]any)
	if len(elems) != 1 {
		t.Fatalf("panel elements = %d, want only the step row", len(elems))
	}
	if tag := elems[0].(map[string]any)["tag"]; tag != "column_set" {
		t.Fatalf("step row = %v, want column_set", tag)
	}
}

func TestSetCardMode(t *testing.T) {
	p := &Platform{}
	p.SetCardMode(" unified ")
	if !p.unifiedCard.Load() {
		t.Fatal("unified mode not enabled")
	}
	p.SetCardMode("legacy")
	if p.unifiedCard.Load() {
		t.Fatal("legacy mode must disable unified session keys")
	}
	p.SetCardMode("")
	if p.unifiedCard.Load() {
		t.Fatal("empty card mode must fall back to legacy")
	}
}

// The 11310 budget must count narrative rows and the hint, not only named
// steps. 14 steps + 26 narratives exceeds the node budget and must fall back
// to the one-element-per-row layout.
func TestRenderCardMapV2ProcessNodeBudgetIncludesNarratives(t *testing.T) {
	rows := make([]core.CardCollapsibleRow, 0, 40)
	for i := 0; i < 14; i++ {
		rows = append(rows, core.CardCollapsibleRow{Name: "Bash", Text: "grep", Status: "done", Time: "0:12"})
	}
	for i := 0; i < 26; i++ {
		rows = append(rows, core.CardCollapsibleRow{Text: "叙述", Time: "0:13"})
	}
	card := &core.Card{Version: "2.0", Elements: []core.CardElement{
		core.CardCollapsible{Title: "排查过程 · 14 步", Rows: rows, Expanded: true},
	}}
	got := decodeRenderedCard(t, card)
	body := got["body"].(map[string]any)
	panel := body["elements"].([]any)[0].(map[string]any)
	elems := panel["elements"].([]any)
	if len(elems) != len(rows) {
		t.Fatalf("panel elements = %d, want %d (one per row)", len(elems), len(rows))
	}
	for i, raw := range elems {
		if tag := raw.(map[string]any)["tag"]; tag == "column_set" {
			t.Fatalf("row %d used a column_set despite the node budget; want single-line fallback", i)
		}
	}
}

func TestRenderCardMapV2HeaderTextTags(t *testing.T) {
	card := &core.Card{
		Version: "2.0",
		Header: &core.CardHeader{
			Title: "⏳ 正在处理 · 0:37",
			Color: "blue",
			Tags:  []core.CardHeaderTag{{Text: "进行中", Color: "blue"}},
		},
		Elements: []core.CardElement{core.CardMarkdown{Content: "x"}},
	}
	got := decodeRenderedCard(t, card)
	header, ok := got["header"].(map[string]any)
	if !ok {
		t.Fatalf("header = %#v, want an object", got["header"])
	}
	tags, ok := header["text_tag_list"].([]any)
	if !ok || len(tags) != 1 {
		t.Fatalf("text_tag_list = %#v, want one tag", header["text_tag_list"])
	}
	tag, ok := tags[0].(map[string]any)
	if !ok {
		t.Fatalf("tag = %#v, want an object", tags[0])
	}
	if tag["tag"] != "text_tag" || tag["color"] != "blue" {
		t.Fatalf("tag = %#v, want text_tag/blue", tag)
	}
	text, ok := tag["text"].(map[string]any)
	if !ok || text["tag"] != "plain_text" || text["content"] != "进行中" {
		t.Fatalf("tag text = %#v, want plain_text 进行中", tag["text"])
	}
	if tags, ok := header["text_tag_list"].([]any); !ok || len(tags) > 3 {
		t.Fatalf("tag count = %d, want <= 3", len(tags))
	}
}

func TestRenderCardMapV2CollapsibleTitleMarkdown(t *testing.T) {
	raw := "<font color='grey'>▶ 排查过程 · 1 步 · </font><font color='blue'>进行中</font><font color='grey'> · 展开/收起</font>"
	card := &core.Card{Version: "2.0", Elements: []core.CardElement{
		core.CardCollapsible{
			Title:         "▶ 排查过程 · 1 步 · 进行中 · 展开/收起",
			TitleMarkdown: raw,
			Rows:          []core.CardCollapsibleRow{{Name: "Bash", Text: "grep", Status: "done", Time: "0:12"}},
		},
	}}
	got := decodeRenderedCard(t, card)
	body := got["body"].(map[string]any)
	panel := body["elements"].([]any)[0].(map[string]any)
	title := panel["header"].(map[string]any)["title"].(map[string]any)["content"].(string)
	if title != raw {
		t.Fatalf("panel title = %q, want the raw markdown %q", title, raw)
	}
}
