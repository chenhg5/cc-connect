package core

import "strings"

// sessionAutoNameMaxRunes caps an identity-derived session name so a long
// group title cannot flood session pickers and cards.
const sessionAutoNameMaxRunes = 64

// sessionAutoNameSeparator joins the chat and sender parts of a group name.
const sessionAutoNameSeparator = " · "

// directChatTypes lists the ChatType values platforms use for one-to-one
// chats. In a direct chat the peer is the sender, so the name is just that
// person; chat names there are often an opaque conversation ID.
var directChatTypes = map[string]struct{}{
	"p2p":     {},
	"private": {},
	"single":  {},
	"direct":  {},
	"dm":      {},
}

// sessionAutoName derives a human-readable session name from the identity
// carried by an incoming message:
//
//   - direct chat: the sender, or the chat name when the sender is unknown;
//   - group chat:  "<chat> · <sender>", or whichever of the two is readable.
//
// Values that are empty or just echo a raw platform ID (for example an
// open_id returned when the contact lookup is not permitted) are ignored. It
// returns "" when nothing readable is available, which leaves the session
// unnamed so display layers keep falling back to the user name or session ID.
func sessionAutoName(msg *Message) string {
	if msg == nil {
		return ""
	}
	ids := []string{msg.UserID, msg.ChatID, msg.ChannelID}
	sender := readableIdentity(msg.UserName, ids)
	chat := readableIdentity(msg.ChatName, ids)

	var name string
	switch {
	case isDirectChatType(msg.ChatType):
		name = firstNonEmpty(sender, chat)
	case chat != "" && sender != "" && !strings.EqualFold(chat, sender):
		name = chat + sessionAutoNameSeparator + sender
	default:
		name = firstNonEmpty(chat, sender)
	}
	return truncateRunes(name, sessionAutoNameMaxRunes)
}

// readableIdentity returns value trimmed, or "" when it is empty or equal to
// one of the raw IDs (platforms fall back to the ID when a name lookup fails).
func readableIdentity(value string, ids []string) string {
	value = strings.Join(strings.Fields(value), " ")
	if value == "" {
		return ""
	}
	for _, id := range ids {
		if id != "" && value == id {
			return ""
		}
	}
	return value
}

func isDirectChatType(chatType string) bool {
	_, ok := directChatTypes[strings.ToLower(strings.TrimSpace(chatType))]
	return ok
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
