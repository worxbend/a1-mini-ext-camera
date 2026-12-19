export type StreamMode = "on_demand" | "always_on";

export type StreamStatus = "idle" | "starting" | "live" | "stopping" | "error";

export interface StreamProfile {
  preset: string;
  width: number;
  height: number;
  fps: number;
  bitrate_kbps: number;
  keyframe_sec: number;
}

export interface CameraControls {
  rotation_deg: number;
  hflip: boolean;
  vflip: boolean;
  ev: number;
  awb: string;
}

export interface TimelapseConfig {
  enabled: boolean;
  trigger_mode: "layer" | "interval" | "both";
  interval_sec: number;
  output_fps: number;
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
  gcode_state: string;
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

export interface MediaItem {
  id: string;
  camera_id: string;
  kind: "snapshot" | "recording" | "timelapse";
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

export interface AlertChannel {
  id: string;
  kind: "telegram" | "discord" | "webhook";
  name: string;
  config_json: string;
  enabled: boolean;
  created_at: string;
}

export interface AlertEvent {
  id: string;
  camera_id?: string;
  rule_key: string;
  dedupe_key: string;
  message: string;
  created_at: string;
}

export interface BrowserEvent {
  type: "camera_status" | "telemetry" | "printer_state" | "media_created" | "media_deleted" | "alert";
  camera_id?: string;
  ts: string;
  payload?: unknown;
}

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
