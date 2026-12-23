import api from './client';

export interface LastMessage {
  role: string;
  content: string;
  timestamp: string;
}

export interface Session {
  id: string;
  session_key: string;
  name: string;
  platform: string;
  agent_type: string;
  active: boolean;
  live: boolean;
  created_at: string;
  updated_at: string;
  history_count: number;
  last_message: LastMessage | null;
	user_id?: string;
  user_name?: string;
	chat_id?: string;
  chat_name?: string;
	chat_type?: string;
  agent_session_id?: string;
}

export interface SessionDetail extends Session {
  agent_session_id: string;
  history: { role: string; content: string; timestamp: string }[];
}

export const listSessions = (project: string, signal?: AbortSignal) =>
  api.get<{ sessions: Session[]; active_keys: Record<string, string> }>(`/projects/${project}/sessions`, undefined, signal);

/** How many projects are read at once. The browser only has a few connections, and the open page needs some too. */
const PROJECTS_AT_ONCE = 4;

/** The chats of several projects, in the order of the names. One that can't be read has an `error` instead. */
export async function listSessionsOf(projects: string[], signal?: AbortSignal) {
  const found: { project: string; sessions: Session[]; error?: unknown }[] = [];
  let next = 0;
  const work = async () => {
    while (next < projects.length && !signal?.aborted) {
      const at = next++;
      const project = projects[at];
      try {
        const { sessions } = await api.getShared<{ sessions: Session[] | null }>(`/projects/${project}/sessions`, signal);
        found[at] = { project, sessions: sessions || [] };
      } catch (error) {
        found[at] = { project, sessions: [], error };
      }
    }
  };
  await Promise.all(Array.from({ length: PROJECTS_AT_ONCE }, work));
  signal?.throwIfAborted();
  return found;
}

export const getSession = (project: string, id: string, historyLimit?: number, signal?: AbortSignal) =>
  api.get<SessionDetail>(`/projects/${project}/sessions/${id}`, historyLimit ? { history_limit: String(historyLimit) } : undefined, signal);
export const createSession = (project: string, body: { session_key: string; name?: string }) =>
  api.post(`/projects/${project}/sessions`, body);
export const deleteSession = (project: string, id: string) => api.delete(`/projects/${project}/sessions/${id}`);
export const switchSession = (project: string, body: { session_key: string; session_id: string }) =>
  api.post(`/projects/${project}/sessions/switch`, body);
export const sendMessage = (project: string, body: { session_key: string; message: string }) =>
  api.post(`/projects/${project}/send`, body);
