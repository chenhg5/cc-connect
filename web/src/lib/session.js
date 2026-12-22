// Session names such as "default" or "session" are engine-internal
// placeholders, not labels users should see.
const PLACEHOLDER_NAMES = new Set(['default', 'session']);

// Opaque platform identifiers (Feishu open/chat IDs, DingTalk conversation
// IDs, long opaque tokens) are stored as names when a name lookup fails; never
// prefer them over a real label.
const OPAQUE_ID_RE = /^(ou_|oc_|on_|open_id|union_id|ding[a-z0-9]|cid[a-z0-9])|^[a-z0-9+/=_-]{24,}$/i;

function meaningful(value) {
  const text = (value || '').trim();
  if (!text || PLACEHOLDER_NAMES.has(text.toLowerCase())) return '';
  if (OPAQUE_ID_RE.test(text)) return '';
  return text;
}

// rawLabel keeps opaque IDs as a last-resort label while still dropping
// placeholder names such as "default".
function rawLabel(value) {
  const text = (value || '').trim();
  if (!text || PLACEHOLDER_NAMES.has(text.toLowerCase())) return '';
  return text;
}

/** @param {import('../api/sessions').Session} session */
export function sessionTitle(session, fallbackLabel) {
  const fallback = fallbackLabel || (session.id ? session.id.slice(0, 8) : '');
  const explicitName = meaningful(session.name);
  if (explicitName) return explicitName;

  const chatType = session.chat_type === 'single' ? 'direct' : session.chat_type;
  const user = meaningful(session.user_name) || rawLabel(session.user_name);
  if (chatType === 'group') {
    const group =
      meaningful(session.chat_name) ||
      meaningful(session.user_name) ||
      rawLabel(session.chat_name) ||
      rawLabel(session.user_name) ||
      fallback;
    if (session.chat_scope === 'user' && user && group !== user) {
      return `${group} · ${user}`;
    }
    return group;
  }
  if (chatType === 'direct') {
    return (
      user ||
      meaningful(session.chat_name) ||
      rawLabel(session.chat_name) ||
      fallback
    );
  }
  const chat = meaningful(session.chat_name) || rawLabel(session.chat_name);
  if (chat && user && chat !== user) return `${chat} · ${user}`;
  return chat || user || rawLabel(session.name) || fallback;
}
