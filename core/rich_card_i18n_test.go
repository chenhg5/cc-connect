package core

import (
	"testing"
	"time"
)

func TestRichCardElapsedLocale(t *testing.T) {
	for _, tt := range []struct {
		lang      Language
		duration  time.Duration
		streaming bool
		want      string
	}{
		{LangEnglish, time.Second, true, "⏱ Running for 1.0s..."},
		{LangEnglish, 2*time.Minute + time.Second, false, "⏱ Elapsed 2m 01s"},
		{LangEnglish, 3*time.Hour + 2*time.Minute, false, "⏱ Elapsed 3h 02m"},
		{LangChinese, 2*time.Minute + time.Second, false, "⏱ 用时 2 分 01 秒"},
		{LangTraditionalChinese, 3*time.Hour + 2*time.Minute, false, "⏱ 耗時 3 小時 02 分"},
		{LangJapanese, time.Second, false, "⏱ 経過時間 1.0秒"},
		{LangJapanese, time.Minute + 2*time.Second, true, "⏱ 実行中...（経過時間：1分02秒）"},
		{LangSpanish, 2*time.Minute + time.Second, false, "⏱ Tiempo transcurrido: 2 min 01 s"},
	} {
		if got := formatElapsed(tt.duration, tt.streaming, NewI18n(tt.lang)); got != tt.want {
			t.Errorf("formatElapsed(%s, %s, %t) = %q, want %q", tt.lang, tt.duration, tt.streaming, got, tt.want)
		}
	}
}
