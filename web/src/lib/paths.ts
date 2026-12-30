/** Addresses that contain names from the config, which may hold any character. */
export const projectPath = (project: string) => `/projects/${encodeURIComponent(project)}`;
export const chatPath = (project: string, session?: string) =>
  `/chats/${encodeURIComponent(project)}${session ? `/${encodeURIComponent(session)}` : ''}`;

/** The row of a job on the schedule page, and the address that scrolls to it. */
export const jobAnchor = (id: string) => `job-${id}`;
export const jobPath = (id: string) => `/schedule#${encodeURIComponent(jobAnchor(id))}`;
