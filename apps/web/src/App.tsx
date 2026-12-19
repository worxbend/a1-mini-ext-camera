import { createEffect, createMemo, createSignal } from "solid-js";
import { For, Show } from "@solidjs/web";
import { api } from "./lib/api";
import { LoginView } from "./components/LoginView";
import { VideoViewport } from "./components/VideoViewport";
import { CameraSettingsDrawer } from "./components/CameraSettingsDrawer";
import { AddCameraModal } from "./components/AddCameraModal";
import { MediaGallery } from "./components/MediaGallery";
import { AlertsView } from "./components/AlertsView";
import type {
  AuthUser,
  BackendInfo,
  BrowserEvent,
  Camera,
  CameraRuntime,
  PiTelemetry,
  PrinterState,
} from "./types/protocol";

type Tab = "live" | "gallery" | "alerts";

export function App() {
  const [info, setInfo] = createSignal<BackendInfo | null>(null);
  const [user, setUser] = createSignal<AuthUser | null>(null);
  const [authChecked, setAuthChecked] = createSignal(false);
  const [tab, setTab] = createSignal<Tab>("live");

  const [cameras, setCameras] = createSignal<Camera[]>([]);
  const [activeCamId, setActiveCamId] = createSignal<string>("");
  const [showAddModal, setShowAddModal] = createSignal(false);
  const [showSettings, setShowSettings] = createSignal(false);
  const [toast, setToast] = createSignal<string | null>(null);

  let toastTimer: number | null = null;
  const pushToast = (msg: string) => {
    setToast(msg);
    if (toastTimer !== null) window.clearTimeout(toastTimer);
    toastTimer = window.setTimeout(() => setToast(null), 4000);
  };

  // Bootstrap info + existing session cookie
  createEffect(
    () => true,
    () => {
      api.getInfo().then(setInfo).catch(() => {});
      api
        .getMe()
        .then((res) => setUser(res.user))
        .catch(() => setUser(null))
        .finally(() => setAuthChecked(true));
    },
  );

  // Load cameras & maintain reconnecting /ws/v1/events once authenticated
  createEffect(
    () => user()?.id ?? null,
    (uid) => {
      if (!uid) {
        setCameras([]);
        setActiveCamId("");
        return;
      }

      api
        .listCameras()
        .then((res) => {
          setCameras(res.cameras);
          if (res.cameras.length > 0 && !activeCamId()) {
            setActiveCamId(res.cameras[0].id);
          }
        })
        .catch(() => {});

      let closed = false;
      let ws: WebSocket | null = null;
      let retryTimer: number | null = null;

      const connectWS = () => {
        if (closed) return;
        const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
        ws = new WebSocket(`${proto}//${window.location.host}/ws/v1/events`);

        ws.onmessage = (ev) => {
          try {
            const msg = JSON.parse(String(ev.data)) as BrowserEvent;
            if (!msg.camera_id) return;

            if (msg.type === "camera_status" && msg.payload) {
              const rt = msg.payload as CameraRuntime;
              setCameras((prev) => prev.map((c) => (c.id === msg.camera_id ? { ...c, runtime: rt } : c)));
            } else if (msg.type === "telemetry" && msg.payload) {
              const tel = msg.payload as PiTelemetry;
              setCameras((prev) =>
                prev.map((c) => (c.id === msg.camera_id ? { ...c, runtime: { ...c.runtime, telemetry: tel } } : c)),
              );
            } else if (msg.type === "printer_state" && msg.payload) {
              const pr = msg.payload as PrinterState;
              setCameras((prev) =>
                prev.map((c) => (c.id === msg.camera_id ? { ...c, runtime: { ...c.runtime, printer: pr } } : c)),
              );
            } else if (msg.type === "alert" && msg.payload && typeof msg.payload === "object" && "message" in msg.payload) {
              pushToast(String((msg.payload as { message: string }).message));
            }
          } catch {
            // ignore malformed frames
          }
        };

        ws.onclose = () => {
          if (!closed) {
            retryTimer = window.setTimeout(connectWS, 3000);
          }
        };
      };

      connectWS();
      return () => {
        closed = true;
        if (retryTimer !== null) window.clearTimeout(retryTimer);
        ws?.close();
      };
    },
  );

  const activeCamera = createMemo(() => cameras().find((c) => c.id === activeCamId()) ?? cameras()[0] ?? null);

  const handleLogout = async () => {
    await api.logout().catch(() => {});
    setUser(null);
  };

  return (
    <Show
      when={authChecked()}
      fallback={
        <div class="min-h-screen flex items-center justify-center bg-zinc-950 text-xs text-zinc-400">
          Loading studio monitor...
        </div>
      }
    >
      <Show when={user()} fallback={<LoginView info={info()} onLoggedIn={(u) => setUser(u)} />}>
        {(u) => (
          <div class="min-h-screen flex flex-col bg-zinc-950 text-zinc-100">
            <header class="border-b border-zinc-800/80 bg-zinc-900/70 backdrop-blur">
              <div class="mx-auto flex max-w-7xl flex-wrap items-center justify-between gap-3 px-5 py-3">
                <div class="flex items-center gap-4">
                  <div class="flex items-center gap-2.5">
                    <span class="h-2.5 w-2.5 rounded-full bg-emerald-400 shadow-[0_0_10px_rgba(52,211,153,0.7)]" />
                    <span class="text-sm font-semibold tracking-tight">A1 Mini Cam</span>
                  </div>

                  <nav class="flex items-center gap-1 text-xs">
                    {(["live", "gallery", "alerts"] as const).map((t) => (
                      <button
                        type="button"
                        onClick={() => setTab(t)}
                        class={`rounded-lg px-3 py-1.5 font-medium capitalize transition ${
                          tab() === t ? "bg-zinc-800 text-zinc-100" : "text-zinc-400 hover:text-zinc-200"
                        }`}
                      >
                        {t === "live" ? "Live Monitor" : t === "gallery" ? "Media Gallery" : "Alerts"}
                      </button>
                    ))}
                  </nav>
                </div>

                <div class="flex items-center gap-2 text-xs">
                  <Show when={cameras().length > 0}>
                    <select
                      value={activeCamera()?.id ?? ""}
                      onChange={(e) => setActiveCamId(e.currentTarget.value)}
                      class="rounded-lg border border-zinc-700 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-200"
                    >
                      <For each={cameras()}>
                        {(cam) => (
                          <option value={cam.id}>
                            {cam.runtime.online ? "● " : "○ "}
                            {cam.name}
                          </option>
                        )}
                      </For>
                    </select>
                  </Show>
                  <button
                    type="button"
                    onClick={() => setShowAddModal(true)}
                    class="rounded-lg bg-emerald-500 px-3 py-1.5 font-semibold text-zinc-950 hover:bg-emerald-400"
                  >
                    + Camera
                  </button>
                  <button
                    type="button"
                    onClick={handleLogout}
                    class="rounded-lg border border-zinc-700 bg-zinc-800 px-3 py-1.5 text-zinc-300 hover:bg-zinc-700"
                  >
                    {u().username} · Logout
                  </button>
                </div>
              </div>
            </header>

            <main class="mx-auto w-full max-w-7xl flex-1 px-5 py-6">
              <Show when={tab() === "live"}>
                <Show
                  when={activeCamera()}
                  fallback={
                    <div class="rounded-2xl border border-zinc-800 bg-zinc-900/40 p-12 text-center">
                      <p class="text-sm font-medium text-zinc-200">No cameras enrolled yet</p>
                      <p class="mt-1 text-xs text-zinc-400">
                        Click "+ Camera" to generate a Pi Zero 2 W bearer token and edge.yaml config.
                      </p>
                      <button
                        type="button"
                        onClick={() => setShowAddModal(true)}
                        class="mt-4 rounded-lg bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-emerald-400"
                      >
                        Enroll First Camera
                      </button>
                    </div>
                  }
                >
                  {(cam) => (
                    <VideoViewport
                      camera={cam()}
                      onCameraUpdated={(updated) =>
                        setCameras((prev) => prev.map((c) => (c.id === updated.id ? updated : c)))
                      }
                      onOpenSettings={() => setShowSettings(true)}
                      onToast={pushToast}
                    />
                  )}
                </Show>
              </Show>

              <Show when={tab() === "gallery"}>
                <MediaGallery cameraId={activeCamera()?.id} onToast={pushToast} />
              </Show>

              <Show when={tab() === "alerts"}>
                <AlertsView onToast={pushToast} />
              </Show>
            </main>

            <Show when={showAddModal()}>
              <AddCameraModal
                onClose={() => setShowAddModal(false)}
                onCreated={(cam) => {
                  setCameras((prev) => [...prev, cam]);
                  setActiveCamId(cam.id);
                }}
              />
            </Show>

            <Show when={showSettings() && activeCamera()}>
              {(cam) => (
                <CameraSettingsDrawer
                  camera={cam()}
                  onClose={() => setShowSettings(false)}
                  onUpdated={(updated) =>
                    setCameras((prev) => prev.map((c) => (c.id === updated.id ? updated : c)))
                  }
                  onDeleted={(id) => {
                    setCameras((prev) => prev.filter((c) => c.id !== id));
                    setActiveCamId("");
                  }}
                  onToast={pushToast}
                />
              )}
            </Show>

            <Show when={toast()}>
              {(msg) => (
                <div class="fixed bottom-4 right-4 z-50 rounded-xl border border-zinc-700 bg-zinc-900 px-4 py-2.5 text-xs text-zinc-100 shadow-2xl">
                  {msg()}
                </div>
              )}
            </Show>
          </div>
        )}
      </Show>
    </Show>
  );
}
