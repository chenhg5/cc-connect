import { serverChanged } from '@/lib/refresh';

const API_BASE = '/api/v1';

type UnauthorizedHandler = () => void;

/** A request that several readers wait for. */
interface SharedRead {
  answer: Promise<any>;
  readers: number;
  cancel: () => void;
}

class ApiClient {
  private token: string = '';
  private onUnauthorized?: UnauthorizedHandler;
  private reads = new Map<string, SharedRead>();

  setToken(token: string) {
    this.reads.clear();
    this.token = token;
  }

  getToken(): string {
    return this.token;
  }

  setOnUnauthorized(handler: UnauthorizedHandler) {
    this.onUnauthorized = handler;
  }

  private headers(): HeadersInit {
    const h: HeadersInit = { 'Content-Type': 'application/json' };
    if (this.token) h['Authorization'] = `Bearer ${this.token}`;
    return h;
  }

  async request<T = any>(method: string, path: string, body?: any, params?: Record<string, string>, signal?: AbortSignal): Promise<T> {
    let url = `${API_BASE}${path}`;
    if (params) {
      const qs = new URLSearchParams(params).toString();
      if (qs) url += `?${qs}`;
    }
    const res = await fetch(url, {
      method,
      headers: this.headers(),
      body: body ? JSON.stringify(body) : undefined,
      signal,
    });
    if (res.status === 401 && this.onUnauthorized) {
      this.onUnauthorized();
      throw new ApiError('Unauthorized', 401);
    }
    const json = await res.json();
    if (!json.ok) {
      throw new ApiError(json.error || 'Unknown error', res.status);
    }
    if (method !== 'GET') {
      // What is still being read may be from before the change.
      this.reads.clear();
      serverChanged();
    }
    return json.data as T;
  }

  get<T = any>(path: string, params?: Record<string, string>, signal?: AbortSignal) { return this.request<T>('GET', path, undefined, params, signal); }

  /**
   * Like `get`, but readers that ask while the same path is already being read get that answer too. For what the
   * navigation and a page both show. The request is cancelled once none of its readers wants it any more.
   */
  async getShared<T = any>(path: string, signal?: AbortSignal): Promise<T> {
    signal?.throwIfAborted();
    let read = this.reads.get(path);
    if (!read) {
      const request = new AbortController();
      const started: SharedRead = { answer: this.get(path, undefined, request.signal), readers: 0, cancel: () => request.abort() };
      const forget = () => { if (this.reads.get(path) === started) this.reads.delete(path); };
      started.answer.then(forget, forget);
      this.reads.set(path, started);
      read = started;
    }
    const joined = read;
    joined.readers++;
    return new Promise<T>((resolve, reject) => {
      const leave = () => {
        reject(signal!.reason);
        if (--joined.readers > 0) return;
        if (this.reads.get(path) === joined) this.reads.delete(path);
        joined.cancel();
      };
      signal?.addEventListener('abort', leave, { once: true });
      // Each reader gets a copy, because some of them sort it in place.
      joined.answer.then((data) => resolve(structuredClone(data)), reject).finally(() => signal?.removeEventListener('abort', leave));
    });
  }

  post<T = any>(path: string, body?: any) { return this.request<T>('POST', path, body); }
  put<T = any>(path: string, body?: any) { return this.request<T>('PUT', path, body); }
  patch<T = any>(path: string, body?: any) { return this.request<T>('PATCH', path, body); }
  delete<T = any>(path: string) { return this.request<T>('DELETE', path); }

  /** Fetch raw text (non-JSON) from an API endpoint. */
  async raw(path: string, signal?: AbortSignal): Promise<string> {
    const h: HeadersInit = {};
    if (this.token) h['Authorization'] = `Bearer ${this.token}`;
    const res = await fetch(`${API_BASE}${path}`, { headers: h, signal });
    if (res.status === 401 && this.onUnauthorized) {
      this.onUnauthorized();
      throw new ApiError('Unauthorized', 401);
    }
    if (!res.ok) throw new ApiError(res.statusText, res.status);
    return res.text();
  }
}

export class ApiError extends Error {
  constructor(message: string, public status: number) {
    super(message);
    this.name = 'ApiError';
  }
}

export const api = new ApiClient();
export default api;
