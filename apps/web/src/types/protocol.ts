export type StreamMode = "on_demand" | "always_on";

export type StreamStatus = "idle" | "starting" | "live" | "stopping" | "error";

export type RotationDeg = 0 | 90 | 180 | 270;

export type HardwareRotationDeg = 0 | 180;

export type DisplayRotationDeg = 0 | 90 | 270;

export function hardwareRotationDeg(deg: RotationDeg): HardwareRotationDeg {
  return deg === 180 ? 180 : 0;
}

export function controlsDisplayRotationDeg(deg: RotationDeg): DisplayRotationDeg {
  return deg === 90 || deg === 270 ? deg : 0;
}

export type AWBMode = "auto" | "tungsten" | "fluorescent" | "indoor" | "daylight" | "cloudy";

export type TimelapseTriggerMode = "layer" | "interval" | "both";

export type GCodeState = "" | "IDLE" | "PREPARE" | "RUNNING" | "PAUSE" | "FINISH" | "FAILED";

export type MediaKind = "snapshot" | "recording" | "timelapse";

export type AlertChannelKind = "telegram" | "discord" | "webhook";

export type AlertRuleKey =
  | "print_started"
  | "print_finished"
  | "print_failed"
  | "pi_overheat"
  | "pi_throttled"
  | "camera_online"
  | "camera_offline"
  | "quota_warn";

export interface AlertRuleThresholdBounds {
  min: number;
  max: number;
}

export const ALERT_RULE_THRESHOLD_BOUNDS: Partial<Record<AlertRuleKey, AlertRuleThresholdBounds>> = {
  quota_warn: { min: 1, max: 100 },
  pi_overheat: { min: 40, max: 100 },
};

export function alertRuleThresholdBounds(key: AlertRuleKey): AlertRuleThresholdBounds | undefined {
  if (!Object.prototype.hasOwnProperty.call(ALERT_RULE_THRESHOLD_BOUNDS, key)) {
    return undefined;
  }
  return ALERT_RULE_THRESHOLD_BOUNDS[key];
}

export interface StreamProfile {
  preset: string;
  width: number;
  height: number;
  fps: number;
  bitrate_kbps: number;
  keyframe_sec: number;
}

export interface CameraControls {
  rotation_deg: RotationDeg;
  hflip: boolean;
  vflip: boolean;
  ev: number;
  awb: AWBMode;
}

export interface TimelapseConfig {
  enabled: boolean;
  trigger_mode: TimelapseTriggerMode;
  interval_sec: number;
  output_fps: number;
}

export interface TimelapseStatus {
  camera_id: string;
  active: boolean;
  job_id?: string;
  subtask_name?: string;
  trigger_mode?: TimelapseTriggerMode;
  interval_sec?: number;
  frame_count: number;
  last_layer: number;
  output_fps?: number;
  started_at?: string;
  last_capture_at?: string;
  manual?: boolean;
}

export interface StartTimelapseRequest {
  title?: string;
  trigger_mode?: TimelapseTriggerMode;
  interval_sec?: number;
  output_fps?: number;
}

export interface StopTimelapseRequest {
  discard?: boolean;
}

export interface ChangePasswordRequest {
  current_password: string;
  new_password: string;
}

export interface UpdateCameraControlsRequest {
  preset?: string;
  profile?: StreamProfile;
  controls?: CameraControls;
  mode?: StreamMode;
  timelapse_config?: TimelapseConfig;
}

export interface HelloPayload {
  edge_version: string;
  hostname: string;
  arch: string;
  camera_model?: string;
  printer_bound: boolean;
}

export interface PiTelemetry {
  cpu_temp_c: number;
  throttled_flags: number;
  under_voltage: boolean;
  throttled_now: boolean;
  wifi_ssid?: string;
  wifi_rssi_dbm?: number;
  load_1m: number;
  mem_used_mb: number;
  mem_total_mb: number;
  uptime_sec: number;
  stream_bitrate_kbps?: number;
  stream_fps?: number;
}

export interface PrinterState {
  connected: boolean;
  gcode_state: GCodeState;
  subtask_name?: string;
  layer_num: number;
  total_layer_num: number;
  progress_pct: number;
  remaining_min: number;
  nozzle_temp_c: number;
  nozzle_target_c: number;
  bed_temp_c: number;
  bed_target_c: number;
  print_speed_level?: number;
  updated_at: string;
}

export interface CameraRuntime {
  online: boolean;
  stream_status: StreamStatus;
  stream_error?: string;
  recording: boolean;
  viewer_count: number;
  hello?: HelloPayload;
  telemetry?: PiTelemetry;
  printer?: PrinterState;
  active_timelapse?: TimelapseStatus | null;
  updated_at?: string;
}

export interface Camera {
  id: string;
  slug: string;
  name: string;
  mode: StreamMode;
  profile: StreamProfile;
  controls: CameraControls;
  timelapse_config: TimelapseConfig;
  last_seen_at?: string;
  created_at: string;
  stream_path: string;
  runtime: CameraRuntime;
}

export interface WatchResponse {
  viewer_id: string;
  online: boolean;
  stream_path: string;
  playback_token: string;
  whep_url: string;
  hls_url: string;
  runtime: CameraRuntime;
}

export interface MediaMeta {
  display_rotation_deg?: DisplayRotationDeg;
  frames?: number;
  fps?: number;
}

export function parseMediaMeta(metaJson?: string): MediaMeta {
  if (!metaJson) return {};
  try {
    const parsed: unknown = JSON.parse(metaJson);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return {};
    const rec = parsed as Record<string, unknown>;
    const out: MediaMeta = {};
    if (
      rec.display_rotation_deg === 0 ||
      rec.display_rotation_deg === 90 ||
      rec.display_rotation_deg === 270
    ) {
      out.display_rotation_deg = rec.display_rotation_deg;
    }
    if (typeof rec.frames === "number" && Number.isInteger(rec.frames) && rec.frames >= 0) {
      out.frames = rec.frames;
    }
    if (typeof rec.fps === "number" && Number.isInteger(rec.fps) && rec.fps >= 0) {
      out.fps = rec.fps;
    }
    return out;
  } catch {
    return {};
  }
}

export function displayRotationDeg(
  source?: string | MediaMeta | { meta_json?: string } | null,
): DisplayRotationDeg {
  if (!source) return 0;
  let meta: MediaMeta;
  if (typeof source === "string") {
    meta = parseMediaMeta(source);
  } else if ("meta_json" in source && typeof source.meta_json === "string") {
    meta = parseMediaMeta(source.meta_json);
  } else if ("display_rotation_deg" in source) {
    meta = source;
  } else {
    meta = {};
  }
  const deg = meta.display_rotation_deg;
  return deg === 90 || deg === 270 ? deg : 0;
}

export interface MediaItem {
  id: string;
  camera_id: string;
  kind: MediaKind;
  title: string;
  object_key: string;
  thumb_key?: string;
  content_type: string;
  size_bytes: number;
  duration_sec: number;
  pinned: boolean;
  meta_json?: string;
  created_at: string;
}

export interface MediaKindStat {
  count: number;
  bytes: number;
}

export interface MediaListResponse {
  items: MediaItem[];
  used_bytes: number;
  quota_bytes: number;
  by_kind: Partial<Record<MediaKind, MediaKindStat>>;
}

export interface TelegramAlertChannelConfig {
  bot_token: string;
  chat_id: string;
  api_base_url?: string;
}

export interface DiscordAlertChannelConfig {
  webhook_url: string;
}

export interface WebhookAlertChannelConfig {
  url: string;
  secret?: string;
}

export type AlertChannelConfig =
  | TelegramAlertChannelConfig
  | DiscordAlertChannelConfig
  | WebhookAlertChannelConfig;

export interface TelegramAlertChannelConfigPatch {
  bot_token?: string;
  chat_id?: string;
  api_base_url?: string;
}

export interface DiscordAlertChannelConfigPatch {
  webhook_url?: string;
}

export interface WebhookAlertChannelConfigPatch {
  url?: string;
  secret?: string;
  clear_secret?: boolean;
}

export type AlertChannelConfigPatch =
  | TelegramAlertChannelConfigPatch
  | DiscordAlertChannelConfigPatch
  | WebhookAlertChannelConfigPatch;

export type CreateAlertChannelRequest =
  | {
      kind: "telegram";
      name: string;
      config: TelegramAlertChannelConfig;
      enabled?: boolean;
    }
  | {
      kind: "discord";
      name: string;
      config: DiscordAlertChannelConfig;
      enabled?: boolean;
    }
  | {
      kind: "webhook";
      name: string;
      config: WebhookAlertChannelConfig;
      enabled?: boolean;
    };

export interface UpdateAlertChannelRequest {
  name?: string;
  config?: AlertChannelConfigPatch;
  enabled?: boolean;
}

export interface UpdateAlertRuleRequest {
  enabled?: boolean;
  threshold_value?: number;
  cooldown_sec?: number;
}

export interface AlertChannelConfigSummary {
  chat_id?: string;
  api_base_url?: string;
  has_bot_token?: boolean;
  webhook_host?: string;
  has_webhook_url?: boolean;
  has_secret?: boolean;
}

export interface AlertChannel {
  id: string;
  kind: AlertChannelKind;
  name: string;
  enabled: boolean;
  config_summary: AlertChannelConfigSummary;
  created_at: string;
}

export interface AlertRule {
  rule_key: AlertRuleKey;
  enabled: boolean;
  threshold_value?: number | null;
  cooldown_sec: number;
  updated_at: string;
}

export interface AlertEvent {
  id: string;
  camera_id?: string;
  rule_key: string;
  dedupe_key: string;
  message: string;
  created_at: string;
}

export interface CameraStatusEvent {
  type: "camera_status";
  camera_id: string;
  ts: string;
  payload: CameraRuntime;
}

export interface TelemetryEvent {
  type: "telemetry";
  camera_id: string;
  ts: string;
  payload: PiTelemetry;
}

export interface PrinterStateEvent {
  type: "printer_state";
  camera_id: string;
  ts: string;
  payload: PrinterState;
}

export interface MediaCreatedEvent {
  type: "media_created";
  camera_id: string;
  ts: string;
  payload: MediaItem;
}

export interface MediaDeletedEvent {
  type: "media_deleted";
  camera_id: string;
  ts: string;
  payload: { id: string };
}

export interface TimelapseStatusEvent {
  type: "timelapse_status";
  camera_id: string;
  ts: string;
  payload: TimelapseStatus;
}

export interface GlobalAlertEvent {
  type: "alert";
  camera_id?: string;
  ts: string;
  payload: AlertEvent;
}

export type BrowserEvent =
  | CameraStatusEvent
  | TelemetryEvent
  | PrinterStateEvent
  | MediaCreatedEvent
  | MediaDeletedEvent
  | TimelapseStatusEvent
  | GlobalAlertEvent;

export interface AuthUser {
  id: string;
  username: string;
}

export interface BackendInfo {
  service: string;
  version: string;
  storage_driver: string;
  default_profile: StreamProfile;
  ingest_protocol: string;
  playback: string[];
  bambu_mqtt_mode: string;
}
