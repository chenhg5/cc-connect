package feishu

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestRichCardLocales(t *testing.T) {
	tests := []struct {
		lang                                                core.Language
		working, done, failure, reasoning, tools, thinking  string
		placeholder, hidden, activity, toolStatus, runTests string
	}{
		{core.LangEnglish, "", "Done", "Error", "Reasoning", "Tools", "Thinking",
			"Thinking...", "... 1 earlier steps hidden", "Card content is large; showing recent activity:", "status: completed | exit: 0", "Run tests"},
		{core.LangChinese, "处理中...", "已完成", "出错", "思考", "工具", "思考",
			"思考中...", "... 已隐藏前 1 步", "卡片内容过长，仅显示最近的活动：", "状态：已完成 | 退出码：0", "运行测试"},
		{core.LangTraditionalChinese, "處理中...", "已完成", "發生錯誤", "思考", "工具", "思考",
			"思考中...", "... 已隱藏前 1 步", "卡片內容過長，僅顯示最近的活動：", "狀態：已完成 | 結束代碼：0", "執行測試"},
		{core.LangJapanese, "処理中...", "完了", "エラー", "推論", "ツール", "思考",
			"思考中...", "... 以前の 1 ステップを非表示", "カードの内容が長いため、最近のアクティビティのみ表示します：", "状態：完了 | 終了コード：0", "テストを実行"},
		{core.LangSpanish, "Procesando...", "Completado", "Error", "Razonamiento", "Herramientas", "Pensamiento",
			"Pensando...", "... pasos anteriores ocultos: 1", "El contenido de la tarjeta es extenso. Se muestra la actividad reciente:", "estado: completado | código de salida: 0", "Ejecutar pruebas"},
	}
	p := &Platform{}
	exit := 0
	steps := make([]core.ToolStep, 11)
	for i := range steps {
		steps[i].Kind = core.ToolStepKindThinking
	}
	steps = append(steps, core.ToolStep{Name: "Bash", Summary: "go test ./...", Status: "completed", ExitCode: &exit})

	for _, tt := range tests {
		t.Run(string(tt.lang), func(t *testing.T) {
			card := p.BuildRichCardWithLang(core.CardStatusWorking, "", steps, "Answer", true, "", tt.lang)
			got := richCardHeader(t, card)
			if tt.working == "" {
				verb, hasSuffix := strings.CutSuffix(got, "...")
				if !hasSuffix || !slices.Contains(thinkingVerbs, verb) {
					t.Fatalf("working header = %q, want an existing English progress verb", got)
				}
			} else if got != tt.working {
				t.Fatalf("working header = %q, want %q", got, tt.working)
			}

			panels := collectCardPanels(t, card)
			if len(panels) != 2 || cardPanelTitle(panels[0]) != tt.reasoning+" (11)" || cardPanelTitle(panels[1]) != tt.tools+" (1)" {
				t.Fatalf("unexpected panels: %#v", panels)
			}
			for _, want := range []string{tt.hidden, tt.thinking} {
				if !panelContains(t, panels[0], want) {
					t.Errorf("reasoning panel missing %q", want)
				}
			}
			for _, want := range []string{tt.runTests, tt.toolStatus, "go test ./..."} {
				if !panelContains(t, panels[1], want) {
					t.Errorf("tools panel missing %q", want)
				}
			}

			empty := p.BuildRichCardWithLang(core.CardStatusThinking, "", nil, "", true, "", tt.lang)
			panels = collectCardPanels(t, empty)
			if len(panels) != 1 || cardPanelTitle(panels[0]) != tt.reasoning || !panelContains(t, panels[0], tt.placeholder) {
				t.Errorf("missing localized reasoning placeholder: %s", empty)
			}
			for status, want := range map[core.CardStatus]string{core.CardStatusDone: tt.done, core.CardStatusError: tt.failure} {
				card := p.BuildRichCardWithLang(status, "", steps, "Answer", false, "", tt.lang)
				if got := richCardHeader(t, card); got != want {
					t.Errorf("%s header = %q, want %q", status, got, want)
				}
			}

			// An unshrinkable footer forces the body-only size fallback after the
			// renderer retries with compacted panels.
			oversize := "footer" + strings.Repeat("x", maxRichCardJSONBytes)
			fallback := p.BuildRichCardWithLang(core.CardStatusWorking, "", steps, "", true, oversize, tt.lang)
			content := strings.Join(collectCardMarkdownContents(t, fallback), "\n")
			if !strings.HasPrefix(content, tt.activity+"\n") || !strings.Contains(content, tt.toolStatus) {
				t.Errorf("missing localized fallback text: %q", content)
			}
		})
	}
}

func TestLocalizedRichCardPreservesRawCardJSON(t *testing.T) {
	p := &Platform{streamingConfig: map[string]any{"print_step": map[string]any{"default": 2}}}
	got := p.BuildRichCardWithLang(core.CardStatusDone, "", nil, "\n"+testVChartCardJSON+"\n", false, "Footer", core.LangChinese)
	if got != strings.TrimSpace(testVChartCardJSON) {
		t.Fatal("localized builder changed raw Card 2.0 JSON")
	}

	partial := `{"schema":"2.0","body":{"elements":[`
	got = p.BuildRichCardWithLang(core.CardStatusWorking, "", nil, partial, true, "", core.LangChinese)
	if header := richCardHeader(t, got); header != "处理中..." {
		t.Fatalf("working header = %q", header)
	}
	var card struct {
		Config struct {
			StreamingMode   bool `json:"streaming_mode"`
			StreamingConfig struct {
				PrintStep struct {
					Default int
				} `json:"print_step"`
			} `json:"streaming_config"`
		}
		Body struct {
			Elements []struct {
				ElementID string `json:"element_id"`
				Content   string
			}
		}
	}
	if err := json.Unmarshal([]byte(got), &card); err != nil {
		t.Fatal(err)
	}
	if !card.Config.StreamingMode || card.Config.StreamingConfig.PrintStep.Default != 2 {
		t.Fatal("localized builder lost streaming configuration")
	}
	for _, element := range card.Body.Elements {
		if element.ElementID == richCardMainTextElementID {
			if element.Content != "" {
				t.Fatalf("incomplete JSON exposed in main text: %q", element.Content)
			}
			return
		}
	}
	t.Fatal("missing main text element")
}

func TestRichCardEnglishLegacyBuilder(t *testing.T) {
	p := &Platform{}
	steps := []core.ToolStep{
		{Kind: core.ToolStepKindThinking, Summary: "Checking the file"},
		{Name: "Read", Summary: "/tmp/example.txt"},
	}
	for _, status := range []core.CardStatus{core.CardStatusDone, core.CardStatusError} {
		want := p.BuildRichCard(status, "", steps, "Answer", false, "Footer")
		panels := collectCardPanels(t, want)
		if !panelContains(t, panels[0], `"Checking the file"`) {
			t.Fatalf("unexpected English thinking row: %v", panels[0])
		}
		if got := p.BuildRichCardWithLang(status, "", steps, "Answer", false, "Footer", core.LangEnglish); got != want {
			t.Fatalf("%s output differs from the legacy builder", status)
		}
	}
}

func TestRichCardToolDetailLocalization(t *testing.T) {
	i18n := core.NewI18n(core.LangSpanish)
	command, err := json.Marshal(map[string]string{"cmd": strings.Repeat("line\n", maxToolDetailLines) + "last"})
	if err != nil {
		t.Fatal(err)
	}
	details := []struct{ input, want string }{
		{string(command), "(líneas adicionales: 1)"},
		{strings.Repeat("x", maxToolDetailRunes+1), "(truncado)"},
	}
	for _, detail := range details {
		display := buildToolDisplayWithI18n("Bash", detail.input, i18n)
		if display.Title != "Ejecutar comando" || !strings.HasSuffix(display.Detail, "\n"+detail.want) {
			t.Errorf("unexpected localized display: %#v", display)
		}
	}
}

func richCardHeader(t *testing.T, data string) string {
	t.Helper()
	var card struct {
		Header struct {
			Title struct{ Content string }
		}
	}
	if err := json.Unmarshal([]byte(data), &card); err != nil {
		t.Fatalf("decode card: %v", err)
	}
	return card.Header.Title.Content
}
