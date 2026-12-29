import type { ConfigUpdate, ConfigView, LoginStarted, LogoutResponse, Status, TestResult } from './types';

const TOKEN_KEY = 'google-oauth-proxy-api-key';

export class ApiError extends Error {
  status: number;
  code?: string;

  constructor(message: string, status: number, code?: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
  }
}

export class ApiAuthError extends ApiError {
  constructor(message = 'API 访问密钥无效或缺失') {
    super(message, 401, 'invalid_api_key');
    this.name = 'ApiAuthError';
  }
}

export function getApiKey(): string {
  return localStorage.getItem(TOKEN_KEY) || '';
}

export function setApiKey(key: string) {
  const trimmed = key.trim();
  if (trimmed) {
    localStorage.setItem(TOKEN_KEY, trimmed);
  } else {
    localStorage.removeItem(TOKEN_KEY);
  }
}

export function authHeaders(extra?: Record<string, string>): Record<string, string> {
  const headers: Record<string, string> = { ...(extra || {}) };
  const key = getApiKey();
  if (key) {
    headers.Authorization = `Bearer ${key}`;
  }
  return headers;
}

async function parseBody(res: Response): Promise<any> {
  const text = await res.text();
  if (!text) return null;
  try {
    return JSON.parse(text);
  } catch {
    return null;
  }
}

async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = authHeaders({
    'Content-Type': 'application/json',
    ...((init.headers as Record<string, string>) || {}),
  });
  const res = await fetch(path, { ...init, headers });
  const data = await parseBody(res);
  if (res.status === 401 && data?.error?.code === 'invalid_api_key') {
    throw new ApiAuthError(data?.error?.message);
  }
  if (!res.ok) {
    const message = data?.error?.message || `请求失败 (HTTP ${res.status})`;
    throw new ApiError(message, res.status, data?.error?.code);
  }
  return data as T;
}

export const api = {
  status: () => request<Status>('/api/status'),
  getConfig: () => request<ConfigView>('/api/config'),
  updateConfig: (update: ConfigUpdate) =>
    request<ConfigView>('/api/config', { method: 'PUT', body: JSON.stringify(update) }),
  loginStart: () => request<LoginStarted>('/api/login/start', { method: 'POST' }),
  loginCallback: (callbackUrl: string) =>
    request<Status>('/api/login/callback', { method: 'POST', body: JSON.stringify({ callback_url: callbackUrl }) }),
  loginCancel: () => request<Status>('/api/login/cancel', { method: 'POST' }),
  refresh: () => request<Status>('/api/refresh', { method: 'POST' }),
  testInference: (model?: string) =>
    request<TestResult>('/api/test', { method: 'POST', body: JSON.stringify({ model: model || '' }) }),
  logout: () => request<LogoutResponse>('/api/logout', { method: 'POST' }),
};
