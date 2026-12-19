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
  updated_at: string;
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
