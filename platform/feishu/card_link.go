package feishu

import (
	"encoding/json"
	"strings"
)

// cardLinkURL accepts send-style strings and raw-card URL objects.
type cardLinkURL string

func (u *cardLinkURL) UnmarshalJSON(raw []byte) error {
	var value string
	if json.Unmarshal(raw, &value) == nil {
		*u = cardLinkURL(value)
		return nil
	}
	var obj struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		*u = cardLinkURL(obj.URL)
	}
	return nil
}

// cardTextContent preserves lark_md markup, including labels that are already links.
func cardTextContent(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var elem struct {
		Content  string            `json:"content"`
		Elements []json.RawMessage `json:"elements"`
		Property struct {
			Content  string            `json:"content"`
			Elements []json.RawMessage `json:"elements"`
		} `json:"property"`
	}
	if json.Unmarshal(raw, &elem) != nil {
		return ""
	}
	// A div's text can itself be a markdown node. Its inline children carry
	// link destinations that a flat content string does not preserve.
	children := elem.Property.Elements
	if len(children) == 0 {
		children = elem.Elements
	}
	if len(children) > 0 {
		var parts []string
		extractCardElements(children, &parts)
		if inline := strings.Join(parts, ""); strings.TrimSpace(inline) != "" {
			return inline
		}
	}
	if elem.Property.Content != "" {
		return elem.Property.Content
	}
	return elem.Content
}

// cardMarkdownLink escapes label delimiters but keeps the destination byte-identical.
// Quoted card text is sent to the agent as plain text, not through a Markdown renderer.
func cardMarkdownLink(label, url string) string {
	label = strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`).Replace(label)
	return "[" + label + "](" + url + ")"
}
