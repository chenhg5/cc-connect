import type { Session } from '../api/sessions';

export function sessionTitle(
  session: Pick<Session, 'id' | 'name' | 'user_name' | 'chat_name' | 'chat_type' | 'chat_scope'>,
  fallbackLabel?: string,
): string;
