import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createSignal, createStore, flush } from "solid-js";
import { render } from "@solidjs/web";
import { api } from "../lib/api";
import * as playerMod from "../lib/player";
import { App } from "../App";
import { VideoViewport } from "./VideoViewport";
import { MediaGallery } from "./MediaGallery";
import { AlertsView } from "./AlertsView";
import { CameraSettingsDrawer } from "./CameraSettingsDrawer";
import { ChangePasswordModal } from "./ChangePasswordModal";
import { AddCameraModal } from "./AddCameraModal";
import type { AlertChannel, AlertEvent, AlertRule, Camera, MediaItem } from "../types/protocol";

function makeCamera(overrides?: Partial<Camera>): Camera {
  return {
    id: "cam-1",
    slug: "a1-mini",
    name: "A1 Mini Bed",
    mode: "on_demand",
    profile: {
      preset: "1080p15",
      width: 1920,
      height: 1080,
      fps: 15,
      bitrate_kbps: 2200,
      keyframe_sec: 2,
    },
    controls: {
      rotation_deg: 0,
      hflip: false,
      vflip: false,
      ev: 0,
      awb: "auto",
    },
    timelapse_config: {
      enabled: true,
      trigger_mode: "layer",
      interval_sec: 30,
      output_fps: 24,
    },
    created_at: "2026-01-01T00:00:00Z",
    stream_path: "cam_a1-mini",
    runtime: {
      online: true,
      stream_status: "live",
      recording: false,
      viewer_count: 1,
      telemetry: {
        cpu_temp_c: 54.2,
        throttled_flags: 0,
        under_voltage: false,
        throttled_now: false,
        load_1m: 0.4,
        mem_used_mb: 160,
        mem_total_mb: 512,
        uptime_sec: 3600,
      },
      printer: {
        connected: true,
        gcode_state: "RUNNING",
        subtask_name: "benchy.3mf",
        layer_num: 12,
        total_layer_num: 120,
        progress_pct: 10,
        remaining_min: 42,
        nozzle_temp_c: 220,
        nozzle_target_c: 220,
        bed_temp_c: 65,
        bed_target_c: 65,
        updated_at: "2026-01-01T00:00:00Z",
      },
    },
    ...overrides,
  };
}

class FakeWebSocket {
  static instances: FakeWebSocket[] = [];
  url: string;
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onclose: (() => void) | null = null;
  closed = false;

  constructor(url: string) {
    this.url = url;
    FakeWebSocket.instances.push(this);
  }

  emitOpen() {
    this.onopen?.();
  }

  emitMessage(payload: unknown) {
    this.onmessage?.({ data: JSON.stringify(payload) });
  }

  emitClose() {
    this.onclose?.();
  }

  close() {
    this.closed = true;
  }
}

function flushMicrotasks(): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, 0));
}

describe("SolidJS v2 reactive stability & WebUI components", () => {
  let host: HTMLDivElement;
  let dispose: (() => void) | null = null;

  beforeEach(() => {
    host = document.createElement("div");
    document.body.appendChild(host);
    FakeWebSocket.instances = [];
  });

  afterEach(() => {
    dispose?.();
    dispose = null;
    host.remove();
    vi.useRealTimers();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("does not re-trigger watchStart or listMedia during 1 Hz telemetry/printer store updates", async () => {
    const watchStartSpy = vi.spyOn(api, "watchStart").mockResolvedValue({
      viewer_id: "viewer-1",
      online: true,
      stream_path: "cam_a1-mini",
      playback_token: "tok-1",
      whep_url: "/whep/cam_a1-mini/whep",
      hls_url: "/hls/cam_a1-mini/index.m3u8?token=tok-1",
      runtime: makeCamera().runtime,
    });
    vi.spyOn(api, "watchStop").mockResolvedValue(undefined);
    const listMediaSpy = vi.spyOn(api, "listMedia").mockResolvedValue({
      items: [],
      used_bytes: 0,
      quota_bytes: 18 * (1 << 30),
      by_kind: {},
    });
    const attachSpy = vi.spyOn(playerMod, "attachStreamPlayer").mockReturnValue({
      stop: vi.fn(),
      updateCredentials: vi.fn(),
    });

    const [store, setStore] = createStore<{ cameras: Camera[] }>({
      cameras: [makeCamera()],
    });

    dispose = render(
      () => (
        <div>
          <VideoViewport
            camera={store.cameras[0]}
            onCameraUpdated={() => {}}
            onOpenSettings={() => {}}
            onToast={() => {}}
          />
          <MediaGallery cameraId={store.cameras[0].id} onToast={() => {}} />
        </div>
      ),
      host,
    );

    flush();
    await flushMicrotasks();

    expect(watchStartSpy).toHaveBeenCalledTimes(1);
    expect(attachSpy).toHaveBeenCalledTimes(1);
    expect(listMediaSpy).toHaveBeenCalledTimes(1);

    for (let i = 1; i <= 10; i++) {
      setStore((s) => {
        s.cameras[0].runtime.telemetry = {
          ...s.cameras[0].runtime.telemetry!,
          cpu_temp_c: 54 + i * 0.3,
          uptime_sec: 3600 + i,
        };
        s.cameras[0].runtime.printer = {
          ...s.cameras[0].runtime.printer!,
          layer_num: 12 + i,
          progress_pct: 10 + i,
        };
      });
      flush();
    }
    await flushMicrotasks();

    expect(watchStartSpy).toHaveBeenCalledTimes(1);
    expect(attachSpy).toHaveBeenCalledTimes(1);
    expect(listMediaSpy).toHaveBeenCalledTimes(1);
    expect(host.textContent).toContain("Layer 22/120");
  });

  it("gates watchStart on online state and auto-attaches when camera comes online", async () => {
    const watchStartSpy = vi.spyOn(api, "watchStart").mockResolvedValue({
      viewer_id: "viewer-2",
      online: true,
      stream_path: "cam_a1-mini",
      playback_token: "tok-2",
      whep_url: "/whep/cam_a1-mini/whep",
      hls_url: "/hls/cam_a1-mini/index.m3u8?token=tok-2",
      runtime: makeCamera().runtime,
    });
    vi.spyOn(api, "watchStop").mockResolvedValue(undefined);
    vi.spyOn(playerMod, "attachStreamPlayer").mockReturnValue({
      stop: vi.fn(),
      updateCredentials: vi.fn(),
    });

    const offlineCam = makeCamera();
    offlineCam.runtime.online = false;
    const [store, setStore] = createStore<{ cameras: Camera[] }>({ cameras: [offlineCam] });

    dispose = render(
      () => (
        <VideoViewport
          camera={store.cameras[0]}
          onCameraUpdated={() => {}}
          onOpenSettings={() => {}}
          onToast={() => {}}
        />
      ),
      host,
    );

    flush();
    await flushMicrotasks();
    expect(watchStartSpy).not.toHaveBeenCalled();

    setStore((s) => {
      s.cameras[0].runtime.online = true;
    });
    flush();
    await flushMicrotasks();
    expect(watchStartSpy).toHaveBeenCalledTimes(1);
  });

  it("handles keyboard shortcuts (S/R/H/F), suppresses them behind aria-modal dialogs, and supports PiP", async () => {
    vi.spyOn(api, "watchStart").mockResolvedValue({
      viewer_id: "viewer-3",
      online: true,
      stream_path: "cam_a1-mini",
      playback_token: "tok-3",
      whep_url: "/whep/cam_a1-mini/whep",
      hls_url: "/hls/cam_a1-mini/index.m3u8?token=tok-3",
      runtime: makeCamera().runtime,
    });
    vi.spyOn(api, "watchStop").mockResolvedValue(undefined);
    vi.spyOn(playerMod, "attachStreamPlayer").mockReturnValue({
      stop: vi.fn(),
      updateCredentials: vi.fn(),
    });

    const snapSpy = vi.spyOn(api, "captureSnapshot").mockResolvedValue({
      item: {
        id: "snap-1",
        camera_id: "cam-1",
        kind: "snapshot",
        title: "Snapshot",
        object_key: "snap.jpg",
        content_type: "image/jpeg",
        size_bytes: 1234,
        duration_sec: 0,
        pinned: false,
        created_at: "2026-01-01T00:00:00Z",
      },
      file_url: "/api/v1/media/snap-1/file",
    });
    const recSpy = vi.spyOn(api, "setRecording").mockResolvedValue({ recording: true });
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});

    const [store] = createStore<{ cameras: Camera[] }>({ cameras: [makeCamera()] });
    const [modalOpen, setModalOpen] = createSignal(false);

    dispose = render(
      () => (
        <div>
          <input id="form-guard-input" type="text" />
          {modalOpen() && <div role="dialog" aria-modal="true">Modal</div>}
          <VideoViewport
            camera={store.cameras[0]}
            onCameraUpdated={() => {}}
            onOpenSettings={() => {}}
            onToast={() => {}}
          />
        </div>
      ),
      host,
    );

    flush();
    await flushMicrotasks();

    const section = host.querySelector("section")!;
    const reqFs = vi.fn().mockResolvedValue(undefined);
    section.requestFullscreen = reqFs;

    const video = host.querySelector("video")!;
    const reqPiP = vi.fn().mockResolvedValue({});
    video.requestPictureInPicture = reqPiP;

    // Events dispatched from an <input> must be ignored
    const input = host.querySelector<HTMLInputElement>("#form-guard-input")!;
    input.focus();
    input.dispatchEvent(new KeyboardEvent("keydown", { key: "s", bubbles: true }));
    input.dispatchEvent(new KeyboardEvent("keydown", { key: "r", bubbles: true }));
    await flushMicrotasks();
    expect(snapSpy).not.toHaveBeenCalled();
    expect(recSpy).not.toHaveBeenCalled();

    // Events dispatched while an aria-modal dialog is open must also be suppressed (including F)
    input.blur();
    setModalOpen(true);
    flush();
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "f", bubbles: true }));
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "s", bubbles: true }));
    await flushMicrotasks();
    expect(reqFs).not.toHaveBeenCalled();
    expect(snapSpy).not.toHaveBeenCalled();

    // Closing modal restores shortcuts S, R, H, F
    setModalOpen(false);
    flush();
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "s", bubbles: true }));
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "r", bubbles: true }));
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "f", bubbles: true }));
    await flushMicrotasks();
    expect(snapSpy).toHaveBeenCalledTimes(1);
    expect(recSpy).toHaveBeenCalledWith("cam-1", true);
    expect(reqFs).toHaveBeenCalledTimes(1);

    expect(host.textContent).toContain("Pi 54.2°C");
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "h", repeat: true, bubbles: true }));
    flush();
    expect(host.textContent).toContain("Pi 54.2°C");
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "h", bubbles: true }));
    flush();
    expect(host.textContent).not.toContain("Pi 54.2°C");

    // PiP button triggers requestPictureInPicture
    const pipBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "PiP")!;
    pipBtn.click();
    await flushMicrotasks();
    expect(reqPiP).toHaveBeenCalledTimes(1);
  });

  it("renders WebRTC diagnostics pill, rotated 90/270 framing without clipping, and inline stream_error Retry", async () => {
    const watchStartSpy = vi.spyOn(api, "watchStart").mockResolvedValue({
      viewer_id: "viewer-diag",
      online: true,
      stream_path: "cam_a1-mini",
      playback_token: "tok-diag",
      whep_url: "/whep/cam_a1-mini/whep",
      hls_url: "/hls/cam_a1-mini/index.m3u8?token=tok-diag",
      runtime: makeCamera().runtime,
    });
    vi.spyOn(api, "watchStop").mockResolvedValue(undefined);

    let capturedOnStats: ((s: playerMod.PlayerStats | null) => void) | undefined;
    vi.spyOn(playerMod, "attachStreamPlayer").mockImplementation((_video, opts) => {
      capturedOnStats = opts.onStats;
      return { stop: vi.fn(), updateCredentials: vi.fn() };
    });

    const cam = makeCamera({
      controls: { rotation_deg: 90, hflip: false, vflip: false, ev: 0, awb: "auto" },
    });
    cam.runtime.stream_status = "error";
    cam.runtime.stream_error = "CSI camera busy";

    const onFocus = vi.fn();
    const [store, setStore] = createStore<{ cameras: Camera[] }>({ cameras: [cam] });

    dispose = render(
      () => (
        <VideoViewport
          camera={store.cameras[0]}
          compact
          onFocus={onFocus}
          onCameraUpdated={() => {}}
          onOpenSettings={() => {}}
          onToast={() => {}}
        />
      ),
      host,
    );

    flush();
    await flushMicrotasks();

    // Emit WebRTC stats -> diagnostics pill appears
    capturedOnStats?.({
      bitrateKbps: 1850,
      fps: 15,
      width: 1920,
      height: 1080,
      rttMs: 22,
      packetLossPct: 0.4,
    });
    flush();
    expect(host.querySelector('[data-testid="webrtc-diagnostics"]')?.textContent).toContain("1920×1080");
    expect(host.querySelector('[data-testid="webrtc-diagnostics"]')?.textContent).toContain("1850 kbps");

    // 90 deg rotation applies rotate-90 + inverse-aspect scale(0.5625)
    const video = host.querySelector("video")!;
    expect(video.className).toContain("rotate-90");
    expect(video.style.transform).toBe("scale(0.5625)");

    // 180 deg is hardware-only -> no CSS rotate or scale
    setStore((s) => {
      s.cameras[0].controls.rotation_deg = 180;
    });
    flush();
    expect(video.className).not.toContain("rotate-");
    expect(video.style.transform).toBe("");

    // Inline error + Retry in compact mode re-invokes watchStart without triggering onFocus
    const errBox = host.querySelector('[data-testid="stream-error"]')!;
    expect(errBox.textContent).toContain("CSI camera busy");
    const retryBtn = errBox.querySelector("button")!;
    retryBtn.click();
    flush();
    await flushMicrotasks();
    expect(onFocus).not.toHaveBeenCalled();
    expect(watchStartSpy).toHaveBeenCalledTimes(2);
  });

  it("supports manual timelapse start defaults, stop assembled vs <2 frames, and explicit Discard", async () => {
    vi.spyOn(api, "watchStart").mockResolvedValue({
      viewer_id: "viewer-tl",
      online: true,
      stream_path: "cam_a1-mini",
      playback_token: "tok-tl",
      whep_url: "/whep/cam_a1-mini/whep",
      hls_url: "/hls/cam_a1-mini/index.m3u8?token=tok-tl",
      runtime: makeCamera().runtime,
    });
    vi.spyOn(api, "watchStop").mockResolvedValue(undefined);
    vi.spyOn(playerMod, "attachStreamPlayer").mockReturnValue({
      stop: vi.fn(),
      updateCredentials: vi.fn(),
    });

    const startTlSpy = vi.spyOn(api, "startTimelapse").mockResolvedValue({
      timelapse: {
        camera_id: "cam-1",
        active: true,
        trigger_mode: "both",
        interval_sec: 15,
        frame_count: 1,
        last_layer: 12,
        output_fps: 30,
        manual: true,
      },
    });
    const stopTlSpy = vi
      .spyOn(api, "stopTimelapse")
      .mockResolvedValueOnce({ status: "stopped" })
      .mockResolvedValueOnce({ status: "discarded" });

    const toasts: string[] = [];
    const [store, setStore] = createStore<{ cameras: Camera[] }>({ cameras: [makeCamera()] });

    dispose = render(
      () => (
        <VideoViewport
          camera={store.cameras[0]}
          onCameraUpdated={() => {}}
          onOpenSettings={() => {}}
          onToast={(m) => toasts.push(m)}
        />
      ),
      host,
    );

    flush();
    await flushMicrotasks();

    // Open manual timelapse bar while printer is RUNNING -> defaults to "both"
    const startBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Start Timelapse")!;
    startBtn.click();
    flush();

    const triggerSel = host.querySelector<HTMLSelectElement>("#manual-tl-trigger")!;
    expect(triggerSel.value).toBe("both");

    const titleInput = host.querySelector<HTMLInputElement>("#manual-tl-title")!;
    titleInput.value = "Manual Benchy";
    titleInput.dispatchEvent(new Event("input", { bubbles: true }));

    const intervalInput = host.querySelector<HTMLInputElement>("#manual-tl-interval")!;
    intervalInput.value = "15";
    intervalInput.dispatchEvent(new Event("input", { bubbles: true }));

    const fpsInput = host.querySelector<HTMLInputElement>("#manual-tl-fps")!;
    fpsInput.value = "30";
    fpsInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    const form = host.querySelector<HTMLFormElement>('[data-testid="manual-timelapse-bar"]')!;
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await flushMicrotasks();

    expect(startTlSpy).toHaveBeenCalledWith("cam-1", {
      title: "Manual Benchy",
      trigger_mode: "both",
      interval_sec: 15,
      output_fps: 30,
    });

    // Activate timelapse in store -> Stop & Assemble + Discard buttons appear
    setStore((s) => {
      s.cameras[0].runtime.active_timelapse = {
        camera_id: "cam-1",
        active: true,
        trigger_mode: "both",
        interval_sec: 15,
        frame_count: 1,
        last_layer: 12,
        output_fps: 30,
        manual: true,
      };
    });
    flush();

    // Stop with <2 frames (no res.item) -> accurate discarded toast
    const stopBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Stop & Assemble")!;
    stopBtn.click();
    await flushMicrotasks();
    expect(stopTlSpy).toHaveBeenCalledWith("cam-1", { discard: false });
    expect(toasts.at(-1)).toContain("fewer than 2 frames");

    // Explicit Discard button sends { discard: true }
    const discardBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Discard")!;
    discardBtn.click();
    await flushMicrotasks();
    expect(stopTlSpy).toHaveBeenLastCalledWith("cam-1", { discard: true });
    expect(toasts.at(-1)).toBe("Timelapse discarded");
  });

  it("refreshes MediaGallery on WS signal, supports backup, snapshot-only rotation, rename, and lightbox Escape/delete close", async () => {
    const snapItem: MediaItem = {
      id: "m-1",
      camera_id: "cam-1",
      kind: "snapshot",
      title: "Initial Snap",
      object_key: "cam/snap.jpg",
      thumb_key: "cam/snap.jpg",
      content_type: "image/jpeg",
      size_bytes: 20480,
      duration_sec: 0,
      pinned: false,
      meta_json: JSON.stringify({ display_rotation_deg: 90 }),
      created_at: "2026-01-01T00:00:00Z",
    };
    const videoItem: MediaItem = {
      id: "m-2",
      camera_id: "cam-1",
      kind: "timelapse",
      title: "Benchy TL",
      object_key: "cam/tl.mp4",
      thumb_key: "cam/tl.jpg",
      content_type: "video/mp4",
      size_bytes: 102400,
      duration_sec: 12,
      pinned: false,
      meta_json: JSON.stringify({ display_rotation_deg: 90 }),
      created_at: "2026-01-01T00:01:00Z",
    };

    const listSpy = vi
      .spyOn(api, "listMedia")
      .mockResolvedValueOnce({
        items: [snapItem, videoItem],
        used_bytes: 122880,
        quota_bytes: 18 * (1 << 30),
        by_kind: {
          snapshot: { count: 1, bytes: 20480 },
          timelapse: { count: 1, bytes: 102400 },
        },
      })
      .mockResolvedValueOnce({
        items: [videoItem], // snapItem deleted externally
        used_bytes: 102400,
        quota_bytes: 18 * (1 << 30),
        by_kind: { timelapse: { count: 1, bytes: 102400 } },
      });
    const patchSpy = vi.spyOn(api, "patchMedia").mockResolvedValue({
      item: { ...snapItem, title: "Renamed Snap" },
    });
    const backupSpy = vi.spyOn(api, "triggerBackup").mockResolvedValue({ status: "ok" });

    const [refreshSig, setRefreshSig] = createSignal(0);

    dispose = render(
      () => <MediaGallery cameraId="cam-1" refreshSignal={refreshSig()} onToast={() => {}} />,
      host,
    );

    flush();
    await flushMicrotasks();
    expect(listSpy).toHaveBeenCalledTimes(1);

    // Snapshot thumbnail rotates 90 deg with inverse-aspect scale; video/mp4 timelapse thumbnail does NOT rotate
    const imgs = host.querySelectorAll("img");
    expect(imgs).toHaveLength(2);
    expect(imgs[0]!.className).toContain("rotate-90");
    expect(imgs[0]!.style.transform).toBe("scale(0.5625)");
    expect(imgs[1]!.className).not.toContain("rotate-");
    expect(imgs[1]!.style.transform).toBe("");

    // Storage breakdown rendered
    expect(host.querySelector('[data-testid="storage-breakdown"]')?.textContent).toContain("Snapshots: 1");

    // Backup SQLite trigger
    const backupBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Backup SQLite")!;
    backupBtn.click();
    await flushMicrotasks();
    expect(backupSpy).toHaveBeenCalledTimes(1);

    // Inline rename: Escape cancels, Enter commits via api.patchMedia
    const renameBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Rename")!;
    renameBtn.click();
    flush();

    let editInput = host.querySelector<HTMLInputElement>('input[aria-label="Edit media title"]')!;
    editInput.value = "Discarded";
    editInput.dispatchEvent(new Event("input", { bubbles: true }));
    editInput.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    flush();
    expect(patchSpy).not.toHaveBeenCalled();

    const renameBtn2 = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Rename")!;
    renameBtn2.click();
    flush();

    editInput = host.querySelector<HTMLInputElement>('input[aria-label="Edit media title"]')!;
    editInput.value = "Renamed Snap";
    editInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    editInput.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    await flushMicrotasks();
    flush();
    expect(patchSpy).toHaveBeenCalledWith("m-1", { title: "Renamed Snap" });

    // Open lightbox on rotated snapshot -> Escape closes it
    const thumbBtn = imgs[0]!.closest("button")!;
    thumbBtn.click();
    flush();
    const lightbox = host.querySelector('[data-testid="media-lightbox"]')!;
    expect(lightbox).not.toBeNull();
    expect(lightbox.querySelector("img")!.className).toContain("rotate-90");
    expect(lightbox.querySelector("img")!.style.transform).toBe("scale(0.5625)");

    window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    flush();
    expect(host.querySelector('[data-testid="media-lightbox"]')).toBeNull();

    // Reopen lightbox, then trigger refreshSignal where snapItem is gone -> lightbox auto-closes
    thumbBtn.click();
    flush();
    expect(host.querySelector('[data-testid="media-lightbox"]')).not.toBeNull();

    setRefreshSig(1);
    flush();
    await flushMicrotasks();
    flush();
    expect(listSpy).toHaveBeenCalledTimes(2);
    expect(host.querySelector('[data-testid="media-lightbox"]')).toBeNull();
  });

  it("masks secrets in AlertsView, preserves unsaved RuleRow edits on live refreshes, and PATCHes edited channels", async () => {
    const channel: AlertChannel = {
      id: "ch-1",
      kind: "telegram",
      name: "Ops Bot",
      enabled: true,
      config_summary: { chat_id: "12345", has_bot_token: true, has_secret: true },
      created_at: "2026-01-01T00:00:00Z",
    };
    const rule: AlertRule = {
      rule_key: "pi_overheat",
      enabled: true,
      threshold_value: 72,
      cooldown_sec: 900,
      updated_at: "2026-01-01T00:00:00Z",
    };
    const liveEvent: AlertEvent = {
      id: "ev-1",
      rule_key: "pi_overheat",
      dedupe_key: "d1",
      message: "Pi temperature reached 76C",
      created_at: "2026-01-01T00:02:00Z",
    };

    const listChannelsSpy = vi.spyOn(api, "listAlertChannels").mockResolvedValue({ channels: [channel] });
    const listRulesSpy = vi.spyOn(api, "listAlertRules").mockResolvedValue({ rules: [rule] });
    const listEventsSpy = vi
      .spyOn(api, "listAlertEvents")
      .mockResolvedValueOnce({ events: [] })
      .mockResolvedValueOnce({ events: [liveEvent] });
    const updateRuleSpy = vi.spyOn(api, "updateAlertRule").mockResolvedValue({
      rule: { ...rule, threshold_value: 78 },
    });
    const updateChannelSpy = vi.spyOn(api, "updateAlertChannel").mockResolvedValue({
      channel: { ...channel, name: "Ops Bot Renamed", config_summary: { ...channel.config_summary, chat_id: "99999" } },
    });

    const [refreshSig, setRefreshSig] = createSignal(0);

    dispose = render(() => <AlertsView refreshSignal={refreshSig()} onToast={() => {}} />, host);
    flush();
    await flushMicrotasks();
    flush();

    // Telegram bot token defaults to type="password" and autocomplete="off"
    const fieldA = host.querySelector<HTMLInputElement>("#alert-field-a")!;
    expect(fieldA.type).toBe("password");
    expect(fieldA.getAttribute("autocomplete")).toBe("off");

    // Edit RuleRow threshold locally (unsaved), then trigger a live WS alert refreshSignal
    const thresholdInput = host.querySelector<HTMLInputElement>('input[aria-label="Pi Overheat threshold"]')!;
    thresholdInput.value = "78";
    thresholdInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    setRefreshSig(1);
    flush();
    await flushMicrotasks();
    flush();

    // Only listAlertEvents re-fetched; unsaved threshold edit "78" is preserved!
    expect(listChannelsSpy).toHaveBeenCalledTimes(1);
    expect(listRulesSpy).toHaveBeenCalledTimes(1);
    expect(listEventsSpy).toHaveBeenCalledTimes(2);
    expect(host.textContent).toContain("Pi temperature reached 76C");
    expect(host.querySelector<HTMLInputElement>('input[aria-label="Pi Overheat threshold"]')!.value).toBe("78");

    // Save the edited rule
    const saveRuleBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Save")!;
    saveRuleBtn.click();
    await flushMicrotasks();
    expect(updateRuleSpy).toHaveBeenCalledWith("pi_overheat", {
      enabled: true,
      threshold_value: 78,
      cooldown_sec: 900,
    });

    // Inline channel PATCH editing preserves empty secret (omits bot_token) and trims inputs
    const editBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Edit")!;
    editBtn.click();
    flush();

    const editNameInput = host.querySelector<HTMLInputElement>('input[aria-label="Edit channel name"]')!;
    editNameInput.value = "  Ops Bot Renamed  ";
    editNameInput.dispatchEvent(new Event("input", { bubbles: true }));

    const editChatInput = host.querySelector<HTMLInputElement>('input[aria-label="Edit chat ID"]')!;
    editChatInput.value = " 99999 ";
    editChatInput.dispatchEvent(new Event("input", { bubbles: true }));

    const editSecretInput = host.querySelector<HTMLInputElement>('input[aria-label="Edit channel secret"]')!;
    expect(editSecretInput.type).toBe("password");
    flush();

    const saveChBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Save Changes")!;
    saveChBtn.click();
    await flushMicrotasks();

    expect(updateChannelSpy).toHaveBeenCalledWith("ch-1", {
      name: "Ops Bot Renamed",
      config: { chat_id: "99999" },
    });
  });

  it("validates, submits, and Escape-dismisses ChangePasswordModal", async () => {
    const changePwSpy = vi.spyOn(api, "changePassword").mockResolvedValue({ status: "ok" });
    const onClose = vi.fn();
    const onToast = vi.fn();

    dispose = render(() => <ChangePasswordModal onClose={onClose} onToast={onToast} />, host);
    flush();

    const cur = host.querySelector<HTMLInputElement>("#cp-current")!;
    const next = host.querySelector<HTMLInputElement>("#cp-new")!;
    const confirm = host.querySelector<HTMLInputElement>("#cp-confirm")!;
    const form = host.querySelector("form")!;

    // Mismatched confirmation blocks submit
    cur.value = "oldpass123";
    cur.dispatchEvent(new Event("input", { bubbles: true }));
    next.value = "newpass123";
    next.dispatchEvent(new Event("input", { bubbles: true }));
    confirm.value = "different123";
    confirm.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    expect(changePwSpy).not.toHaveBeenCalled();
    expect(host.textContent).toContain("do not match");

    // Matching valid password submits and closes
    confirm.value = "newpass123";
    confirm.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await flushMicrotasks();
    expect(changePwSpy).toHaveBeenCalledWith("oldpass123", "newpass123");
    expect(onToast).toHaveBeenCalled();
    expect(onClose).toHaveBeenCalledTimes(1);

    // Escape triggers onClose
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    expect(onClose).toHaveBeenCalledTimes(2);
  });

  it("supports Multi-Camera Grid toggle/focus and WS reconnect camera resync clearing stale active_timelapse in App", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeWebSocket);

    const cam1 = makeCamera({ id: "cam-1", slug: "a1-left", name: "A1 Left" });
    const cam2 = makeCamera({ id: "cam-2", slug: "a1-right", name: "A1 Right" });

    vi.spyOn(api, "getInfo").mockResolvedValue({
      service: "a1cam",
      version: "0.1.0",
      storage_driver: "local",
      default_profile: cam1.profile,
      ingest_protocol: "srt",
      playback: ["webrtc", "ll-hls"],
      bambu_mqtt_mode: "read-only",
    });
    vi.spyOn(api, "getMe").mockResolvedValue({ user: { id: "u-1", username: "admin" } });
    const listCamerasSpy = vi
      .spyOn(api, "listCameras")
      .mockResolvedValueOnce({ cameras: [cam1, cam2] })
      .mockResolvedValueOnce({
        // Fresh server payload after WS reconnect omits active_timelapse -> must clear stale badge
        cameras: [
          makeCamera({ id: "cam-1", slug: "a1-left", name: "A1 Left" }),
          makeCamera({ id: "cam-2", slug: "a1-right", name: "A1 Right" }),
        ],
      });
    vi.spyOn(api, "watchStart").mockResolvedValue({
      viewer_id: "v-app",
      online: true,
      stream_path: "cam_a1-left",
      playback_token: "tok-app",
      whep_url: "/whep/cam_a1-left/whep",
      hls_url: "/hls/cam_a1-left/index.m3u8?token=tok-app",
      runtime: cam1.runtime,
    });
    vi.spyOn(api, "watchStop").mockResolvedValue(undefined);
    vi.spyOn(playerMod, "attachStreamPlayer").mockReturnValue({
      stop: vi.fn(),
      updateCredentials: vi.fn(),
    });

    dispose = render(() => <App />, host);
    flush();
    await vi.advanceTimersByTimeAsync(0);
    flush();

    expect(listCamerasSpy).toHaveBeenCalledTimes(1);
    expect(FakeWebSocket.instances).toHaveLength(1);
    FakeWebSocket.instances[0]!.emitOpen();

    // Switch to Grid view (>1 camera) and focus cam-2
    const gridBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent?.includes("Grid (2)"))!;
    gridBtn.click();
    flush();
    expect(host.querySelector('[data-testid="camera-grid"]')).not.toBeNull();

    const focusBtns = Array.from(host.querySelectorAll("button")).filter((b) => b.textContent === "Focus");
    expect(focusBtns).toHaveLength(2);
    focusBtns[1]!.click();
    flush();
    expect(host.querySelector('[data-testid="camera-grid"]')).toBeNull();
    expect(host.textContent).toContain("A1 Right");

    // Emit WS timelapse_status active=true on cam-2 -> badge renders
    FakeWebSocket.instances[0]!.emitMessage({
      type: "timelapse_status",
      camera_id: "cam-2",
      ts: "2026-01-01T00:03:00Z",
      payload: {
        camera_id: "cam-2",
        active: true,
        trigger_mode: "interval",
        frame_count: 5,
        last_layer: 0,
        output_fps: 24,
      },
    });
    flush();
    expect(host.querySelector('[data-testid="timelapse-badge"]')).not.toBeNull();

    // Drop WS -> exponential backoff checks api.getMe() -> reconnects and resyncs cameras -> clears stale badge
    FakeWebSocket.instances[0]!.emitClose();
    await vi.advanceTimersByTimeAsync(1100);
    expect(FakeWebSocket.instances).toHaveLength(2);
    FakeWebSocket.instances[1]!.emitOpen();
    await vi.advanceTimersByTimeAsync(0);
    flush();

    expect(listCamerasSpy).toHaveBeenCalledTimes(2);
    expect(host.querySelector('[data-testid="timelapse-badge"]')).toBeNull();
  });

  it("falls back to execCommand copy in AddCameraModal when navigator.clipboard is unavailable", async () => {
    const cam = makeCamera();
    vi.spyOn(api, "createCamera").mockResolvedValue({
      camera: cam,
      token: "tok-new",
      edge_yaml: "backend:\n  token: tok-new\n",
    });
    const execSpy = vi.fn(() => true);
    document.execCommand = execSpy;
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true });

    const toasts: string[] = [];
    const onClose = vi.fn();
    dispose = render(
      () => <AddCameraModal onClose={onClose} onCreated={() => {}} onToast={(m) => toasts.push(m)} />,
      host,
    );
    flush();

    host.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await flushMicrotasks();
    flush();

    const copyBtn = Array.from(host.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Copy edge.yaml"),
    )!;
    copyBtn.click();
    await flushMicrotasks();
    flush();

    expect(execSpy).toHaveBeenCalledWith("copy");
    expect(toasts.at(-1)).toContain("Copied");

    window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("transitions back to LoginView on 401 session expiry from protected API calls", async () => {
    vi.stubGlobal("WebSocket", FakeWebSocket);

    const cam1 = makeCamera({ id: "cam-1", slug: "a1-mini", name: "A1 Mini" });
    vi.spyOn(api, "getInfo").mockResolvedValue({
      service: "a1cam",
      version: "0.1.0",
      storage_driver: "local",
      default_profile: cam1.profile,
      ingest_protocol: "srt",
      playback: ["webrtc", "ll-hls"],
      bambu_mqtt_mode: "read-only",
    });
    vi.spyOn(api, "getMe").mockResolvedValue({ user: { id: "u-1", username: "admin" } });
    vi.spyOn(api, "listCameras").mockResolvedValue({ cameras: [cam1] });
    vi.spyOn(api, "watchStart").mockResolvedValue({
      viewer_id: "v-401",
      online: true,
      stream_path: "cam_a1-mini",
      playback_token: "tok",
      whep_url: "/whep/cam_a1-mini/whep",
      hls_url: "/hls/cam_a1-mini/index.m3u8?token=tok",
      runtime: cam1.runtime,
    });
    vi.spyOn(api, "watchStop").mockResolvedValue(undefined);
    vi.spyOn(playerMod, "attachStreamPlayer").mockReturnValue({
      stop: vi.fn(),
      updateCredentials: vi.fn(),
    });

    dispose = render(() => <App />, host);
    flush();
    await flushMicrotasks();
    flush();
    expect(host.textContent).toContain("A1 Mini");

    // Simulate a protected API call returning 401 (e.g. session revoked after password change)
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(JSON.stringify({ error: "unauthorized" }), {
          status: 401,
          headers: { "Content-Type": "application/json" },
        }),
      ),
    );
    await expect(api.listMedia()).rejects.toThrow("unauthorized");
    flush();
    await flushMicrotasks();
    flush();

    expect(host.textContent).toContain("Sign In");
  });

  it("switches VideoViewport layout classes cleanly on fullscreenchange", async () => {
    vi.spyOn(api, "watchStart").mockResolvedValue({
      viewer_id: "viewer-fs",
      online: true,
      stream_path: "cam_a1-mini",
      playback_token: "tok-fs",
      whep_url: "/whep/cam_a1-mini/whep",
      hls_url: "/hls/cam_a1-mini/index.m3u8?token=tok-fs",
      runtime: makeCamera().runtime,
    });
    vi.spyOn(api, "watchStop").mockResolvedValue(undefined);
    vi.spyOn(playerMod, "attachStreamPlayer").mockReturnValue({
      stop: vi.fn(),
      updateCredentials: vi.fn(),
    });

    const [store] = createStore<{ cameras: Camera[] }>({ cameras: [makeCamera()] });

    dispose = render(
      () => (
        <VideoViewport
          camera={store.cameras[0]}
          onCameraUpdated={() => {}}
          onOpenSettings={() => {}}
          onToast={() => {}}
        />
      ),
      host,
    );

    flush();
    await flushMicrotasks();

    const section = host.querySelector("section")!;
    const video = host.querySelector("video")!;
    const stage = video.parentElement as HTMLDivElement;

    expect(section.className).toContain("rounded-2xl");
    expect(section.className).not.toContain("h-screen");
    expect(stage.className).toContain("aspect-video");
    expect(stage.className).not.toContain("flex-1");

    // Enter fullscreen on containerEl
    Object.defineProperty(document, "fullscreenElement", {
      value: section,
      configurable: true,
    });
    document.dispatchEvent(new Event("fullscreenchange"));
    flush();

    expect(section.className).toContain("h-screen");
    expect(section.className).toContain("w-screen");
    expect(section.className).toContain("rounded-none");
    expect(section.className).toContain("border-0");
    expect(section.className).toContain("bg-black");
    expect(stage.className).toContain("flex-1");
    expect(stage.className).toContain("min-h-0");
    expect(stage.className).not.toContain("aspect-video");

    // Exit fullscreen
    Object.defineProperty(document, "fullscreenElement", {
      value: null,
      configurable: true,
    });
    document.dispatchEvent(new Event("fullscreenchange"));
    flush();

    expect(section.className).toContain("rounded-2xl");
    expect(section.className).not.toContain("h-screen");
    expect(stage.className).toContain("aspect-video");
  });

  it("resyncs MediaGallery and AlertsView on WebSocket reconnect without clobbering unsaved RuleRow edits", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeWebSocket);

    const cam1 = makeCamera({ id: "cam-1", slug: "a1-mini", name: "A1 Mini" });
    const rule: AlertRule = {
      rule_key: "pi_overheat",
      enabled: true,
      threshold_value: 72,
      cooldown_sec: 900,
      updated_at: "2026-01-01T00:00:00Z",
    };

    vi.spyOn(api, "getInfo").mockResolvedValue({
      service: "a1cam",
      version: "0.1.0",
      storage_driver: "local",
      default_profile: cam1.profile,
      ingest_protocol: "srt",
      playback: ["webrtc", "ll-hls"],
      bambu_mqtt_mode: "read-only",
    });
    vi.spyOn(api, "getMe").mockResolvedValue({ user: { id: "u-1", username: "admin" } });
    vi.spyOn(api, "listCameras").mockResolvedValue({ cameras: [cam1] });
    vi.spyOn(api, "watchStart").mockResolvedValue({
      viewer_id: "v-resync",
      online: true,
      stream_path: "cam_a1-mini",
      playback_token: "tok",
      whep_url: "/whep/cam_a1-mini/whep",
      hls_url: "/hls/cam_a1-mini/index.m3u8?token=tok",
      runtime: cam1.runtime,
    });
    vi.spyOn(api, "watchStop").mockResolvedValue(undefined);
    vi.spyOn(playerMod, "attachStreamPlayer").mockReturnValue({
      stop: vi.fn(),
      updateCredentials: vi.fn(),
    });

    const listMediaSpy = vi.spyOn(api, "listMedia").mockResolvedValue({
      items: [],
      used_bytes: 0,
      quota_bytes: 18 * (1 << 30),
      by_kind: {},
    });
    const listChannelsSpy = vi.spyOn(api, "listAlertChannels").mockResolvedValue({ channels: [] });
    const listRulesSpy = vi.spyOn(api, "listAlertRules").mockResolvedValue({ rules: [rule] });
    const listEventsSpy = vi
      .spyOn(api, "listAlertEvents")
      .mockResolvedValueOnce({ events: [] })
      .mockResolvedValueOnce({
        events: [
          {
            id: "ev-reconn",
            rule_key: "pi_overheat",
            dedupe_key: "d-reconn",
            message: "Missed overheat alert",
            created_at: "2026-01-01T00:05:00Z",
          },
        ],
      });

    dispose = render(() => <App />, host);
    flush();
    await vi.advanceTimersByTimeAsync(0);
    flush();
    FakeWebSocket.instances[0]!.emitOpen();

    // Switch to Media Gallery -> initial fetch, then WS drop + reconnect triggers resync
    const galleryTab = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Media Gallery")!;
    galleryTab.click();
    flush();
    await vi.advanceTimersByTimeAsync(0);
    expect(listMediaSpy).toHaveBeenCalledTimes(1);

    FakeWebSocket.instances[0]!.emitClose();
    await vi.advanceTimersByTimeAsync(1100);
    FakeWebSocket.instances[1]!.emitOpen();
    await vi.advanceTimersByTimeAsync(0);
    flush();
    expect(listMediaSpy).toHaveBeenCalledTimes(2);

    // Switch to Alerts tab -> edit RuleRow unsaved value -> WS drop + reconnect fetches events only
    const alertsTab = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Alerts")!;
    alertsTab.click();
    flush();
    await vi.advanceTimersByTimeAsync(0);
    flush();
    expect(listChannelsSpy).toHaveBeenCalledTimes(1);
    expect(listRulesSpy).toHaveBeenCalledTimes(1);
    expect(listEventsSpy).toHaveBeenCalledTimes(1);

    const thresholdInput = host.querySelector<HTMLInputElement>('input[aria-label="Pi Overheat threshold"]')!;
    thresholdInput.value = "81";
    thresholdInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    FakeWebSocket.instances[1]!.emitClose();
    await vi.advanceTimersByTimeAsync(1100);
    FakeWebSocket.instances[2]!.emitOpen();
    await vi.advanceTimersByTimeAsync(0);
    flush();

    expect(listEventsSpy).toHaveBeenCalledTimes(2);
    expect(listRulesSpy).toHaveBeenCalledTimes(1);
    expect(host.textContent).toContain("Missed overheat alert");
    expect(host.querySelector<HTMLInputElement>('input[aria-label="Pi Overheat threshold"]')!.value).toBe("81");
  });

  it("handles CameraSettingsDrawer reactive resync, custom preset omission, clamping, token rotation confirm/copy/busy guard, and Escape", async () => {
    const customCam = makeCamera({
      id: "cam-custom",
      name: "Custom Cam",
      profile: {
        preset: "custom",
        width: 1280,
        height: 960,
        fps: 20,
        bitrate_kbps: 1800,
        keyframe_sec: 2,
      },
      controls: {
        rotation_deg: 90,
        hflip: true,
        vflip: false,
        ev: 0.4,
        awb: "indoor",
      },
      timelapse_config: {
        enabled: true,
        trigger_mode: "both",
        interval_sec: 45,
        output_fps: 30,
      },
    });
    const secondCam = makeCamera({
      id: "cam-2",
      name: "Second Cam",
      profile: {
        preset: "720p24",
        width: 1280,
        height: 720,
        fps: 24,
        bitrate_kbps: 1600,
        keyframe_sec: 2,
      },
      controls: {
        rotation_deg: 180,
        hflip: false,
        vflip: true,
        ev: -0.6,
        awb: "daylight",
      },
      timelapse_config: {
        enabled: false,
        trigger_mode: "interval",
        interval_sec: 60,
        output_fps: 20,
      },
    });

    const updateSpy = vi.fn(async (_id: string, _payload: unknown) => ({ camera: customCam }));
    vi.spyOn(api, "updateControls").mockImplementation(updateSpy);

    let resolveRotate!: (res: { token: string }) => void;
    const rotateSpy = vi.spyOn(api, "rotateCameraToken").mockImplementation(
      () =>
        new Promise<{ token: string }>((resolve) => {
          resolveRotate = resolve;
        }),
    );
    const restartSpy = vi.spyOn(api, "restartStream").mockResolvedValue({ status: "ok" });
    const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(false);
    const execSpy = vi.fn(() => true);
    document.execCommand = execSpy;
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true });

    const [activeCam, setActiveCam] = createSignal<Camera>(customCam);
    const onClose = vi.fn();
    const onUpdated = vi.fn();
    const toasts: string[] = [];

    dispose = render(
      () => (
        <CameraSettingsDrawer
          camera={activeCam()}
          onClose={onClose}
          onUpdated={onUpdated}
          onDeleted={() => {}}
          onToast={(m) => toasts.push(m)}
        />
      ),
      host,
    );
    flush();

    // Custom preset omits `preset` field and clamps out-of-range timelapse interval/fps
    const intervalInput = host.querySelector<HTMLInputElement>("#tl-interval-sec")!;
    intervalInput.value = "2";
    intervalInput.dispatchEvent(new Event("input", { bubbles: true }));

    const fpsInput = host.querySelector<HTMLInputElement>("#tl-output-fps")!;
    fpsInput.value = "120";
    fpsInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    const saveBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Apply Settings")!;
    saveBtn.click();
    await flushMicrotasks();

    expect(updateSpy).toHaveBeenCalledTimes(1);
    const sentPayload = updateSpy.mock.calls[0]![1] as Record<string, unknown>;
    expect(sentPayload).not.toHaveProperty("preset");
    expect(sentPayload.timelapse_config).toEqual({
      enabled: true,
      trigger_mode: "both",
      interval_sec: 5,
      output_fps: 60,
    });
    expect(onUpdated).toHaveBeenCalledTimes(1);

    // Declined window.confirm blocks restart and token rotation
    const restartBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Restart Stream")!;
    restartBtn.click();
    await flushMicrotasks();
    expect(restartSpy).not.toHaveBeenCalled();

    const rotateBtn = Array.from(host.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Rotate Edge Bearer Token"),
    )!;
    rotateBtn.click();
    await flushMicrotasks();
    expect(rotateSpy).not.toHaveBeenCalled();

    // Confirmed token rotation enforces busy guard against double-click, displays Copy button, and copies token
    confirmSpy.mockReturnValue(true);
    rotateBtn.click();
    flush();
    expect(rotateBtn.disabled).toBe(true);
    rotateBtn.click();
    expect(rotateSpy).toHaveBeenCalledTimes(1);

    resolveRotate({ token: "edge_tok_rotated_123" });
    await flushMicrotasks();
    flush();

    expect(host.textContent).toContain("edge_tok_rotated_123");
    const copyBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Copy")!;
    copyBtn.click();
    await flushMicrotasks();
    flush();
    expect(execSpy).toHaveBeenCalledWith("copy");
    expect(toasts.at(-1)).toContain("Copied rotated token");

    // Reactive camera switch resyncs inputs and clears rotatedToken
    setActiveCam(secondCam);
    flush();
    expect(host.querySelector<HTMLSelectElement>("#camera-quality-preset")!.value).toBe("720p24");
    expect(host.querySelector<HTMLInputElement>("#tl-interval-sec")!.value).toBe("60");
    expect(host.querySelector<HTMLInputElement>("#tl-output-fps")!.value).toBe("20");
    expect(host.textContent).not.toContain("edge_tok_rotated_123");

    // Saving a named preset includes `preset` in payload
    saveBtn.click();
    await flushMicrotasks();
    expect(updateSpy).toHaveBeenCalledTimes(2);
    expect(updateSpy.mock.calls[1]![1]).toMatchObject({ preset: "720p24" });

    // Escape dismisses drawer
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("enforces per-rule threshold bounds and preserves unsaved RuleRow edits across channel add and delete in AlertsView", async () => {
    const initialChannel: AlertChannel = {
      id: "ch-1",
      kind: "telegram",
      name: "Initial Bot",
      enabled: true,
      config_summary: { chat_id: "100", has_bot_token: true },
      created_at: "2026-01-01T00:00:00Z",
    };
    const addedChannel: AlertChannel = {
      id: "ch-2",
      kind: "discord",
      name: "Discord Ops",
      enabled: true,
      config_summary: { webhook_host: "discord.com", has_webhook_url: true },
      created_at: "2026-01-01T00:01:00Z",
    };
    const rules: AlertRule[] = [
      {
        rule_key: "pi_overheat",
        enabled: true,
        threshold_value: 75,
        cooldown_sec: 900,
        updated_at: "2026-01-01T00:00:00Z",
      },
      {
        rule_key: "quota_warn",
        enabled: true,
        threshold_value: 85,
        cooldown_sec: 3600,
        updated_at: "2026-01-01T00:00:00Z",
      },
    ];

    const listRulesSpy = vi.spyOn(api, "listAlertRules").mockResolvedValue({ rules });
    vi.spyOn(api, "listAlertChannels").mockResolvedValue({ channels: [initialChannel] });
    vi.spyOn(api, "listAlertEvents").mockResolvedValue({ events: [] });
    vi.spyOn(api, "createAlertChannel").mockResolvedValue({ channel: addedChannel });
    vi.spyOn(api, "deleteAlertChannel").mockResolvedValue(undefined);
    vi.spyOn(window, "confirm").mockReturnValue(true);

    dispose = render(() => <AlertsView onToast={() => {}} />, host);
    flush();
    await flushMicrotasks();
    flush();

    // Per-rule threshold bounds match pkg/protocol/api.go
    const overheatInput = host.querySelector<HTMLInputElement>('input[aria-label="Pi Overheat threshold"]')!;
    const quotaInput = host.querySelector<HTMLInputElement>('input[aria-label="Storage Quota Warning threshold"]')!;
    expect(overheatInput.min).toBe("40");
    expect(overheatInput.max).toBe("100");
    expect(quotaInput.min).toBe("1");
    expect(quotaInput.max).toBe("100");

    // Make an unsaved edit to RuleRow
    overheatInput.value = "88";
    overheatInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    // Add a channel -> channels updates directly, rules NOT re-fetched, unsaved edit "88" preserved
    const providerSelect = host.querySelector<HTMLSelectElement>("#alert-provider")!;
    providerSelect.value = "discord";
    providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    const nameInput = host.querySelector<HTMLInputElement>("#alert-name")!;
    nameInput.value = "Discord Ops";
    nameInput.dispatchEvent(new Event("input", { bubbles: true }));

    const fieldA = host.querySelector<HTMLInputElement>("#alert-field-a")!;
    fieldA.value = "https://discord.com/api/webhooks/1/secret";
    fieldA.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    nameInput.closest("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await flushMicrotasks();
    flush();

    expect(host.textContent).toContain("Discord Ops");
    expect(listRulesSpy).toHaveBeenCalledTimes(1);
    expect(host.querySelector<HTMLInputElement>('input[aria-label="Pi Overheat threshold"]')!.value).toBe("88");

    // Delete a channel -> removes directly, rules NOT re-fetched, unsaved edit "88" still preserved
    const deleteBtns = Array.from(host.querySelectorAll("button")).filter((b) => b.textContent === "Delete");
    deleteBtns[0]!.click();
    await flushMicrotasks();
    flush();

    expect(host.textContent).not.toContain("Initial Bot");
    expect(host.textContent).toContain("Discord Ops");
    expect(listRulesSpy).toHaveBeenCalledTimes(1);
    expect(host.querySelector<HTMLInputElement>('input[aria-label="Pi Overheat threshold"]')!.value).toBe("88");
  });

  it("renders inline rename Cancel button and guards double-submit in MediaGallery", async () => {
    const snapItem: MediaItem = {
      id: "m-rename",
      camera_id: "cam-1",
      kind: "snapshot",
      title: "Original Title",
      object_key: "cam/snap.jpg",
      thumb_key: "cam/snap.jpg",
      content_type: "image/jpeg",
      size_bytes: 1024,
      duration_sec: 0,
      pinned: false,
      created_at: "2026-01-01T00:00:00Z",
    };

    vi.spyOn(api, "listMedia").mockResolvedValue({
      items: [snapItem],
      used_bytes: 1024,
      quota_bytes: 18 * (1 << 30),
      by_kind: { snapshot: { count: 1, bytes: 1024 } },
    });

    let resolvePatch!: (res: { item: MediaItem }) => void;
    const patchSpy = vi.spyOn(api, "patchMedia").mockImplementation(
      () =>
        new Promise<{ item: MediaItem }>((resolve) => {
          resolvePatch = resolve;
        }),
    );

    dispose = render(() => <MediaGallery cameraId="cam-1" onToast={() => {}} />, host);
    flush();
    await flushMicrotasks();
    flush();

    // Open rename and click explicit Cancel button
    const renameBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Rename")!;
    renameBtn.click();
    flush();

    const cancelBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Cancel")!;
    expect(cancelBtn).toBeDefined();
    cancelBtn.click();
    flush();
    expect(host.querySelector('input[aria-label="Edit media title"]')).toBeNull();
    expect(patchSpy).not.toHaveBeenCalled();

    // Reopen rename and trigger Enter + Save rapidly -> double-submit guard allows only one patchMedia call
    const renameBtn2 = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Rename")!;
    renameBtn2.click();
    flush();

    const editInput = host.querySelector<HTMLInputElement>('input[aria-label="Edit media title"]')!;
    editInput.value = "Updated Title";
    editInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    const saveBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Save")!;
    editInput.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    editInput.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    saveBtn.click();
    flush();

    expect(patchSpy).toHaveBeenCalledTimes(1);
    expect(patchSpy).toHaveBeenCalledWith("m-rename", { title: "Updated Title" });

    resolvePatch({ item: { ...snapItem, title: "Updated Title" } });
    await flushMicrotasks();
    flush();
    expect(host.textContent).toContain("Updated Title");
  });

  it("closes manual timelapse bar across camera switches and offline transitions and captures snapshot slug before await", async () => {
    vi.spyOn(api, "watchStart").mockResolvedValue({
      viewer_id: "viewer-tl-close",
      online: true,
      stream_path: "cam_a1-mini",
      playback_token: "tok-tl-close",
      whep_url: "/whep/cam_a1-mini/whep",
      hls_url: "/hls/cam_a1-mini/index.m3u8?token=tok-tl-close",
      runtime: makeCamera().runtime,
    });
    vi.spyOn(api, "watchStop").mockResolvedValue(undefined);
    vi.spyOn(playerMod, "attachStreamPlayer").mockReturnValue({
      stop: vi.fn(),
      updateCredentials: vi.fn(),
    });

    let resolveSnap!: (res: { item: MediaItem; file_url: string }) => void;
    const snapSpy = vi.spyOn(api, "captureSnapshot").mockImplementation(
      () =>
        new Promise((resolve) => {
          resolveSnap = resolve;
        }),
    );

    const downloadedNames: string[] = [];
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) {
      downloadedNames.push(this.download);
    });

    const cam1 = makeCamera({ id: "cam-1", slug: "cam-one", name: "Cam One" });
    const cam2 = makeCamera({ id: "cam-2", slug: "cam-two", name: "Cam Two" });
    const [store, setStore] = createStore<{ cameras: Camera[]; activeIdx: number }>({
      cameras: [cam1, cam2],
      activeIdx: 0,
    });

    dispose = render(
      () => (
        <VideoViewport
          camera={store.cameras[store.activeIdx]}
          onCameraUpdated={() => {}}
          onOpenSettings={() => {}}
          onToast={() => {}}
        />
      ),
      host,
    );

    flush();
    await flushMicrotasks();

    // Open manual timelapse bar on cam-1
    const startTlBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Start Timelapse")!;
    startTlBtn.click();
    flush();
    expect(host.querySelector('[data-testid="manual-timelapse-bar"]')).not.toBeNull();

    // Start a snapshot on cam-1, then switch to cam-2 while snapshot is in flight
    const snapBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Snapshot")!;
    snapBtn.click();
    flush();
    expect(snapSpy).toHaveBeenCalledWith("cam-1");

    // Switching cameras closes the manual timelapse bar
    setStore((s) => {
      s.activeIdx = 1;
    });
    flush();
    expect(host.querySelector('[data-testid="manual-timelapse-bar"]')).toBeNull();

    // Snapshot resolves after switching to cam-2 -> download uses cam-one slug captured before await
    resolveSnap({
      item: {
        id: "snap-99",
        camera_id: "cam-1",
        kind: "snapshot",
        title: "Snap",
        object_key: "snap-99.jpg",
        content_type: "image/jpeg",
        size_bytes: 512,
        duration_sec: 0,
        pinned: false,
        created_at: "2026-01-01T00:00:00Z",
      },
      file_url: "/api/v1/media/snap-99/file",
    });
    await flushMicrotasks();
    expect(downloadedNames).toEqual(["cam-one-snap-99.jpg"]);

    // Reopen manual timelapse bar on cam-2, then transition cam-2 offline -> bar closes automatically
    const startTlBtn2 = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Start Timelapse")!;
    startTlBtn2.click();
    flush();
    expect(host.querySelector('[data-testid="manual-timelapse-bar"]')).not.toBeNull();

    setStore((s) => {
      s.cameras[1].runtime.online = false;
    });
    flush();
    expect(host.querySelector('[data-testid="manual-timelapse-bar"]')).toBeNull();
  });

  it("validates RuleRow form submissions, toggles generic webhook clear_secret, and preserves/replaces Discord webhook URL in AlertsView", async () => {
    const webhookChannel: AlertChannel = {
      id: "ch-wh",
      kind: "webhook",
      name: "Ops Hook",
      enabled: true,
      config_summary: { webhook_host: "hooks.example.com", has_secret: true },
      created_at: "2026-01-01T00:00:00Z",
    };
    const discordChannel: AlertChannel = {
      id: "ch-dc",
      kind: "discord",
      name: "Discord Alerts",
      enabled: true,
      config_summary: { webhook_host: "discord.com", has_webhook_url: true },
      created_at: "2026-01-01T00:01:00Z",
    };
    const overheatRule: AlertRule = {
      rule_key: "pi_overheat",
      enabled: true,
      threshold_value: 75,
      cooldown_sec: 900,
      updated_at: "2026-01-01T00:00:00Z",
    };
    const failedRule: AlertRule = {
      rule_key: "print_failed",
      enabled: true,
      cooldown_sec: 300,
      updated_at: "2026-01-01T00:00:00Z",
    };

    vi.spyOn(api, "listAlertChannels").mockResolvedValue({ channels: [webhookChannel, discordChannel] });
    vi.spyOn(api, "listAlertRules").mockResolvedValue({ rules: [overheatRule, failedRule] });
    vi.spyOn(api, "listAlertEvents").mockResolvedValue({ events: [] });

    let resolveRuleSave!: (res: { rule: AlertRule }) => void;
    const updateRuleSpy = vi.spyOn(api, "updateAlertRule").mockImplementation(
      () =>
        new Promise((resolve) => {
          resolveRuleSave = resolve;
        }),
    );
    const updateChannelSpy = vi
      .spyOn(api, "updateAlertChannel")
      .mockImplementation(async (id, payload) => {
        const base = id === "ch-wh" ? webhookChannel : discordChannel;
        return {
          channel: {
            ...base,
            name: payload.name ?? base.name,
            config_summary:
              id === "ch-wh" && payload.config && "clear_secret" in payload.config && payload.config.clear_secret
                ? { ...base.config_summary, has_secret: false }
                : base.config_summary,
          },
        };
      });

    const toasts: string[] = [];
    dispose = render(() => <AlertsView onToast={(m) => toasts.push(m)} />, host);
    flush();
    await flushMicrotasks();
    flush();

    // RuleRow renders as a <form> with required threshold/cooldown inputs and submit button
    const thresholdInput = host.querySelector<HTMLInputElement>('input[aria-label="Pi Overheat threshold"]')!;
    const cooldownInput = host.querySelector<HTMLInputElement>('input[aria-label="Pi Overheat cooldown"]')!;
    const ruleForm = thresholdInput.closest("form")!;
    const ruleSubmitBtn = ruleForm.querySelector<HTMLButtonElement>('button[type="submit"]')!;
    expect(ruleForm).not.toBeNull();
    expect(ruleSubmitBtn).not.toBeNull();
    expect(thresholdInput.required).toBe(true);
    expect(cooldownInput.required).toBe(true);

    // Blank threshold is rejected with a toast instead of silently omitting threshold_value
    thresholdInput.value = "";
    thresholdInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    ruleForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await flushMicrotasks();
    expect(updateRuleSpy).not.toHaveBeenCalled();
    expect(toasts.at(-1)).toContain("threshold");

    // Out-of-bounds threshold is rejected with a toast
    thresholdInput.value = "120";
    thresholdInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    ruleForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await flushMicrotasks();
    expect(updateRuleSpy).not.toHaveBeenCalled();
    expect(toasts.at(-1)).toContain("between 40°C and 100°C");

    // Valid threshold submits once and saving() guard blocks concurrent duplicate submits
    thresholdInput.value = "80";
    thresholdInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    ruleForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    ruleForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    expect(updateRuleSpy).toHaveBeenCalledTimes(1);
    expect(updateRuleSpy).toHaveBeenCalledWith("pi_overheat", {
      enabled: true,
      threshold_value: 80,
      cooldown_sec: 900,
    });

    resolveRuleSave({ rule: { ...overheatRule, threshold_value: 80 } });
    await flushMicrotasks();
    flush();

    // Generic webhook: toggling clear_secret clears and disables secret input and PATCHes { clear_secret: true }
    const editBtns = Array.from(host.querySelectorAll("button")).filter((b) => b.textContent === "Edit");
    expect(editBtns).toHaveLength(2);
    editBtns[0]!.click();
    flush();

    const whSecretInput = host.querySelector<HTMLInputElement>('input[aria-label="Edit channel secret"]')!;
    whSecretInput.value = "new-hmac-secret";
    whSecretInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    const clearSecretCheckbox = Array.from(host.querySelectorAll<HTMLInputElement>('input[type="checkbox"]')).find(
      (cb) => cb.closest("label")?.textContent?.includes("Clear stored HMAC secret"),
    )!;
    expect(clearSecretCheckbox).toBeDefined();
    clearSecretCheckbox.checked = true;
    clearSecretCheckbox.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    expect(whSecretInput.disabled).toBe(true);
    expect(whSecretInput.value).toBe("");

    const saveWhBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Save Changes")!;
    saveWhBtn.click();
    await flushMicrotasks();
    flush();

    expect(updateChannelSpy).toHaveBeenCalledWith("ch-wh", {
      name: "Ops Hook",
      config: { clear_secret: true },
    });

    // Discord: saving name change with blank secret preserves masked webhook URL (omits config)
    const editBtnsAfterWh = Array.from(host.querySelectorAll("button")).filter((b) => b.textContent === "Edit");
    editBtnsAfterWh[1]!.click();
    flush();

    const dcNameInput = host.querySelector<HTMLInputElement>('input[aria-label="Edit channel name"]')!;
    dcNameInput.value = "Discord Ops";
    dcNameInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    const saveDcBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Save Changes")!;
    saveDcBtn.click();
    await flushMicrotasks();
    flush();

    expect(updateChannelSpy).toHaveBeenLastCalledWith("ch-dc", {
      name: "Discord Ops",
    });

    // Discord: entering a new webhook URL sends config.webhook_url replacement
    const editBtnsAfterDc = Array.from(host.querySelectorAll("button")).filter((b) => b.textContent === "Edit");
    editBtnsAfterDc[1]!.click();
    flush();

    const dcSecretInput = host.querySelector<HTMLInputElement>('input[aria-label="Edit channel secret"]')!;
    expect(dcSecretInput.type).toBe("password");
    dcSecretInput.value = "https://discord.com/api/webhooks/42/replacement-token";
    dcSecretInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    const saveDcBtn2 = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Save Changes")!;
    saveDcBtn2.click();
    await flushMicrotasks();
    flush();

    expect(updateChannelSpy).toHaveBeenLastCalledWith("ch-dc", {
      name: "Discord Ops",
      config: { webhook_url: "https://discord.com/api/webhooks/42/replacement-token" },
    });
  });
});
