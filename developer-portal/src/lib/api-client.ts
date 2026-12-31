// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

const API_BASE = process.env.NEXT_PUBLIC_API_URL || "http://localhost:8080";

interface RequestOptions extends Omit<RequestInit, "body"> {
  body?: unknown;
}

class ApiError extends Error {
  constructor(
    public status: number,
    public statusText: string,
    public data?: unknown
  ) {
    super(`API Error ${status}: ${statusText}`);
    this.name = "ApiError";
  }
}

function getToken(): string | null {
  if (typeof window === "undefined") return null;
  try {
    const raw = localStorage.getItem("portal-auth");
    if (!raw) return null;
    const parsed = JSON.parse(raw);
    return parsed?.state?.token ?? null;
  } catch {
    return null;
  }
}

async function request<T>(
  path: string,
  options: RequestOptions = {}
): Promise<T> {
  const { body, headers: extraHeaders, ...rest } = options;

  const headers: Record<string, string> = {
    "Content-Type": "application/json",
    ...(extraHeaders as Record<string, string>),
  };

  const token = getToken();
  if (token) {
    headers["Authorization"] = `Bearer ${token}`;
  }

  const res = await fetch(`${API_BASE}${path}`, {
    ...rest,
    headers,
    body: body ? JSON.stringify(body) : undefined,
  });

  if (!res.ok) {
    let data: unknown;
    try {
      data = await res.json();
    } catch {
      /* empty */
    }
    throw new ApiError(res.status, res.statusText, data);
  }

  if (res.status === 204) return undefined as T;

  const json = await res.json();

  // Backend wraps responses in {"data": ...} envelope — unwrap it
  if (json && typeof json === "object" && "data" in json) {
    return json.data as T;
  }

  return json as T;
}

export const portalApi = {
  // Public
  listAPIs: async (params?: { search?: string; category?: string; page?: number; page_size?: number }) => {
    const qs = new URLSearchParams();
    if (params?.search) qs.set("search", params.search);
    if (params?.category) qs.set("category", params.category);
    if (params?.page) qs.set("page", String(params.page));
    if (params?.page_size) qs.set("page_size", String(params.page_size));
    const q = qs.toString();
    // This endpoint returns {data: [...], total: N, page: N} — non-standard envelope
    const res = await fetch(`${API_BASE}/api/portal/apis${q ? `?${q}` : ""}`, {
      headers: { "Content-Type": "application/json" },
    });
    if (!res.ok) throw new ApiError(res.status, res.statusText);
    const json = await res.json();
    return { apis: json.data || [], total: json.total || 0, page: json.page || 1 };
  },

  getAPI: (id: string) =>
    request<PortalApiDetail>(`/api/portal/apis/${id}`),

  getSpec: async (id: string) => {
    const token = getToken();
    const headers: Record<string, string> = {};
    if (token) headers["Authorization"] = `Bearer ${token}`;
    const res = await fetch(`${API_BASE}/api/portal/apis/${id}/spec`, { headers });
    if (!res.ok) throw new ApiError(res.status, res.statusText);
    const spec = await res.text();
    return { spec };
  },

  getCategories: async () => {
    const data = await request<string[]>("/api/portal/categories");
    // data is already unwrapped from envelope
    return { categories: Array.isArray(data) ? data : [] };
  },

  getStats: (id?: string) =>
    request<{ api_count: number; developer_count: number }>("/api/portal/stats"),

  // Auth
  register: async (data: RegisterRequest): Promise<AuthResponse> => {
    const raw = await request<RawTokenResponse>("/api/portal/register", { method: "POST", body: data });
    return mapTokenResponse(raw);
  },

  login: async (data: LoginRequest): Promise<AuthResponse> => {
    const raw = await request<RawTokenResponse>("/api/auth/login", { method: "POST", body: data });
    return mapTokenResponse(raw);
  },

  // Authenticated
  getProfile: () =>
    request<DeveloperProfile>("/api/portal/my/profile"),

  updateProfile: (data: UpdateProfileRequest) =>
    request<{ message: string }>("/api/portal/my/profile", { method: "PUT", body: data }),

  listMySubscriptions: async () => {
    const data = await request<PortalSubscription[]>("/api/portal/my/subscriptions");
    return { subscriptions: Array.isArray(data) ? data : [] };
  },

  subscribe: (apiId: string, data: { plan_id: string; notes?: string }) =>
    request<Subscription>(`/api/portal/apis/${apiId}/subscribe`, { method: "POST", body: data }),

  // issueKey generates the key of an active subscription of the developer's,
  // replacing the one it had: the answer is the only time the key is shown.
  issueKey: (subscriptionId: string) =>
    request<IssuedKey>(`/api/portal/my/subscriptions/${subscriptionId}/key`, { method: "POST" }),
};

// errorMessage is the message the backend gave for err, else fallback.
export function errorMessage(err: unknown, fallback: string): string {
  if (err instanceof ApiError) {
    const body = err.data as { error?: { message?: unknown } } | undefined;
    if (typeof body?.error?.message === "string" && body.error.message) return body.error.message;
  }
  return fallback;
}

// isPermissionDenied tells whether err refused the request because the
// account's role lacks a portal permission (403 FORBIDDEN), unlike a
// signed-out session (401) or a refusal of the handler's own.
export function isPermissionDenied(err: unknown): boolean {
  if (!(err instanceof ApiError) || err.status !== 403) return false;
  const body = err.data as { error?: { code?: unknown } } | undefined;
  return body?.error?.code === "FORBIDDEN";
}

// Raw token response from backend (uses access_token, not token)
interface RawTokenResponse {
  access_token: string;
  refresh_token: string;
  user: {
    id: string;
    username: string;
    email?: string;
    display_name: string;
    role_name: string;
  };
}

function mapTokenResponse(raw: RawTokenResponse): AuthResponse {
  return {
    token: raw.access_token,
    refresh_token: raw.refresh_token,
    user: {
      id: raw.user.id,
      username: raw.user.username,
      email: raw.user.email || "",
      full_name: raw.user.display_name,
      role: raw.user.role_name,
    },
  };
}

// Types
export interface PortalApiSummary {
  id: string;
  name: string;
  description: string;
  version: string;
  lifecycle_status: string;
  categories: string[];
  has_openapi_spec: boolean;
  plan_count: number;
  created_at: string;
}

export interface PortalPlan {
  id: string;
  name: string;
  description: string;
  rate_limit: number;
  quota_day: number;
  quota_month: number;
}

export interface PortalApiDetail extends PortalApiSummary {
  // sent only when the API has one
  openapi_spec?: string;
  plans: PortalPlan[];
}

export interface RegisterRequest {
  username: string;
  email: string;
  password: string;
  full_name: string;
}

export interface LoginRequest {
  username: string;
  password: string;
}

export interface AuthResponse {
  token: string;
  refresh_token: string;
  user: {
    id: string;
    username: string;
    email: string;
    full_name: string;
    role: string;
  };
}

export interface DeveloperProfile {
  id: string;
  username: string;
  email?: string;
  display_name: string;
  active_subscriptions: number;
  // keys issued for active subscriptions
  total_api_keys: number;
  last_login_at?: string;
  created_at: string;
}

export interface UpdateProfileRequest {
  display_name?: string;
  email?: string;
}

export type SubscriptionStatus = "pending" | "active" | "suspended" | "revoked";

export interface Subscription {
  id: string;
  consumer_username: string;
  api_definition_id: string;
  plan_id: string;
  origin: "console" | "portal";
  status: SubscriptionStatus;
  requested_at: string;
  approved_at?: string;
  revoked_at?: string;
  notes?: string;
  created_at: string;
  updated_at: string;
}

// PortalSubscription is one of the developer's subscriptions. Its key is
// never listed: has_key tells whether one was issued.
export interface PortalSubscription extends Subscription {
  api_name: string;
  plan_name: string;
  has_key: boolean;
  key_issued_at?: string;
}

export interface IssuedKey {
  key: string;
  issued_at: string;
  // environments where the key is still being set up
  pending_environments: number;
  // environments that took the key where no gateway was seen applying it
  // (absent from an earlier backend)
  unconfirmed_environments?: number;
}

export { ApiError };
