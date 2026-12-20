import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createSignal, createStore, flush } from "solid-js";
import { render } from "@solidjs/web";
import { api } from "../lib/api";
import * as playerMod from "../lib/player";
import { VideoViewport } from "./VideoViewport";
import { MediaGallery } from "./MediaGallery";
import { AlertsView } from "./AlertsView";
import type { AlertChannel, AlertRule, Camera, MediaItem } from "../types/protocol";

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

function flushMicrotasks(): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, 0));
}

describe("SolidJS v2 reactive stability & WebUI components", () => {
  let host: HTMLDivElement;
  let dispose: (() => void) | null = null;

  beforeEach(() => {
    host = document.createElement("div");
    document.body.appendChild(host);
  });

  afterEach(() => {
    dispose?.();
    dispose = null;
    host.remove();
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

    // Simulate 10 consecutive 1 Hz telemetry + printer_state updates in place.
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

  it("handles keyboard shortcuts (S/R/H/F) while ignoring events inside form inputs", async () => {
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

    dispose = render(
      () => (
        <div>
          <input id="form-guard-input" type="text" />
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

    // Events dispatched from an <input> must be ignored
    const input = host.querySelector<HTMLInputElement>("#form-guard-input")!;
    input.focus();
    input.dispatchEvent(new KeyboardEvent("keydown", { key: "s", bubbles: true }));
    input.dispatchEvent(new KeyboardEvent("keydown", { key: "r", bubbles: true }));
    await flushMicrotasks();
    expect(snapSpy).not.toHaveBeenCalled();
    expect(recSpy).not.toHaveBeenCalled();

    // Events dispatched outside editable controls trigger snapshot, recording, and HUD toggle
    input.blur();
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "s", bubbles: true }));
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "r", bubbles: true }));
    await flushMicrotasks();
    expect(snapSpy).toHaveBeenCalledTimes(1);
    expect(recSpy).toHaveBeenCalledWith("cam-1", true);

    expect(host.textContent).toContain("Pi 54.2°C");
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "h", bubbles: true }));
    flush();
    expect(host.textContent).not.toContain("Pi 54.2°C");
  });

  it("refreshes MediaGallery on WS signal, rotates 90-deg snapshots, and supports inline rename", async () => {
    const sampleItem: MediaItem = {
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

    const listSpy = vi.spyOn(api, "listMedia").mockResolvedValue({
      items: [sampleItem],
      used_bytes: 20480,
      quota_bytes: 18 * (1 << 30),
      by_kind: { snapshot: { count: 1, bytes: 20480 } },
    });
    const patchSpy = vi.spyOn(api, "patchMedia").mockResolvedValue({
      item: { ...sampleItem, title: "Renamed Snap" },
    });

    const [refreshSig, setRefreshSig] = createSignal(0);

    dispose = render(
      () => <MediaGallery cameraId="cam-1" refreshSignal={refreshSig()} onToast={() => {}} />,
      host,
    );

    flush();
    await flushMicrotasks();
    expect(listSpy).toHaveBeenCalledTimes(1);

    // Snapshot thumbnail should carry rotate-90 class from meta_json.display_rotation_deg
    const img = host.querySelector("img")!;
    expect(img.className).toContain("rotate-90");

    // Storage breakdown rendered
    expect(host.querySelector('[data-testid="storage-breakdown"]')?.textContent).toContain("Snapshots: 1");

    // WS media_created/media_deleted increments refreshSignal -> triggers refetch
    setRefreshSig(1);
    flush();
    await flushMicrotasks();
    expect(listSpy).toHaveBeenCalledTimes(2);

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
    expect(host.textContent).toContain("Renamed Snap");
  });

  it("masks secrets in AlertsView inputs and supports updating alert rules", async () => {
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

    vi.spyOn(api, "listAlertChannels").mockResolvedValue({ channels: [channel] });
    vi.spyOn(api, "listAlertRules").mockResolvedValue({ rules: [rule] });
    vi.spyOn(api, "listAlertEvents").mockResolvedValue({ events: [] });
    const updateRuleSpy = vi.spyOn(api, "updateAlertRule").mockResolvedValue({
      rule: { ...rule, threshold_value: 78 },
    });

    dispose = render(() => <AlertsView onToast={() => {}} />, host);
    flush();
    await flushMicrotasks();
    flush();

    // Telegram bot token defaults to type="password" and autocomplete="off"
    const fieldA = host.querySelector<HTMLInputElement>("#alert-field-a")!;
    expect(fieldA.type).toBe("password");
    expect(fieldA.getAttribute("autocomplete")).toBe("off");

    // Reveal button toggles password visibility
    const revealBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Reveal")!;
    revealBtn.click();
    flush();
    expect(host.querySelector<HTMLInputElement>("#alert-field-a")!.type).toBe("text");

    // Switching to Discord masks webhook URL as password
    const providerSelect = host.querySelector<HTMLSelectElement>("#alert-provider")!;
    providerSelect.value = "discord";
    providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    expect(host.querySelector<HTMLInputElement>("#alert-field-a")!.type).toBe("password");

    // Switching to generic webhook keeps URL text and masks optional HMAC secret as password
    providerSelect.value = "webhook";
    providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    expect(host.querySelector<HTMLInputElement>("#alert-field-a")!.type).toBe("text");
    expect(host.querySelector<HTMLInputElement>("#alert-field-b")!.type).toBe("password");
    expect(host.querySelector<HTMLInputElement>("#alert-field-b")!.getAttribute("autocomplete")).toBe("off");

    // Alert Rules & Thresholds update
    const thresholdInput = host.querySelector<HTMLInputElement>('input[aria-label="Pi Overheat threshold"]')!;
    thresholdInput.value = "78";
    thresholdInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    const saveRuleBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent === "Save")!;
    saveRuleBtn.click();
    await flushMicrotasks();

    expect(updateRuleSpy).toHaveBeenCalledWith("pi_overheat", {
      enabled: true,
      threshold_value: 78,
      cooldown_sec: 900,
    });
  });
});
