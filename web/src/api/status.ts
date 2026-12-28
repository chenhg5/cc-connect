import api from './client';

export interface SystemStatus {
  version: string;
  uptime_seconds: number;
  connected_platforms: string[];
  projects_count: number;
  /** Chat apps that report a problem. */
  degraded_platforms?: { name: string; reason: string; since: string }[] | null;
  bridge_adapters: { platform: string; project: string; capabilities: string[] }[];
}

export const getStatus = (signal?: AbortSignal) => api.get<SystemStatus>('/status', undefined, signal);
export const restartSystem = (body?: { session_key?: string; platform?: string }) => api.post('/restart', body);
export const reloadConfig = () => api.post<{ message: string; projects_added: string[]; projects_removed: string[]; projects_updated: string[] }>('/reload');

export interface LiveUsage {
  active_users: number;
  running_users: number;
  queued_users: number;
  running_requests: number;
  queued_requests: number;
}

export const getLiveUsage = () => api.get<LiveUsage>('/usage/live');
