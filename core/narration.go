package core

import "strings"

// narrationProgress is [display] narration = "progress": the text an agent
// writes on the way to its answer -- before a tool call, a thinking block or
// a permission prompt -- goes into the turn's progress card as an update
// instead of into messages of its own, and the text is not streamed as a
// preview, since until the turn ends nobody knows which segment is the
// answer. The answer is the one message a turn sends; when the turn ends on
// a tool call with no text after it, the last narration is the answer. A
// platform without progress cards gets the narration as messages, as with
// "message".
const narrationProgress = "progress"

// narrationInProgress reports whether narration goes into the progress card.
// It applies to the default legacy card path only: card_mode = "rich" and
// display.mode = "quiet" keep their own paths (rich card, one quiet card with
// its streaming preview and separators), as if narration were "message".
func (e *Engine) narrationInProgress() bool {
	return narrationInProgressFor(e.display)
}

func narrationInProgressFor(disp DisplayCfg) bool {
	return disp.Narration == narrationProgress &&
		disp.CardMode != "rich" &&
		disp.Mode != "quiet"
}

// narrationRoute is where narrate put a finished narration segment.
type narrationRoute int

const (
	// narrationAsMessage: the card cannot take the segment; the caller sends
	// it as a message of its own.
	narrationAsMessage narrationRoute = iota
	// narrationCarded: the segment is an update in the progress card.
	narrationCarded
	// narrationHeld: the segment shows nothing anywhere.
	narrationHeld
)

// narrate routes one finished narration segment. Blank text and a bare
// NO_REPLY are held whatever the platform. Text that could still be the
// start of NO_REPLY ("NO") is held only when it would go into the card,
// which unlike the streaming preview (silentHold) cannot take text back; a
// platform without progress cards sends it as a message, as with "message".
func narrate(cp *compactProgressWriter, segment string) narrationRoute {
	segment = strings.TrimSpace(segment)
	if segment == "" || isSilentReply(segment) {
		return narrationHeld
	}
	if !cp.accepting() {
		return narrationAsMessage
	}
	if couldBeSilentPrefix(segment) {
		return narrationHeld
	}
	if cp.AppendStructured(ProgressCardEntry{Kind: ProgressEntryInfo, Text: segment}, segment) {
		return narrationCarded
	}
	return narrationAsMessage
}
