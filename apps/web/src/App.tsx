import { createEffect, createSignal } from "solid-js";
import { Show } from "@solidjs/web";
import type { BackendInfo } from "./types/protocol";

export function App() {
  const [info, setInfo] = createSignal<BackendInfo | null>(null);
  const [statusError, setStatusError] = createSignal<string | null>(null);
  const [refreshNonce, setRefreshNonce] = createSignal(0);

  createEffect(
    () => refreshNonce(),
    () => {
      const ctrl = new AbortController();
      setStatusError(null);

      fetch("/api/v1/info", { signal: ctrl.signal })
        .then(async (res) => {
          if (!res.ok) {
            throw new Error(`HTTP ${res.status}`);
          }
          return (await res.json()) as BackendInfo;
        })
        .then((data) => setInfo(data))
        .catch((err: unknown) => {
          if (err instanceof DOMException && err.name === "AbortError") return;
          setInfo(null);
          setStatusError(err instanceof Error ? err.message : "backend unreachable");
        });

      return () => ctrl.abort();
    },
  );

  return (
    <div class="min-h-screen flex flex-col bg-zinc-950 text-zinc-100">
      <header class="border-b border-zinc-800/80 bg-zinc-900/60 backdrop-blur">
        <div class="mx-auto flex max-w-6xl items-center justify-between px-6 py-4">
          <div class="flex items-center gap-3">
            <span class="inline-flex h-2.5 w-2.5 rounded-full bg-emerald-400 shadow-[0_0_10px_rgba(52,211,153,0.7)]" />
            <div>
              <h1 class="text-base font-semibold tracking-tight">A1 Mini External Camera</h1>
              <p class="text-xs text-zinc-400">Pi Zero 2 W · MediaMTX SRT/WebRTC · SolidJS v2</p>
            </div>
          </div>

          <button
            type="button"
            class="rounded-lg border border-zinc-700 bg-zinc-800 px-3 py-1.5 text-xs font-medium text-zinc-200 transition hover:bg-zinc-700"
            onClick={() => setRefreshNonce((n) => n + 1)}
          >
            Check Backend
          </button>
        </div>
      </header>

      <main class="mx-auto grid w-full max-w-6xl flex-1 gap-6 px-6 py-8 lg:grid-cols-[1fr_320px]">
        <section class="flex flex-col overflow-hidden rounded-2xl border border-zinc-800 bg-zinc-900/50">
          <div class="flex items-center justify-between border-b border-zinc-800 px-4 py-3 text-xs text-zinc-400">
            <span class="font-medium text-zinc-200">Live Viewport (Phase 1 WebRTC/WHEP + LL-HLS)</span>
            <span class="rounded-full bg-zinc-800 px-2.5 py-0.5 text-[11px] text-zinc-300">On-Demand Idle</span>
          </div>
          <div class="flex aspect-video items-center justify-center bg-gradient-to-br from-zinc-950 via-zinc-900 to-zinc-950 p-6 text-center">
            <div class="max-w-md space-y-2">
              <p class="text-sm font-medium text-zinc-200">Monorepo Scaffold Initialized</p>
              <p class="text-xs leading-relaxed text-zinc-400">
                Phase 1 will wire Argon2id owner login, MediaMTX webhook authorization, on-demand Pi SRT wake-up, and
                sub-second WHEP video playback here.
              </p>
            </div>
          </div>
        </section>

        <aside class="space-y-4">
          <div class="rounded-2xl border border-zinc-800 bg-zinc-900/50 p-4">
            <h2 class="text-xs font-semibold uppercase tracking-wider text-zinc-400">OCI Backend Status</h2>
            <div class="mt-3 text-sm">
              <Show
                when={info()}
                fallback={
                  <p class="text-xs text-amber-300">
                    {statusError() ? `Offline (${statusError()})` : "Connecting to /api/v1/info..."}
                  </p>
                }
              >
                {(data) => (
                  <dl class="space-y-2 text-xs">
                    <div class="flex justify-between">
                      <dt class="text-zinc-400">Service</dt>
                      <dd class="font-mono text-emerald-400">{data().service}</dd>
                    </div>
                    <div class="flex justify-between">
                      <dt class="text-zinc-400">Version</dt>
                      <dd class="font-mono text-zinc-200">{data().version}</dd>
                    </div>
                    <div class="flex justify-between">
                      <dt class="text-zinc-400">Storage</dt>
                      <dd class="font-mono uppercase text-zinc-200">{data().storage_driver}</dd>
                    </div>
                    <div class="flex justify-between">
                      <dt class="text-zinc-400">Ingest</dt>
                      <dd class="font-mono uppercase text-zinc-200">{data().ingest_protocol}</dd>
                    </div>
                    <div class="flex justify-between">
                      <dt class="text-zinc-400">Default Profile</dt>
                      <dd class="font-mono text-zinc-200">
                        {data().default_profile.width}x{data().default_profile.height}@{data().default_profile.fps}fps
                      </dd>
                    </div>
                    <div class="flex justify-between">
                      <dt class="text-zinc-400">Bambu MQTT</dt>
                      <dd class="font-mono text-zinc-200">{data().bambu_mqtt_mode}</dd>
                    </div>
                  </dl>
                )}
              </Show>
            </div>
          </div>

          <div class="rounded-2xl border border-zinc-800 bg-zinc-900/50 p-4">
            <h2 class="text-xs font-semibold uppercase tracking-wider text-zinc-400">Planned Panels</h2>
            <ul class="mt-3 space-y-2 text-xs text-zinc-400">
              <li>• Multi-camera switcher & enrollment tokens</li>
              <li>• Pi Zero 2 W CPU temp, throttle & Wi-Fi RSSI HUD</li>
              <li>• Bambu Lab A1 mini read-only print overlay</li>
              <li>• Snapshots, H.264 clips & hybrid timelapse gallery</li>
              <li>• Telegram / Discord / Webhook alert settings</li>
            </ul>
          </div>
        </aside>
      </main>
    </div>
  );
}
