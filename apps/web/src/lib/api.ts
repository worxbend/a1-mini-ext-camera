import type {
  AlertChannel,
  AlertEvent,
  AlertRule,
  AlertRuleKey,
  AuthUser,
  BackendInfo,
  Camera,
  ChangePasswordRequest,
  CreateAlertChannelRequest,
  MediaItem,
  MediaListResponse,
  StartTimelapseRequest,
  StopTimelapseRequest,
  TimelapseStatus,
  UpdateAlertChannelRequest,
  UpdateAlertRuleRequest,
  UpdateCameraControlsRequest,
  WatchResponse,
} from "../types/protocol";

export class ApiError extends Error {
  status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

type UnauthorizedHandler = () => void;
let unauthorizedHandler: UnauthorizedHandler | null = null;

export function setUnauthorizedHandler(handler: UnauthorizedHandler | null): void {
  unauthorizedHandler = handler;
}

function shouldNotifyUnauthorized(path: string, msg: string): boolean {
  if (path === "/api/v1/auth/login" || path === "/api/v1/auth/me") {
    return false;
  }
  if (path === "/api/v1/auth/password" && msg.toLowerCase().includes("current password")) {
    return false;
  }
  return true;
}

async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const res = await fetch(path, {
    credentials: "same-origin",
    ...init,
    headers: {
      ...(init.body ? { "Content-Type": "application/json" } : {}),
      ...(init.headers ?? {}),
    },
  });
  if (res.status === 204) {
    return undefined as T;
  }
  const text = await res.text();
  let data: unknown = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = { error: text };
    }
  }
  if (!res.ok) {
    const msg =
      typeof data === "object" && data !== null && "error" in data && typeof (data as { error: unknown }).error === "string"
        ? (data as { error: string }).error
        : `HTTP ${res.status}`;
    if (res.status === 401 && shouldNotifyUnauthorized(path, msg)) {
      unauthorizedHandler?.();
    }
    throw new ApiError(res.status, msg);
  }
  return data as T;
}

export const api = {
  getInfo: () => request<BackendInfo>("/api/v1/info"),

  getMe: () => request<{ user: AuthUser }>("/api/v1/auth/me"),
  login: (username: string, password: string) =>
    request<{ user: AuthUser }>("/api/v1/auth/login", {
      method: "POST",
      body: JSON.stringify({ username, password }),
    }),
  logout: () => request<void>("/api/v1/auth/logout", { method: "POST" }),
  changePassword: (currentPassword: string, newPassword: string) => {
    const body: ChangePasswordRequest = {
      current_password: currentPassword,
      new_password: newPassword,
    };
    return request<{ status: string }>("/api/v1/auth/password", {
      method: "POST",
      body: JSON.stringify(body),
    });
  },

  listCameras: () => request<{ cameras: Camera[] }>("/api/v1/cameras"),
  createCamera: (name: string, slug: string) =>
    request<{ camera: Camera; token: string; edge_yaml: string }>("/api/v1/cameras", {
      method: "POST",
      body: JSON.stringify({ name, slug }),
    }),
  deleteCamera: (id: string) => request<void>(`/api/v1/cameras/${encodeURIComponent(id)}`, { method: "DELETE" }),
  rotateCameraToken: (id: string) =>
    request<{ token: string }>(`/api/v1/cameras/${encodeURIComponent(id)}/rotate-token`, { method: "POST" }),

  watchStart: (id: string, viewerId?: string) =>
    request<WatchResponse>(`/api/v1/cameras/${encodeURIComponent(id)}/watch`, {
      method: "POST",
      body: JSON.stringify(viewerId ? { viewer_id: viewerId } : {}),
    }),
  watchStop: (id: string, viewerId: string) =>
    request<void>(`/api/v1/cameras/${encodeURIComponent(id)}/watch?viewer_id=${encodeURIComponent(viewerId)}`, {
      method: "DELETE",
    }),

  updateControls: (id: string, payload: UpdateCameraControlsRequest) =>
    request<{ camera: Camera }>(`/api/v1/cameras/${encodeURIComponent(id)}/controls`, {
      method: "POST",
      body: JSON.stringify(payload),
    }),

  restartStream: (id: string) =>
    request<{ status: string }>(`/api/v1/cameras/${encodeURIComponent(id)}/restart`, { method: "POST" }),

  captureSnapshot: (id: string) =>
    request<{ item: MediaItem; file_url: string }>(`/api/v1/cameras/${encodeURIComponent(id)}/snapshot`, {
      method: "POST",
    }),

  setRecording: (id: string, active: boolean) =>
    request<{ recording: boolean }>(
      `/api/v1/cameras/${encodeURIComponent(id)}/recording/${active ? "start" : "stop"}`,
      { method: "POST" },
    ),

  startTimelapse: (id: string, payload?: StartTimelapseRequest) =>
    request<{ timelapse: TimelapseStatus }>(`/api/v1/cameras/${encodeURIComponent(id)}/timelapse/start`, {
      method: "POST",
      body: JSON.stringify(payload ?? {}),
    }),

  stopTimelapse: (id: string, payload?: StopTimelapseRequest) =>
    request<{ status: string; item?: MediaItem }>(`/api/v1/cameras/${encodeURIComponent(id)}/timelapse/stop`, {
      method: "POST",
      body: JSON.stringify(payload ?? {}),
    }),

  listMedia: (params?: { camera_id?: string; kind?: string; pinned?: boolean }) => {
    const q = new URLSearchParams();
    if (params?.camera_id) q.set("camera_id", params.camera_id);
    if (params?.kind) q.set("kind", params.kind);
    if (params?.pinned) q.set("pinned", "true");
    const suffix = q.toString() ? `?${q.toString()}` : "";
    return request<MediaListResponse>(`/api/v1/media${suffix}`);
  },
  patchMedia: (id: string, payload: { title?: string; pinned?: boolean }) =>
    request<{ item: MediaItem }>(`/api/v1/media/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(payload),
    }),
  deleteMedia: (id: string) => request<void>(`/api/v1/media/${encodeURIComponent(id)}`, { method: "DELETE" }),

  triggerBackup: () => request<{ status: string }>("/api/v1/admin/backup", { method: "POST" }),

  listAlertChannels: () => request<{ channels: AlertChannel[] }>("/api/v1/alerts/channels"),
  createAlertChannel: (payload: CreateAlertChannelRequest) =>
    request<{ channel: AlertChannel }>("/api/v1/alerts/channels", {
      method: "POST",
      body: JSON.stringify(payload),
    }),
  updateAlertChannel: (id: string, payload: UpdateAlertChannelRequest) =>
    request<{ channel: AlertChannel }>(`/api/v1/alerts/channels/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(payload),
    }),
  deleteAlertChannel: (id: string) =>
    request<void>(`/api/v1/alerts/channels/${encodeURIComponent(id)}`, { method: "DELETE" }),
  testAlertChannel: (id: string) =>
    request<{ status: string }>(`/api/v1/alerts/channels/${encodeURIComponent(id)}/test`, { method: "POST" }),

  listAlertRules: () => request<{ rules: AlertRule[] }>("/api/v1/alerts/rules"),
  updateAlertRule: (ruleKey: AlertRuleKey, payload: UpdateAlertRuleRequest) =>
    request<{ rule: AlertRule }>(`/api/v1/alerts/rules/${encodeURIComponent(ruleKey)}`, {
      method: "PATCH",
      body: JSON.stringify(payload),
    }),

  listAlertEvents: () => request<{ events: AlertEvent[] }>("/api/v1/alerts/events"),
};
