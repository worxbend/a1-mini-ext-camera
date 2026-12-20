import { createSignal, onSettled } from "solid-js";
import { Show } from "@solidjs/web";
import { api } from "../lib/api";
import type { AWBMode, Camera, CameraControls, RotationDeg, TimelapseConfig } from "../types/protocol";

export function CameraSettingsDrawer(props: {
  camera: Camera;
  onClose: () => void;
  onUpdated: (cam: Camera) => void;
  onDeleted: (id: string) => void;
  onToast: (msg: string) => void;
}) {
  // SolidJS v2 writable derived signals resync cleanly whenever props.camera changes
  const [preset, setPreset] = createSignal(() => props.camera.profile.preset || "1080p15");
  const [rotation, setRotation] = createSignal<RotationDeg>(() => props.camera.controls.rotation_deg);
  const [hflip, setHflip] = createSignal(() => props.camera.controls.hflip);
  const [vflip, setVflip] = createSignal(() => props.camera.controls.vflip);
  const [ev, setEv] = createSignal(() => props.camera.controls.ev);
  const [awb, setAwb] = createSignal<AWBMode>(() => props.camera.controls.awb || "auto");
  const [tlEnabled, setTlEnabled] = createSignal(() => props.camera.timelapse_config.enabled);
  const [tlTrigger, setTlTrigger] = createSignal<TimelapseConfig["trigger_mode"]>(
    () => props.camera.timelapse_config.trigger_mode || "layer",
  );
  const [tlInterval, setTlInterval] = createSignal(() => props.camera.timelapse_config.interval_sec || 30);
  const [tlFps, setTlFps] = createSignal(() => props.camera.timelapse_config.output_fps || 24);
  const [rotatedToken, setRotatedToken] = createSignal<string | null>(() => {
    void props.camera.id;
    return null;
  });
  const [saving, setSaving] = createSignal(false);

  onSettled(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        props.onClose();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  });

  const handleSave = async () => {
    setSaving(true);
    try {
      const clampedInterval = Math.min(3600, Math.max(5, Math.round(tlInterval() || 30)));
      const clampedFps = Math.min(60, Math.max(10, Math.round(tlFps() || 24)));
      const controls: CameraControls = {
        rotation_deg: rotation(),
        hflip: hflip(),
        vflip: vflip(),
        ev: ev(),
        awb: awb(),
      };
      const tl: TimelapseConfig = {
        enabled: tlEnabled(),
        trigger_mode: tlTrigger(),
        interval_sec: clampedInterval,
        output_fps: clampedFps,
      };
      const res = await api.updateControls(props.camera.id, {
        preset: preset(),
        controls,
        timelapse_config: tl,
      });
      props.onUpdated(res.camera);
      props.onToast("Camera settings synced to Pi Zero 2 W");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Failed to save settings");
    } finally {
      setSaving(false);
    }
  };

  const handleRestart = async () => {
    try {
      await api.restartStream(props.camera.id);
      props.onToast("Restarting camera stream...");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Restart failed");
    }
  };

  const handleRotateToken = async () => {
    try {
      const res = await api.rotateCameraToken(props.camera.id);
      setRotatedToken(res.token);
      props.onToast("Camera token rotated — update /etc/a1cam/edge.yaml on Pi");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Rotate token failed");
    }
  };

  const handleDelete = async () => {
    if (!window.confirm(`Delete camera "${props.camera.name}" and its tracked media records?`)) return;
    try {
      await api.deleteCamera(props.camera.id);
      props.onDeleted(props.camera.id);
      props.onClose();
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Delete failed");
    }
  };

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-labelledby="camera-settings-title"
      onClick={(e) => {
        if (e.target === e.currentTarget) props.onClose();
      }}
      class="fixed inset-0 z-40 flex justify-end bg-black/60 backdrop-blur-xs"
    >
      <div class="flex h-full w-full max-w-md flex-col border-l border-zinc-800 bg-zinc-900 p-5 text-sm shadow-2xl">
        <div class="flex items-center justify-between border-b border-zinc-800 pb-3">
          <div>
            <h2 id="camera-settings-title" class="font-semibold text-zinc-100">Camera Controls</h2>
            <p class="text-xs text-zinc-400">{props.camera.name}</p>
          </div>
          <button
            type="button"
            onClick={() => props.onClose()}
            class="rounded-lg border border-zinc-700 px-2.5 py-1 text-xs text-zinc-300 hover:bg-zinc-800"
          >
            Close
          </button>
        </div>

        <div class="mt-4 flex-1 space-y-5 overflow-y-auto pr-1">
          <div>
            <label class="block text-xs font-medium text-zinc-300">Quality Preset (Pi Hardware H.264)</label>
            <select
              value={preset()}
              onChange={(e) => setPreset(e.currentTarget.value)}
              class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-xs text-zinc-100"
            >
              <option value="1080p15">1080p @ 15 fps (~2.2 Mbps — default balanced)</option>
              <option value="720p24">720p @ 24 fps (~1.6 Mbps — smooth motion)</option>
              <option value="480p15">480p @ 15 fps (~700 kbps — low heat / bandwidth)</option>
            </select>
          </div>

          <div class="grid grid-cols-2 gap-3">
            <div>
              <label class="block text-xs font-medium text-zinc-300">Rotation</label>
              <select
                value={String(rotation())}
                onChange={(e) => setRotation(Number(e.currentTarget.value) as RotationDeg)}
                class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-xs text-zinc-100"
              >
                <option value="0">0° (ISP)</option>
                <option value="90">90° (Viewer + MP4 meta)</option>
                <option value="180">180° (ISP upside-down)</option>
                <option value="270">270° (Viewer + MP4 meta)</option>
              </select>
            </div>
            <div>
              <label class="block text-xs font-medium text-zinc-300">White Balance (AWB)</label>
              <select
                value={awb()}
                onChange={(e) => setAwb(e.currentTarget.value as AWBMode)}
                class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-xs text-zinc-100"
              >
                <option value="auto">Auto</option>
                <option value="indoor">Indoor</option>
                <option value="daylight">Daylight</option>
                <option value="tungsten">Tungsten</option>
                <option value="fluorescent">Fluorescent</option>
                <option value="cloudy">Cloudy</option>
              </select>
            </div>
          </div>

          <div class="flex items-center gap-6 text-xs text-zinc-300">
            <label class="flex items-center gap-2">
              <input type="checkbox" checked={hflip()} onChange={(e) => setHflip(e.currentTarget.checked)} />
              Horizontal Flip
            </label>
            <label class="flex items-center gap-2">
              <input type="checkbox" checked={vflip()} onChange={(e) => setVflip(e.currentTarget.checked)} />
              Vertical Flip
            </label>
          </div>

          <div>
            <div class="flex justify-between text-xs text-zinc-300">
              <span>Exposure Compensation (EV)</span>
              <span class="font-mono">{ev().toFixed(1)}</span>
            </div>
            <input
              type="range"
              min="-2"
              max="2"
              step="0.2"
              value={ev()}
              onInput={(e) => setEv(Number(e.currentTarget.value))}
              class="mt-1 w-full accent-emerald-400"
            />
          </div>

          <div class="space-y-3 rounded-xl border border-zinc-800 bg-zinc-950/60 p-3.5">
            <div class="flex items-center justify-between">
              <span class="text-xs font-semibold text-zinc-200">Auto Print Timelapse</span>
              <input type="checkbox" checked={tlEnabled()} onChange={(e) => setTlEnabled(e.currentTarget.checked)} />
            </div>
            <div class="grid grid-cols-3 gap-2.5 text-xs">
              <div>
                <label class="text-zinc-400">Trigger</label>
                <select
                  value={tlTrigger()}
                  onChange={(e) => setTlTrigger(e.currentTarget.value as TimelapseConfig["trigger_mode"])}
                  class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-zinc-100"
                >
                  <option value="layer">Layer</option>
                  <option value="interval">Interval</option>
                  <option value="both">Both</option>
                </select>
              </div>
              <div>
                <label class="text-zinc-400" for="tl-interval-sec">
                  Interval (s)
                </label>
                <input
                  id="tl-interval-sec"
                  type="number"
                  min="5"
                  max="3600"
                  value={tlInterval()}
                  onInput={(e) => setTlInterval(Number(e.currentTarget.value))}
                  class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-zinc-100"
                />
              </div>
              <div>
                <label class="text-zinc-400" for="tl-output-fps">
                  Output FPS
                </label>
                <input
                  id="tl-output-fps"
                  type="number"
                  min="10"
                  max="60"
                  value={tlFps()}
                  onInput={(e) => setTlFps(Number(e.currentTarget.value))}
                  class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-zinc-100"
                />
              </div>
            </div>
          </div>

          <div class="flex gap-2">
            <button
              type="button"
              onClick={handleSave}
              disabled={saving()}
              class="flex-1 rounded-lg bg-emerald-500 px-3 py-2 text-xs font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
            >
              {saving() ? "Saving..." : "Apply Settings"}
            </button>
            <button
              type="button"
              onClick={handleRestart}
              class="rounded-lg border border-zinc-700 bg-zinc-800 px-3 py-2 text-xs text-zinc-200 hover:bg-zinc-700"
            >
              Restart Stream
            </button>
          </div>

          <div class="space-y-2 border-t border-zinc-800 pt-4">
            <p class="text-xs font-semibold text-zinc-300">Device Provisioning & Danger Zone</p>
            <button
              type="button"
              onClick={handleRotateToken}
              class="w-full rounded-lg border border-amber-700/60 bg-amber-950/40 px-3 py-2 text-xs text-amber-200 hover:bg-amber-950/70"
            >
              Rotate Edge Bearer Token
            </button>
            <Show when={rotatedToken()}>
              {(tok) => (
                <pre class="overflow-x-auto rounded-lg border border-zinc-700 bg-zinc-950 p-2.5 font-mono text-[11px] text-emerald-300">
                  {tok()}
                </pre>
              )}
            </Show>
            <button
              type="button"
              onClick={handleDelete}
              class="w-full rounded-lg border border-rose-800/70 bg-rose-950/40 px-3 py-2 text-xs text-rose-200 hover:bg-rose-950/70"
            >
              Delete Camera
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}
