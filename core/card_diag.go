package core

import (
	"log/slog"
	"strings"
)

// cardBodyDiag snapshots everything that decided the unified card body and
// pinned preamble for one turn. It is logged once per turn ("card body"), and
// anomalies additionally log a "card body: ..." warning with a short snippet,
// so the target machine can be diagnosed from logs alone without pulling the
// agent transcript.
type cardBodyDiag struct {
	Session  string
	Mode     string
	Scene    string
	ReplyLen int
	Footer   bool

	Summary        bool
	SummaryToken   bool
	SummaryRead    bool
	KBToken        bool
	KBAccepted     bool
	RootCauseToken bool

	PreStart        int
	PreEnd          int
	PreOrdered      bool
	PreGluedBefore  bool
	PreGluedAfter   bool
	PreQuoted       bool
	PreFenced       bool
	PreFinalLen     int
	PreLiveLen      int
	PreLiveComplete bool
	PreDecision     string // final | live_kept | cleared | none
	PreTruncated    bool
	PreEmptyBlock   bool
	PreSections     int
	PreRawBlock     bool
	PreHint         bool
	PreSnippet      string

	SplitFound        bool
	SplitSource       splitSource
	SplitLabel        string
	SplitBoundary     string
	ProcessLen        int
	AnswerLen         int
	AnswerEmpty       bool
	ConclusionPresent bool
	ConclusionSnippet string

	TokensStripped int
	BoldReason     string
	Emphasized     int
	BodyLen        int
	BodyEmpty      bool

	ProcessRows    int
	ProcessSteps   int
	ProcessDropped int
	NarrativeKept  bool
}

// log emits the per-turn summary at Info plus one warning per anomaly.
// Default log level is info, so the summary and warnings are visible without
// changing configuration; grep "card body" on the target machine.
func (d cardBodyDiag) log() {
	slog.Info("card body",
		"session", d.Session,
		"mode", d.Mode,
		"scene", d.Scene,
		"reply_len", d.ReplyLen,
		"footer", d.Footer,
		"summary", d.Summary,
		"summary_token", d.SummaryToken,
		"summary_read", d.SummaryRead,
		"kb_token", d.KBToken,
		"kb_accepted", d.KBAccepted,
		"root_cause_token", d.RootCauseToken,
		"preamble_start", d.PreStart,
		"preamble_end", d.PreEnd,
		"preamble_ordered", d.PreOrdered,
		"preamble_glued_before", d.PreGluedBefore,
		"preamble_glued_after", d.PreGluedAfter,
		"preamble_quoted", d.PreQuoted,
		"preamble_fenced", d.PreFenced,
		"preamble_final_len", d.PreFinalLen,
		"preamble_live_len", d.PreLiveLen,
		"preamble_live_complete", d.PreLiveComplete,
		"preamble_decision", d.PreDecision,
		"preamble_truncated", d.PreTruncated,
		"preamble_empty_block", d.PreEmptyBlock,
		"preamble_sections", d.PreSections,
		"preamble_raw_block", d.PreRawBlock,
		"split_found", d.SplitFound,
		"split_source", string(d.SplitSource),
		"split_label", d.SplitLabel,
		"split_boundary", d.SplitBoundary,
		"process_len", d.ProcessLen,
		"answer_len", d.AnswerLen,
		"answer_empty", d.AnswerEmpty,
		"conclusion_label_present", d.ConclusionPresent,
		"tokens_stripped", d.TokensStripped,
		"bold_first", d.BoldReason,
		"labels_emphasized", d.Emphasized,
		"body_len", d.BodyLen,
		"body_empty", d.BodyEmpty,
		"process_rows", d.ProcessRows,
		"process_steps", d.ProcessSteps,
		"process_dropped", d.ProcessDropped,
		"narrative_kept", d.NarrativeKept,
	)
	d.warnAnomalies()
}

func (d cardBodyDiag) warnAnomalies() {
	warn := func(msg string, extra ...any) {
		args := []any{"session", d.Session, "mode", d.Mode, "scene", d.Scene}
		args = append(args, extra...)
		slog.Warn(msg, args...)
	}

	if d.SummaryToken && !d.Summary {
		warn("card body: summary token unreadable", "reply_len", d.ReplyLen)
	}
	if d.KBToken && !d.KBAccepted {
		warn("card body: knowledge token rejected", "reply_len", d.ReplyLen)
	}

	if d.PreHint {
		switch {
		case d.PreStart == 0 && d.PreEnd == 0:
			warn("card body: preamble text without markers", "snippet", d.PreSnippet)
		case d.PreStart > 0 && d.PreEnd == 0:
			warn("card body: preamble start marker without end", "start", d.PreStart, "snippet", d.PreSnippet)
		case d.PreEnd > 0 && d.PreStart == 0:
			warn("card body: preamble end marker without start", "end", d.PreEnd, "snippet", d.PreSnippet)
		case !d.PreOrdered:
			warn("card body: preamble markers out of order", "start", d.PreStart, "end", d.PreEnd, "snippet", d.PreSnippet)
		}
	}
	if d.PreEmptyBlock {
		warn("card body: preamble block empty", "start", d.PreStart, "end", d.PreEnd)
	}
	if d.PreTruncated {
		warn("card body: preamble truncated", "final_len", d.PreFinalLen)
	}
	if d.PreDecision == "cleared" && d.PreLiveLen > 0 {
		warn("card body: live preamble dropped at finalize",
			"live_len", d.PreLiveLen, "live_complete", d.PreLiveComplete)
	}
	if d.PreFenced || d.PreQuoted {
		warn("card body: preamble markers decorated",
			"fenced", d.PreFenced, "quoted", d.PreQuoted)
	}

	if !d.SplitFound && d.ConclusionPresent {
		warn("card body: conclusion label present but split failed",
			"source", string(d.SplitSource), "snippet", d.ConclusionSnippet,
			"process_len", d.ProcessLen, "answer_len", d.AnswerLen)
	}
	if d.SplitFound && d.AnswerLen > 0 && d.AnswerLen < 5 {
		warn("card body: split answer nearly empty",
			"source", string(d.SplitSource), "label", d.SplitLabel, "answer_len", d.AnswerLen)
	}
	if d.AnswerEmpty && !d.Summary {
		warn("card body: split answer empty", "source", string(d.SplitSource), "label", d.SplitLabel)
	}
	if d.BodyEmpty {
		warn("card body: body empty (falls back to last step)",
			"bold_first", d.BoldReason, "tokens_stripped", d.TokensStripped)
	}
}

// diagSnippet returns the first non-empty line containing any keyword, trimmed
// and cut to limit runes. Used to log which label form was present without
// dumping the whole reply. Empty when no keyword matches.
func diagSnippet(s string, keywords []string, limit int) string {
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		for _, k := range keywords {
			if strings.Contains(t, k) {
				return diagCut(t, limit)
			}
		}
	}
	return ""
}

// diagCut truncates s to limit runes, marking the cut with an ellipsis.
func diagCut(s string, limit int) string {
	if limit <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "…"
}

// conclusionLabelPresent reports whether the text contains a conclusion label
// in any recognised or near-miss form, so a failed split logs a hint.
func conclusionLabelPresent(md string) bool {
	return strings.Contains(md, "结论：") ||
		strings.Contains(md, "结论:") ||
		strings.Contains(md, "**结论") ||
		strings.Contains(md, "# 结论")
}

// preambleHintPresent reports whether the text looks like it carries a 初判
// block even though the markers may be missing or malformed.
func preambleHintPresent(md string) bool {
	return strings.Contains(md, "初步结论") || strings.Contains(md, "排查初判")
}
