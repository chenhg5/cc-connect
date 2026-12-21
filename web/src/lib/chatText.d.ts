export function chatTitle(session: {
  id: string;
  name?: string;
  user_name?: string;
  user_id?: string;
  chat_name?: string;
  chat_id?: string;
}): string;
export function messagePreview(text: string, length?: number): string;
