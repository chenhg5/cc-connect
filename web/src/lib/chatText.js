import { sessionOwnerLabel } from '../pages/Sessions/sessionIdentity.js';

/** What to call a chat: its own name, else who it is with. */
export function chatTitle(session) {
  return session.name || sessionOwnerLabel(session) || session.id.slice(0, 8);
}

/** The start of a message on one line, without the most common Markdown marks. */
export function messagePreview(text, length = 160) {
  const plain = text.replace(/```\w*|[`*]|^\s*#+\s/gm, '').replace(/\s+/g, ' ').trim();
  return plain.length > length ? `${plain.slice(0, length).trimEnd()}…` : plain;
}
