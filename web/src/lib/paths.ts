/** Addresses that contain names from the config, which may hold any character. */
export const projectPath = (project: string) => `/projects/${encodeURIComponent(project)}`;
export const chatPath = (project: string, session?: string) =>
  `/chats/${encodeURIComponent(project)}${session ? `/${encodeURIComponent(session)}` : ''}`;
