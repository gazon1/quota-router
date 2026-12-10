export interface ConfigResponse {
  desired_revision: number;
  active_revision: number;
  restart_required: boolean;
  fingerprint: string;
  provenance: Record<string, string>;
  config: any;
}

export interface Provider {
  id: string;
  enabled: boolean;
}

export interface Model {
  id: string;
  enabled: boolean;
}

export interface AuditResponse {
  revisions: number[];
}

declare global {
  interface Window {
    __ADMIN_TOKEN__?: string;
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const token = window.__ADMIN_TOKEN__;
  const response = await fetch(path, {
    ...init,
    headers: {
      "Content-Type": "application/json",
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
      ...(init?.headers ?? {}),
    },
  });
  if (!response.ok) {
    throw new Error(`Request failed: ${response.status}`);
  }
  return response.json() as Promise<T>;
}

export interface ApplyResponse {
  desired_revision: number;
  active_revision: number;
  restart_required: boolean;
  fingerprint: string;
  provenance: Record<string, string>;
  config: any;
}

export const api = {
  config: () => request<ConfigResponse>("/v1/admin/config"),
  schema: () => request<any>("/v1/admin/config/schema"),
  providers: () => request<Record<string, Provider>>("/v1/admin/providers"),
  models: () => request<Record<string, Model>>("/v1/admin/models"),
  audit: () => request<AuditResponse>("/v1/admin/audit"),
  setProvider: (id: string, enabled: boolean, expectedRevision: number) =>
    request<ApplyResponse>(`/v1/admin/providers/${id}`, {
      method: "PATCH",
      body: JSON.stringify({ enabled, expected_revision: expectedRevision }),
    }),
  setModel: (id: string, enabled: boolean, expectedRevision: number) =>
    request<ApplyResponse>(`/v1/admin/models/${id}`, {
      method: "PATCH",
      body: JSON.stringify({ enabled, expected_revision: expectedRevision }),
    }),
};
