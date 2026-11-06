import type { Session } from '@/api/sessions';

// sessionTitle picks the most useful label for a session.
// - group-wide session: the group name
// - per-user session inside a group: group name · user name
// - direct chat: the other person's name
// Sessions without a detected chat type keep the old name → user_name → id
// fallback.
export function sessionTitle(
  session: Pick<Session, 'id' | 'name' | 'user_name' | 'chat_name' | 'chat_type' | 'chat_scope'>,
): string {
  const fallback = session.id ? session.id.slice(0, 8) : '';
  if (session.chat_type === 'group') {
    const group = session.chat_name || session.name || session.user_name || fallback;
    if (session.chat_scope === 'user' && session.user_name && group !== session.user_name) {
      return `${group} · ${session.user_name}`;
    }
    return group;
  }
  if (session.chat_type === 'direct') {
    return session.user_name || session.name || session.chat_name || fallback;
  }
  return session.name || session.user_name || session.chat_name || fallback;
}
