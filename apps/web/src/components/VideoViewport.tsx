import { createEffect, createMemo, createSignal, onSettled, untrack } from "solid-js";
import { Show } from "@solidjs/web";
import { api } from "../lib/api";
import {
  attachStreamPlayer,
  type PlaybackTransport,
  type PlayerStats,
  type StreamPlayerHandle,
} from "../lib/player";
import type { Camera } from "../types/protocol";

function formatUptime(sec: number): string {
  const h = Math.floor(sec / 3600);
  const m = Math.floor((sec % 3600) / 60);
  return h > 0 ? `${h}h ${m}m` : `${m}m`;
}

function isEditableTarget(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  const tag = target.tagName;
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return true;
  if (target.isContentEditable) return true;
  return Boolean(target.closest("input, textarea, select, [contenteditable='true']"));
}

function formatDiagnostics(s: PlayerStats): string | null {
  const parts: string[] = [];
  if (s.width && s.height) parts.push(`${s.width}×${s.height}`);
  if (s.bitrateKbps !== null) parts.push(`${s.bitrateKbps} kbps`);
  if (s.fps !== null) parts.push(`${s.fps} fps`);
  if (s.rttMs !== null) parts.push(`${s.rttMs} ms`);
  if (s.packetLossPct !== null) parts.push(`${s.packetLossPct.toFixed(1)}% loss`);
  return parts.length > 0 ? parts.join(" · ") : null;
}

export function VideoViewport(props: {
  camera: Camera;
  compact?: boolean;
  onFocus?: () => void;
  onCameraUpdated: (cam: Camera) => void;
  onOpenSettings: () => void;
  onToast: (msg: string) => void;
}) {
  const [transport, setTransport] = createSignal<PlaybackTransport>("connecting");
  const [transportErr, setTransportErr] = createSignal<string | null>(null);
  const [stats, setStats] = createSignal<PlayerStats | null>(null);
  const [showHud, setShowHud] = createSignal(true);
  const [busySnap, setBusySnap] = createSignal(false);
  const [busyRec, setBusyRec] = createSignal(false);
  const [busyTimelapse, setBusyTimelapse] = createSignal(false);
  const [reconnectSeq, setReconnectSeq] = createSignal(0);
  const [isFullscreen, setIsFullscreen] = createSignal(false);

  let videoEl: HTMLVideoElement | undefined;
  let containerEl: HTMLDivElement | undefined;

  // Memoize primitive inputs so 1 Hz telemetry/printer updates never re-trigger watch lease or WebRTC teardown.
  const camId = createMemo(() => props.camera.id);
  const isOnline = createMemo(() => props.camera.runtime.online);
  const activeTimelapse = createMemo(() => {
    const tl = props.camera.runtime.active_timelapse;
    return tl && tl.active ? tl : null;
  });
  const watchKey = createMemo(() => (isOnline() ? `${camId()}:${reconnectSeq()}` : null));

  createEffect(
    () => watchKey(),
    (key) => {
      if (!key) {
        setTransport("connecting");
        setTransportErr(null);
        setStats(null);
        return;
      }

      const id = untrack(() => camId());
      let stopped = false;
      let viewerId = "";
      let renewTimer: number | null = null;
      let handle: StreamPlayerHandle | null = null;

      setTransport("connecting");
      setTransportErr(null);
      setStats(null);

      const startWatch = async () => {
        try {
          const res = await api.watchStart(id);
          if (stopped) {
            api.watchStop(id, res.viewer_id).catch(() => {});
            return;
          }
          viewerId = res.viewer_id;

          if (videoEl) {
            handle = attachStreamPlayer(videoEl, {
              whepUrl: res.whep_url,
              hlsUrl: res.hls_url,
              token: res.playback_token,
              getStreamStatus: () => untrack(() => props.camera.runtime.stream_status),
              onTransport: (t, detail) => {
                setTransport(t);
                setTransportErr(detail ?? null);
              },
              onStats: (nextStats) => setStats(nextStats),
            });
          }

          renewTimer = window.setInterval(() => {
            if (!stopped && viewerId) {
              api
                .watchStart(id, viewerId)
                .then((renewed) => {
                  if (!stopped && handle) {
                    handle.updateCredentials({
                      token: renewed.playback_token,
                      hlsUrl: renewed.hls_url,
                    });
                  }
                })
                .catch(() => {});
            }
          }, 25000);
        } catch (err) {
          if (!stopped) {
            setTransport("error");
            setTransportErr(err instanceof Error ? err.message : "Failed to wake camera");
          }
        }
      };

      const onPageHide = () => {
        if (viewerId) {
          fetch(`/api/v1/cameras/${encodeURIComponent(id)}/watch?viewer_id=${encodeURIComponent(viewerId)}`, {
            method: "DELETE",
            credentials: "same-origin",
            keepalive: true,
          }).catch(() => {});
        }
      };
      window.addEventListener("pagehide", onPageHide);
      void startWatch();

      return () => {
        stopped = true;
        window.removeEventListener("pagehide", onPageHide);
        if (renewTimer !== null) window.clearInterval(renewTimer);
        handle?.stop();
        setStats(null);
        if (viewerId) {
          api.watchStop(id, viewerId).catch(() => {});
        }
      };
    },
  );

  const displayRotateClass = () => {
    const deg = props.camera.controls.rotation_deg;
    if (deg === 90) return "rotate-90";
    if (deg === 270) return "-rotate-90";
    return "";
  };

  const handleSnapshot = async () => {
    if (busySnap() || !props.camera.runtime.online) return;
    setBusySnap(true);
    try {
      const res = await api.captureSnapshot(props.camera.id);
      props.onToast("Snapshot captured to Oracle Object Storage");
      const a = document.createElement("a");
      a.href = `${res.file_url}?download=1`;
      a.download = `${props.camera.slug}-${res.item.id}.jpg`;
      a.click();
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Snapshot failed");
    } finally {
      setBusySnap(false);
    }
  };

  const handleToggleRecording = async () => {
    if (busyRec() || !props.camera.runtime.online) return;
    setBusyRec(true);
    try {
      const next = !props.camera.runtime.recording;
      await api.setRecording(props.camera.id, next);
      props.onToast(next ? "Clip recording started" : "Clip recording stopped — uploading to Object Storage");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Recording toggle failed");
    } finally {
      setBusyRec(false);
    }
  };

  const handleToggleTimelapse = async () => {
    if (busyTimelapse()) return;
    const active = activeTimelapse();
    if (!active && !props.camera.runtime.online) return;
    setBusyTimelapse(true);
    try {
      if (active) {
        const res = await api.stopTimelapse(props.camera.id, { discard: false });
        props.onToast(
          res.item
            ? `Timelapse assembled (${res.item.title})`
            : "Timelapse stopped and assembling in background",
        );
      } else {
        await api.startTimelapse(props.camera.id, {
          trigger_mode: props.camera.timelapse_config.trigger_mode || "interval",
          interval_sec: props.camera.timelapse_config.interval_sec,
          output_fps: props.camera.timelapse_config.output_fps,
        });
        props.onToast("Manual timelapse started");
      }
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Timelapse action failed");
    } finally {
      setBusyTimelapse(false);
    }
  };

  const handleToggleMode = async () => {
    const nextMode = props.camera.mode === "always_on" ? "on_demand" : "always_on";
    try {
      const res = await api.updateControls(props.camera.id, { mode: nextMode });
      props.onCameraUpdated(res.camera);
      props.onToast(nextMode === "always_on" ? "24/7 mode enabled" : "On-demand mode enabled");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Failed to update mode");
    }
  };

  const handleReconnect = () => {
    if (!props.camera.runtime.online) return;
    setReconnectSeq((n) => n + 1);
  };

  const handleFullscreen = async () => {
    try {
      if (document.fullscreenElement) {
        await document.exitFullscreen();
      } else if (containerEl && typeof containerEl.requestFullscreen === "function") {
        await containerEl.requestFullscreen();
      } else if (videoEl && typeof videoEl.requestFullscreen === "function") {
        await videoEl.requestFullscreen();
      }
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Fullscreen not available");
    }
  };

  const handlePiP = async () => {
    if (!videoEl) return;
    try {
      if (document.pictureInPictureElement) {
        await document.exitPictureInPicture();
      } else if (typeof videoEl.requestPictureInPicture === "function") {
        await videoEl.requestPictureInPicture();
      } else {
        props.onToast("Picture-in-Picture is not supported in this browser");
      }
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Picture-in-Picture failed");
    }
  };

  onSettled(() => {
    const onFullscreenChange = () => {
      setIsFullscreen(Boolean(document.fullscreenElement));
    };
    document.addEventListener("fullscreenchange", onFullscreenChange);

    const onKeyDown = (e: KeyboardEvent) => {
      if (props.compact) return;
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      if (isEditableTarget(e.target) || isEditableTarget(document.activeElement)) return;

      const key = e.key.toLowerCase();
      if (key === "s") {
        e.preventDefault();
        void handleSnapshot();
      } else if (key === "r") {
        e.preventDefault();
        void handleToggleRecording();
      } else if (key === "h") {
        e.preventDefault();
        setShowHud((v) => !v);
      } else if (key === "f") {
        e.preventDefault();
        void handleFullscreen();
      }
    };
    window.addEventListener("keydown", onKeyDown);

    return () => {
      document.removeEventListener("fullscreenchange", onFullscreenChange);
      window.removeEventListener("keydown", onKeyDown);
    };
  });

  const tempBadgeClass = (tempC: number) => {
    if (tempC >= 80) return "bg-rose-500/25 text-rose-200 border-rose-500/50";
    if (tempC >= 70) return "bg-amber-500/25 text-amber-200 border-amber-500/50";
    return "bg-emerald-500/20 text-emerald-200 border-emerald-500/40";
  };

  const diagText = createMemo(() => {
    const s = stats();
    return s ? formatDiagnostics(s) : null;
  });

  return (
    <section
      ref={containerEl}
      class="flex flex-col overflow-hidden rounded-2xl border border-zinc-800 bg-zinc-900/50"
    >
      <div class="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800 px-4 py-3 text-xs">
        <div class="flex flex-wrap items-center gap-2">
          <span
            class={`h-2.5 w-2.5 rounded-full ${
              props.camera.runtime.online
                ? "bg-emerald-400 shadow-[0_0_8px_rgba(52,211,153,0.8)]"
                : "bg-zinc-600"
            }`}
          />
          <Show
            when={props.compact && props.onFocus}
            fallback={<span class="font-semibold text-zinc-100">{props.camera.name}</span>}
          >
            <button
              type="button"
              onClick={() => props.onFocus?.()}
              class="font-semibold text-zinc-100 hover:text-emerald-300"
              title="Click to focus camera"
            >
              {props.camera.name}
            </button>
          </Show>
          <span class="rounded-full bg-zinc-800 px-2 py-0.5 font-mono text-[11px] uppercase text-zinc-300">
            {props.camera.runtime.online ? transport() : "offline"}
          </span>
          <Show when={props.camera.runtime.recording}>
            <span class="flex items-center gap-1 rounded-full bg-rose-500/20 px-2 py-0.5 text-[11px] font-medium text-rose-300">
              <span class="h-1.5 w-1.5 animate-pulse rounded-full bg-rose-400" />
              REC
            </span>
          </Show>
          <Show when={activeTimelapse()}>
            {(tl) => (
              <span
                data-testid="timelapse-badge"
                class="flex items-center gap-1.5 rounded-full border border-indigo-500/40 bg-indigo-500/20 px-2 py-0.5 font-mono text-[11px] text-indigo-200"
              >
                <span class="h-1.5 w-1.5 animate-pulse rounded-full bg-indigo-400" />
                TL {tl().trigger_mode || "interval"} · {tl().frame_count}f · {tl().output_fps || 24}fps
              </span>
            )}
          </Show>
          <Show when={diagText()}>
            {(line) => (
              <span
                data-testid="webrtc-diagnostics"
                class="rounded-full border border-zinc-700/70 bg-zinc-950/70 px-2 py-0.5 font-mono text-[10px] text-zinc-300"
              >
                {line()}
              </span>
            )}
          </Show>
        </div>

        <div class="flex flex-wrap items-center gap-1.5">
          <Show when={props.compact && props.onFocus}>
            <button
              type="button"
              onClick={() => props.onFocus?.()}
              class="rounded-lg border border-emerald-600/60 bg-emerald-500/15 px-2.5 py-1 text-xs font-medium text-emerald-200 hover:bg-emerald-500/25"
            >
              Focus
            </button>
          </Show>
          <Show when={!props.compact}>
            <button
              type="button"
              onClick={handleSnapshot}
              disabled={busySnap() || !props.camera.runtime.online}
              title="Snapshot (S)"
              class="rounded-lg border border-zinc-700 bg-zinc-800 px-2.5 py-1 text-xs text-zinc-200 hover:bg-zinc-700 disabled:opacity-40"
            >
              {busySnap() ? "Capturing..." : "Snapshot"}
            </button>
            <button
              type="button"
              onClick={handleToggleRecording}
              disabled={busyRec() || !props.camera.runtime.online}
              title="Record Clip (R)"
              class={`rounded-lg border px-2.5 py-1 text-xs transition disabled:opacity-40 ${
                props.camera.runtime.recording
                  ? "border-rose-600 bg-rose-600/20 text-rose-200 hover:bg-rose-600/30"
                  : "border-zinc-700 bg-zinc-800 text-zinc-200 hover:bg-zinc-700"
              }`}
            >
              {props.camera.runtime.recording ? "Stop Rec" : "Record Clip"}
            </button>
            <button
              type="button"
              onClick={handleToggleTimelapse}
              disabled={busyTimelapse() || (!activeTimelapse() && !props.camera.runtime.online)}
              class={`rounded-lg border px-2.5 py-1 text-xs transition disabled:opacity-40 ${
                activeTimelapse()
                  ? "border-indigo-500 bg-indigo-500/20 text-indigo-200 hover:bg-indigo-500/30"
                  : "border-zinc-700 bg-zinc-800 text-zinc-200 hover:bg-zinc-700"
              }`}
            >
              {busyTimelapse()
                ? "Working..."
                : activeTimelapse()
                  ? "Stop & Assemble"
                  : "Start Timelapse"}
            </button>
            <button
              type="button"
              onClick={handleToggleMode}
              class={`rounded-lg border px-2.5 py-1 text-xs transition ${
                props.camera.mode === "always_on"
                  ? "border-emerald-600/70 bg-emerald-500/20 text-emerald-200"
                  : "border-zinc-700 bg-zinc-800 text-zinc-300 hover:bg-zinc-700"
              }`}
            >
              {props.camera.mode === "always_on" ? "24/7 On" : "On-Demand"}
            </button>
            <button
              type="button"
              onClick={() => setShowHud((v) => !v)}
              title="Toggle HUD (H)"
              class="rounded-lg border border-zinc-700 bg-zinc-800 px-2.5 py-1 text-xs text-zinc-300 hover:bg-zinc-700"
            >
              {showHud() ? "Hide HUD" : "Show HUD"}
            </button>
            <button
              type="button"
              onClick={handleReconnect}
              disabled={!props.camera.runtime.online}
              title="Reconnect stream player"
              class="rounded-lg border border-zinc-700 bg-zinc-800 px-2.5 py-1 text-xs text-zinc-300 hover:bg-zinc-700 disabled:opacity-40"
            >
              Reconnect
            </button>
            <button
              type="button"
              onClick={handlePiP}
              disabled={!props.camera.runtime.online}
              title="Picture-in-Picture"
              class="rounded-lg border border-zinc-700 bg-zinc-800 px-2.5 py-1 text-xs text-zinc-300 hover:bg-zinc-700 disabled:opacity-40"
            >
              PiP
            </button>
            <button
              type="button"
              onClick={handleFullscreen}
              title="Fullscreen (F)"
              class="rounded-lg border border-zinc-700 bg-zinc-800 px-2.5 py-1 text-xs text-zinc-300 hover:bg-zinc-700"
            >
              {isFullscreen() ? "Exit FS" : "Fullscreen"}
            </button>
            <button
              type="button"
              onClick={() => props.onOpenSettings()}
              class="rounded-lg border border-zinc-700 bg-zinc-800 px-2.5 py-1 text-xs text-zinc-200 hover:bg-zinc-700"
            >
              Controls
            </button>
          </Show>
        </div>
      </div>

      <div
        class={`relative aspect-video w-full overflow-hidden bg-black ${props.compact && props.onFocus ? "cursor-pointer" : ""}`}
        onClick={() => {
          if (props.compact && props.onFocus) props.onFocus();
        }}
      >
        <video
          ref={videoEl}
          autoplay
          muted
          playsinline
          class={`h-full w-full object-contain transition-transform ${displayRotateClass()}`}
        />

        <Show when={!props.camera.runtime.online}>
          <div class="absolute inset-0 flex items-center justify-center bg-zinc-950/85 p-6 text-center">
            <div class="space-y-1">
              <p class="text-sm font-medium text-zinc-200">Camera Edge Agent Offline</p>
              <p class="text-xs text-zinc-400">
                Waiting for Pi Zero 2 W to connect to <span class="font-mono">/agent/v1/ws</span>
              </p>
            </div>
          </div>
        </Show>

        <Show when={props.camera.runtime.online && transport() === "connecting"}>
          <div class="pointer-events-none absolute inset-0 flex items-center justify-center bg-zinc-950/40">
            <span class="rounded-full border border-zinc-700 bg-zinc-900/90 px-4 py-1.5 text-xs text-zinc-200">
              Waking Pi Zero 2 W hardware H.264 stream...
            </span>
          </div>
        </Show>

        <Show when={transportErr()}>
          {(err) => (
            <div class="absolute bottom-3 right-3 rounded-lg border border-amber-700/60 bg-amber-950/80 px-3 py-1.5 text-xs text-amber-200">
              {err()}
            </div>
          )}
        </Show>

        <Show when={showHud() && props.camera.runtime.telemetry}>
          {(tel) => (
            <div class="pointer-events-none absolute left-3 top-3 flex flex-wrap items-center gap-1.5 text-[11px] backdrop-blur-md">
              <span class={`rounded-md border px-2 py-0.5 font-mono ${tempBadgeClass(tel().cpu_temp_c)}`}>
                Pi {tel().cpu_temp_c.toFixed(1)}°C
              </span>
              <Show when={tel().under_voltage || tel().throttled_now}>
                <span class="rounded-md border border-rose-500/60 bg-rose-600/30 px-2 py-0.5 font-semibold text-rose-100">
                  {tel().under_voltage ? "UNDERVOLT" : "THROTTLED"}
                </span>
              </Show>
              <Show when={tel().wifi_rssi_dbm}>
                <span class="rounded-md border border-zinc-700/70 bg-zinc-950/75 px-2 py-0.5 font-mono text-zinc-200">
                  Wi-Fi {tel().wifi_rssi_dbm} dBm
                </span>
              </Show>
              <Show when={tel().stream_bitrate_kbps}>
                <span class="rounded-md border border-zinc-700/70 bg-zinc-950/75 px-2 py-0.5 font-mono text-zinc-200">
                  {tel().stream_bitrate_kbps} kbps · {tel().stream_fps} fps
                </span>
              </Show>
              <span class="rounded-md border border-zinc-700/70 bg-zinc-950/75 px-2 py-0.5 font-mono text-zinc-400">
                RAM {tel().mem_used_mb}/{tel().mem_total_mb}M · Up {formatUptime(tel().uptime_sec)}
              </span>
            </div>
          )}
        </Show>

        <Show when={showHud() && props.camera.runtime.printer}>
          {(pr) => (
            <div class="pointer-events-none absolute bottom-3 left-3 max-w-md rounded-xl border border-zinc-700/70 bg-zinc-950/80 px-3.5 py-2.5 text-xs backdrop-blur-md">
              <div class="flex items-center justify-between gap-4">
                <span class="font-semibold text-emerald-300">A1 mini · {pr().gcode_state || "IDLE"}</span>
                <Show when={pr().total_layer_num > 0}>
                  <span class="font-mono text-zinc-200">
                    Layer {pr().layer_num}/{pr().total_layer_num} ({pr().progress_pct}%)
                  </span>
                </Show>
              </div>
              <Show when={pr().subtask_name}>
                <p class="mt-0.5 truncate text-[11px] text-zinc-400">{pr().subtask_name}</p>
              </Show>
              <div class="mt-1.5 flex items-center gap-3 font-mono text-[11px] text-zinc-300">
                <span>
                  Nozzle {pr().nozzle_temp_c.toFixed(0)}/{pr().nozzle_target_c.toFixed(0)}°C
                </span>
                <span>
                  Bed {pr().bed_temp_c.toFixed(0)}/{pr().bed_target_c.toFixed(0)}°C
                </span>
                <Show when={pr().remaining_min > 0}>
                  <span class="text-zinc-400">ETA {pr().remaining_min}m</span>
                </Show>
              </div>
              <Show when={pr().progress_pct > 0}>
                <div class="mt-1.5 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                  <div class="h-full bg-emerald-400 transition-all" style={{ width: `${pr().progress_pct}%` }} />
                </div>
              </Show>
            </div>
          )}
        </Show>
      </div>
    </section>
  );
}
