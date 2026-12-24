package core

// MentionInfo is a platform @-mention resolved to structured identity fields.
// ID is the platform-scoped mention id (for Feishu: open_id); UnionID is the
// cross-app stable id when the platform supplies one (Feishu: union_id).
type MentionInfo struct {
	ID      string `json:"id,omitempty"`
	UnionID string `json:"union_id,omitempty"`
	Name    string `json:"name,omitempty"`
}

// SenderMeta is the structured sender context for one prompt. It travels
// out-of-band next to the prompt text (never parsed from text) so that
// consumers can authorize and scope by trusted sender identity.
type SenderMeta struct {
	Platform   string        `json:"platform"`
	SenderID   string        `json:"sender_id,omitempty"`
	UnionID    string        `json:"union_id,omitempty"`
	SenderName string        `json:"sender_name,omitempty"`
	ChatID     string        `json:"chat_id,omitempty"`
	ThreadID   string        `json:"thread_id,omitempty"`
	RootID     string        `json:"root_id,omitempty"`
	Mentions   []MentionInfo `json:"mentions,omitempty"`
	MessageID  string        `json:"message_id,omitempty"`
}

// AttachmentMeta is one inbound attachment saved to a trusted local path.
// Kind is "file" or "image"; MessageID binds the attachment to the platform
// message it arrived with.
type AttachmentMeta struct {
	ID        string `json:"id,omitempty"`
	Path      string `json:"path"`
	Filename  string `json:"filename,omitempty"`
	MimeType  string `json:"mime_type,omitempty"`
	Size      int64  `json:"size"`
	MessageID string `json:"message_id,omitempty"`
	Kind      string `json:"kind,omitempty"`
}

// PromptMeta is the structured metadata delivered alongside one agent prompt.
type PromptMeta struct {
	Sender      SenderMeta
	Attachments []AttachmentMeta
}

// HasSender reports whether the metadata carries the minimum sender identity
// required by the generic bridge contract (platform plus sender_id or
// union_id).
func (m PromptMeta) HasSender() bool {
	return m.Sender.Platform != "" && (m.Sender.SenderID != "" || m.Sender.UnionID != "")
}

// PromptMetaSender is an optional AgentSession capability: deliver the prompt
// together with structured sender/attachment metadata out-of-band (for ACP:
// params._meta.cc_connect). Agents that do not implement it keep receiving
// the prompt through Send unchanged.
type PromptMetaSender interface {
	SendWithMeta(prompt string, messageID string, images []ImageAttachment, files []FileAttachment, meta PromptMeta) error
}

// SenderMeta builds the structured sender context for this message. ChatID
// falls back to ChannelID / ChannelKey / the channel segment of SessionKey so
// platforms that only populate SessionKey still emit a chat id.
func (m *Message) SenderMeta() SenderMeta {
	if m == nil {
		return SenderMeta{}
	}
	chatID := m.ChatID
	if chatID == "" {
		chatID = m.ChannelID
	}
	if chatID == "" {
		chatID = m.ChannelKey
	}
	if chatID == "" {
		chatID = extractChannelID(m.SessionKey)
	}
	mentions := make([]MentionInfo, 0, len(m.Mentions))
	mentions = append(mentions, m.Mentions...)
	return SenderMeta{
		Platform:   m.Platform,
		SenderID:   m.UserID,
		UnionID:    m.UnionID,
		SenderName: m.UserName,
		ChatID:     chatID,
		ThreadID:   m.ThreadID,
		RootID:     m.RootID,
		Mentions:   mentions,
		MessageID:  m.MessageID,
	}
}

// HookAttachment is the metadata-only view of an inbound attachment placed on
// message.received hooks (never carries file bytes).
type HookAttachment struct {
	Filename  string `json:"filename,omitempty"`
	MimeType  string `json:"mime_type,omitempty"`
	Size      int    `json:"size"`
	Kind      string `json:"kind,omitempty"`
	MessageID string `json:"message_id,omitempty"`
}

// MessageAttachments returns metadata-only attachment hooks for a message.
func (m *Message) MessageAttachments() []HookAttachment {
	if m == nil {
		return nil
	}
	out := make([]HookAttachment, 0, len(m.Files)+len(m.Images))
	for _, f := range m.Files {
		out = append(out, HookAttachment{
			Filename: f.FileName, MimeType: f.MimeType, Size: len(f.Data), Kind: "file", MessageID: m.MessageID,
		})
	}
	for _, img := range m.Images {
		out = append(out, HookAttachment{
			Filename: img.FileName, MimeType: img.MimeType, Size: len(img.Data), Kind: "image", MessageID: m.MessageID,
		})
	}
	return out
}
