import type { Session } from '@/api/sessions';

// Session names such as "default" or "session" are engine-internal
// placeholders, not labels users should see.
const PLACEHOLDER_NAMES = new Set(['default', 'session']);

// Opaque platform identifiers (Feishu open/chat IDs, DingTalk conversation
// IDs, long opaque tokens) are stored as names when a name lookup fails; never
// prefer them over a real label.
const OPAQUE_ID_RE = /^(ou_|oc_|on_|open_id|union_id|ding[a-z0-9]|cid[a-z0-9])|^[a-z0-9+/=_-]{24,}$/i;

function meaningful(value?: string): string {
  const text = (value || '').trim();
  if (!text || PLACEHOLDER_NAMES.has(text.toLowerCase())) return '';
  if (OPAQUE_ID_RE.test(text)) return '';
  return text;
}

// rawLabel keeps opaque IDs as a last-resort label while still dropping
// placeholder names such as "default".
function rawLabel(value?: string): string {
  const text = (value || '').trim();
  if (!text || PLACEHOLDER_NAMES.has(text.toLowerCase())) return '';
  return text;
}

// sessionTitle picks the most useful label for a session.
// - explicit session name (when present and meaningful): the name itself
// - group-wide session: the group name
// - per-user session inside a group: group name · user name
// - direct chat: the other person's name
// Chat/user identity is only a fallback when no explicit name is set;
// opaque IDs are used only when nothing better exists and placeholder names
// such as "default" are always dropped.
export function sessionTitle(
  session: Pick<Session, 'id' | 'name' | 'user_name' | 'chat_name' | 'chat_type' | 'chat_scope'>,
  fallbackLabel?: string,
): string {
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
      rawLabel(session.name) ||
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
      rawLabel(session.name) ||
      fallback
    );
  }
  return (
    meaningful(session.chat_name) ||
    meaningful(session.user_name) ||
    rawLabel(session.chat_name) ||
    rawLabel(session.user_name) ||
    rawLabel(session.name) ||
    fallback
  );
}
