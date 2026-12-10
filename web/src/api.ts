export interface ConfigResponse {
  desired_revision: number;
  active_revision: number;
  restart_required: boolean;
  fingerprint: string;
  active_fingerprint: string;
  provenance: Record<string, string>;
  config: ConfigView;
}

export interface ConfigView {
  server: {
    addr: string;
    shutdown_timeout: string;
    read_header_timeout: string;
    read_timeout: string;
    write_timeout: string;
    idle_timeout: string;
  };
  litellm: {
    base_url: string;
    dashboard_url?: string;
    api_key_configured: boolean;
    model_aliases: Record<string, ModelView>;
  };
  providers: Record<string, ProviderView>;
  polling: { interval: string; request_timeout: string };
  routing: {
    mode: string;
    low_quota_threshold: number;
    reserve_fraction: number;
    providers: Record<string, { priority: number; models: Record<string, number> }>;
    unknown_quota_opt_in: string[];
  };
  performance: {
    enabled: boolean;
    metric: string;
    window: string;
    min_samples: number;
    max_age: string;
    min_improvement_ms: number;
    min_improvement_ratio: number;
    sustained_window: string;
    cooldown: string;
  };
  shadow: { min_observation_duration: string; min_correlated_observations: number };
  sqlite: {
    path: string;
    busy_timeout: string;
    retention: {
      quota_snapshots: string;
      provider_health: string;
      usage_records: string;
      routing_decisions: string;
    };
  };
  observability: { level: string; metrics_addr: string };
  admin: { config_path: string; token_configured: boolean; durable_revisions: boolean };
}

export interface ModelView {
  model: string;
  deployment?: string;
  enabled: boolean;
  provider: string;
  context_limit: number;
  capabilities: { streaming: string; tool_calling: string; structured_output: string };
  tasks: string[];
  unavailable?: {
    timezone: string;
    windows: { days: string[]; start: string; end: string }[];
  };
}

export interface ProviderView {
  base_url?: string;
  enabled: boolean;
  api_key_configured: boolean;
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

export interface ValidationResponse {
  valid: boolean;
  errors?: string[];
}

export interface RuntimeConfig {
  token_required: boolean;
}

/**
 * The management API returns a stable JSON error envelope. Keeping the code and
 * message lets the UI show an actionable revision conflict instead of a bare
 * HTTP status.
 */
export interface ApiErrorBody {
  error?: { code?: string; message?: string };
}

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
  ) {
    super(message);
  }
}

/**
 * The operator token is entered at runtime, kept only in memory for this page
 * session, and never part of a build artifact or a runtime-config response.
 */
const tokenKey = "quota-router-admin-token";

export function getOperatorToken(): string {
  return sessionStorage.getItem(tokenKey) ?? "";
}

export function setOperatorToken(token: string): void {
  if (token.trim() === "") {
    sessionStorage.removeItem(tokenKey);
    return;
  }
  sessionStorage.setItem(tokenKey, token);
}

export function clearOperatorToken(): void {
  sessionStorage.removeItem(tokenKey);
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const token = getOperatorToken();
  const response = await fetch(path, {
    ...init,
    headers: {
      "Content-Type": "application/json",
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
      ...(init?.headers ?? {}),
    },
  });
  if (!response.ok) {
    let code = "http_error";
    let message = `Request failed: ${response.status}`;
    try {
      const body = (await response.json()) as ApiErrorBody;
      code = body.error?.code ?? code;
      message = body.error?.message ?? message;
    } catch {
      // The response body was not the documented JSON envelope.
    }
    throw new ApiError(response.status, code, message);
  }
  return response.json() as Promise<T>;
}

export const api = {
  runtimeConfig: () => request<RuntimeConfig>("/admin/runtime-config"),
  config: () => request<ConfigResponse>("/v1/admin/config"),
  schema: () => request<{ settings: string[] }>("/v1/admin/config/schema"),
  validate: (patch: OperatorPatch) =>
    request<ValidationResponse>("/v1/admin/config/validate", {
      method: "POST",
      body: JSON.stringify(patch),
    }),
  preview: (patch: OperatorPatch) =>
    request<{ valid: boolean; config: ConfigView; errors?: string[] }>("/v1/admin/config/preview", {
      method: "POST",
      body: JSON.stringify(patch),
    }),
  providers: () => request<Record<string, Provider>>("/v1/admin/providers"),
  models: () => request<Record<string, Model>>("/v1/admin/models"),
  audit: () => request<AuditResponse>("/v1/admin/audit"),
  litellm: () =>
    request<{ configured: boolean; dashboard_url?: string }>("/v1/admin/integrations/litellm"),
  rollback: (revision: number, expectedRevision: number) =>
    request<ConfigResponse>("/v1/admin/config/rollback", {
      method: "POST",
      body: JSON.stringify({ revision, expected_revision: expectedRevision }),
    }),
  setProvider: (id: string, enabled: boolean, expectedRevision: number) =>
    request<ConfigResponse>(`/v1/admin/providers/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify({ enabled, expected_revision: expectedRevision }),
    }),
  setModel: (id: string, enabled: boolean, expectedRevision: number) =>
    request<ConfigResponse>(`/v1/admin/models/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify({ enabled, expected_revision: expectedRevision }),
    }),
};

export interface OperatorPatch {
  mode?: string;
  low_quota_threshold?: number;
  reserve_fraction?: number;
  models?: Record<string, boolean>;
  providers?: Record<string, boolean>;
  expected_revision?: number;
}
