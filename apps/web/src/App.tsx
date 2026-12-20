import { createEffect, createMemo, createSignal, createStore, onSettled, reconcile } from "solid-js";
import { For, Show } from "@solidjs/web";
import { ApiError, api, setUnauthorizedHandler } from "./lib/api";
import { LoginView } from "./components/LoginView";
import { VideoViewport } from "./components/VideoViewport";
import { CameraSettingsDrawer } from "./components/CameraSettingsDrawer";
import { AddCameraModal } from "./components/AddCameraModal";
import { MediaGallery } from "./components/MediaGallery";
import { AlertsView } from "./components/AlertsView";
import { ChangePasswordModal } from "./components/ChangePasswordModal";
import type { AuthUser, BackendInfo, BrowserEvent, Camera } from "./types/protocol";

type Tab = "live" | "gallery" | "alerts";
type LiveViewMode = "single" | "grid";

const WS_INITIAL_BACKOFF_MS = 1000;
const WS_MAX_BACKOFF_MS = 30000;

function normalizeCamera(cam: Camera): Camera {
  return {
    ...cam,
    runtime: {
      ...cam.runtime,
      stream_error: cam.runtime.stream_error ?? undefined,
      active_timelapse: cam.runtime.active_timelapse ?? null,
    },
  };
}

export function App() {
  const [info, setInfo] = createSignal<BackendInfo | null>(null);
  const [user, setUser] = createSignal<AuthUser | null>(null);
  const [authChecked, setAuthChecked] = createSignal(false);
  const [tab, setTab] = createSignal<Tab>("live");
  const [viewMode, setViewMode] = createSignal<LiveViewMode>("single");

  const [camStore, setCamStore] = createStore<{ cameras: Camera[] }>({ cameras: [] });
  const [activeCamId, setActiveCamId] = createSignal<string>("");
  const [mediaVersion, setMediaVersion] = createSignal(0);
  const [alertVersion, setAlertVersion] = createSignal(0);

  const [showAddModal, setShowAddModal] = createSignal(false);
  const [showSettings, setShowSettings] = createSignal(false);
  const [showPasswordModal, setShowPasswordModal] = createSignal(false);
  const [showUserMenu, setShowUserMenu] = createSignal(false);
  const [toast, setToast] = createSignal<string | null>(null);

  let userMenuEl: HTMLDivElement | undefined;
  let toastTimer: number | null = null;
  const pushToast = (msg: string) => {
    setToast(msg);
    if (toastTimer !== null) window.clearTimeout(toastTimer);
    toastTimer = window.setTimeout(() => {
      toastTimer = null;
      setToast(null);
    }, 4000);
  };

  const resetToLoggedOut = () => {
    setShowUserMenu(false);
    setShowAddModal(false);
    setShowSettings(false);
    setShowPasswordModal(false);
    setUser(null);
  };

  // Bootstrap info + existing session cookie, wire centralized 401 handler, clean up on unmount
  onSettled(() => {
    setUnauthorizedHandler(() => {
      resetToLoggedOut();
    });

    api.getInfo().then(setInfo).catch(() => {});
    api
      .getMe()
      .then((res) => setUser(res.user))
      .catch(() => setUser(null))
      .finally(() => setAuthChecked(true));

    return () => {
      setUnauthorizedHandler(null);
      if (toastTimer !== null) {
        window.clearTimeout(toastTimer);
        toastTimer = null;
      }
    };
  });

  // Escape & click-outside dismissal for header user menu
  createEffect(
    () => showUserMenu(),
    (open) => {
      if (!open) return;
      const onKeyDown = (e: KeyboardEvent) => {
        if (e.key === "Escape") {
          setShowUserMenu(false);
        }
      };
      const onPointerDown = (e: MouseEvent) => {
        if (userMenuEl && !userMenuEl.contains(e.target as Node)) {
          setShowUserMenu(false);
        }
      };
      window.addEventListener("keydown", onKeyDown);
      document.addEventListener("mousedown", onPointerDown);
      return () => {
        window.removeEventListener("keydown", onKeyDown);
        document.removeEventListener("mousedown", onPointerDown);
      };
    },
  );

  const userId = createMemo(() => user()?.id ?? null);

  // Load cameras & maintain reconnecting /ws/v1/events once authenticated
  createEffect(
    () => userId(),
    (uid) => {
      if (!uid) {
        setCamStore((s) => {
          s.cameras = [];
        });
        setActiveCamId("");
        setViewMode("single");
        return;
      }

      let closed = false;
      let ws: WebSocket | null = null;
      let retryTimer: number | null = null;
      let backoffMs = WS_INITIAL_BACKOFF_MS;
      let shouldResyncOnOpen = false;

      const syncCameras = () => {
        api
          .listCameras()
          .then((res) => {
            if (closed) return;
            const normalized = res.cameras.map(normalizeCamera);
            setCamStore((s) => {
              reconcile(normalized, "id")(s.cameras);
            });
            if (normalized.length > 0 && !normalized.some((c) => c.id === activeCamId())) {
              setActiveCamId(normalized[0].id);
            } else if (normalized.length === 0) {
              setActiveCamId("");
            }
          })
          .catch(() => {});
      };

      syncCameras();

      const handleEvent = (msg: BrowserEvent) => {
        if (msg.type === "alert") {
          setAlertVersion((n) => n + 1);
          if (msg.payload?.message) {
            pushToast(msg.payload.message);
          }
          return;
        }

        if (msg.type === "media_created" || msg.type === "media_deleted") {
          setMediaVersion((n) => n + 1);
          return;
        }

        if (!msg.camera_id) return;

        if (msg.type === "camera_status" && msg.payload) {
          const rt = msg.payload;
          setCamStore((s) => {
            const cam = s.cameras.find((c) => c.id === msg.camera_id);
            if (!cam) return;
            cam.runtime.online = rt.online;
            cam.runtime.stream_status = rt.stream_status;
            cam.runtime.stream_error = rt.stream_error;
            cam.runtime.recording = rt.recording;
            cam.runtime.viewer_count = rt.viewer_count;
            cam.runtime.hello = rt.hello;
            if (rt.telemetry !== undefined) cam.runtime.telemetry = rt.telemetry;
            if (rt.printer !== undefined) cam.runtime.printer = rt.printer;
            if (rt.active_timelapse !== undefined) {
              cam.runtime.active_timelapse = rt.active_timelapse;
            }
            cam.runtime.updated_at = rt.updated_at;
          });
        } else if (msg.type === "telemetry" && msg.payload) {
          const tel = msg.payload;
          setCamStore((s) => {
            const cam = s.cameras.find((c) => c.id === msg.camera_id);
            if (cam) cam.runtime.telemetry = tel;
          });
        } else if (msg.type === "printer_state" && msg.payload) {
          const pr = msg.payload;
          setCamStore((s) => {
            const cam = s.cameras.find((c) => c.id === msg.camera_id);
            if (cam) cam.runtime.printer = pr;
          });
        } else if (msg.type === "timelapse_status" && msg.payload) {
          const tl = msg.payload;
          setCamStore((s) => {
            const cam = s.cameras.find((c) => c.id === msg.camera_id);
            if (cam) cam.runtime.active_timelapse = tl.active ? tl : null;
          });
        }
      };

      const scheduleReconnect = () => {
        if (closed || retryTimer !== null) return;
        const delay = backoffMs;
        backoffMs = Math.min(WS_MAX_BACKOFF_MS, backoffMs * 2);
        retryTimer = window.setTimeout(() => {
          retryTimer = null;
          if (closed) return;
          api
            .getMe()
            .then((res) => {
              if (closed) return;
              if (!res.user) {
                resetToLoggedOut();
                return;
              }
              connectWS();
            })
            .catch((err) => {
              if (closed) return;
              if (err instanceof ApiError && err.status === 401) {
                resetToLoggedOut();
                return;
              }
              scheduleReconnect();
            });
        }, delay);
      };

      const connectWS = () => {
        if (closed) return;
        const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
        const socket = new WebSocket(`${proto}//${window.location.host}/ws/v1/events`);
        ws = socket;

        socket.onopen = () => {
          if (closed || ws !== socket) return;
          backoffMs = WS_INITIAL_BACKOFF_MS;
          if (shouldResyncOnOpen) {
            shouldResyncOnOpen = false;
            syncCameras();
            setMediaVersion((n) => n + 1);
            setAlertVersion((n) => n + 1);
          }
        };

        socket.onmessage = (ev) => {
          try {
            const msg = JSON.parse(String(ev.data)) as BrowserEvent;
            handleEvent(msg);
          } catch {
            // ignore malformed frames
          }
        };

        socket.onclose = () => {
          if (closed || ws !== socket) return;
          shouldResyncOnOpen = true;
          scheduleReconnect();
        };
      };

      connectWS();
      return () => {
        closed = true;
        if (retryTimer !== null) {
          window.clearTimeout(retryTimer);
          retryTimer = null;
        }
        ws?.close();
      };
    },
  );

  const activeCamera = createMemo(
    () => camStore.cameras.find((c) => c.id === activeCamId()) ?? camStore.cameras[0] ?? null,
  );
  const effectiveViewMode = createMemo<LiveViewMode>(() =>
    camStore.cameras.length > 1 ? viewMode() : "single",
  );

  const updateCameraInStore = (updated: Camera) => {
    const normalized = normalizeCamera(updated);
    setCamStore((s) => {
      const idx = s.cameras.findIndex((c) => c.id === normalized.id);
      if (idx >= 0) {
        reconcile(normalized)(s.cameras[idx]);
      }
    });
  };

  const handleLogout = async () => {
    setShowUserMenu(false);
    await api.logout().catch(() => {});
    resetToLoggedOut();
  };

  return (
    <Show
      when={authChecked()}
      fallback={
        <div class="flex min-h-screen items-center justify-center bg-zinc-950 text-xs text-zinc-400">
          Loading studio monitor...
        </div>
      }
    >
      <Show when={user()} fallback={<LoginView info={info()} onLoggedIn={(u) => setUser(u)} />}>
        {(u) => (
          <div class="flex min-h-screen flex-col bg-zinc-950 text-zinc-100">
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
                  <Show when={tab() === "live" && camStore.cameras.length > 1}>
                    <div class="inline-flex overflow-hidden rounded-lg border border-zinc-700 bg-zinc-950">
                      <button
                        type="button"
                        onClick={() => setViewMode("single")}
                        class={`px-2.5 py-1.5 font-medium transition ${
                          effectiveViewMode() === "single"
                            ? "bg-zinc-800 text-zinc-100"
                            : "text-zinc-400 hover:text-zinc-200"
                        }`}
                      >
                        Single
                      </button>
                      <button
                        type="button"
                        onClick={() => setViewMode("grid")}
                        class={`px-2.5 py-1.5 font-medium transition ${
                          effectiveViewMode() === "grid"
                            ? "bg-zinc-800 text-zinc-100"
                            : "text-zinc-400 hover:text-zinc-200"
                        }`}
                      >
                        Grid ({camStore.cameras.length})
                      </button>
                    </div>
                  </Show>

                  <Show when={camStore.cameras.length > 0}>
                    <select
                      aria-label="Active camera"
                      value={activeCamera()?.id ?? ""}
                      onChange={(e) => setActiveCamId(e.currentTarget.value)}
                      class="rounded-lg border border-zinc-700 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-200"
                    >
                      <For each={camStore.cameras} keyed={(c) => c.id}>
                        {(cam) => (
                          <option value={cam().id}>
                            {cam().runtime.online ? "● " : "○ "}
                            {cam().name}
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

                  <div class="relative" ref={userMenuEl}>
                    <button
                      type="button"
                      aria-haspopup="menu"
                      aria-expanded={showUserMenu() ? "true" : "false"}
                      onClick={() => setShowUserMenu((v) => !v)}
                      class="rounded-lg border border-zinc-700 bg-zinc-800 px-3 py-1.5 text-zinc-300 hover:bg-zinc-700"
                    >
                      {u().username} ▾
                    </button>
                    <Show when={showUserMenu()}>
                      <div
                        role="menu"
                        class="absolute right-0 z-40 mt-1.5 w-44 overflow-hidden rounded-xl border border-zinc-700 bg-zinc-900 py-1 text-xs shadow-2xl"
                      >
                        <button
                          type="button"
                          role="menuitem"
                          onClick={() => {
                            setShowUserMenu(false);
                            setShowPasswordModal(true);
                          }}
                          class="block w-full px-3.5 py-2 text-left text-zinc-200 hover:bg-zinc-800"
                        >
                          Change Password
                        </button>
                        <button
                          type="button"
                          role="menuitem"
                          onClick={() => void handleLogout()}
                          class="block w-full px-3.5 py-2 text-left text-rose-300 hover:bg-zinc-800"
                        >
                          Sign Out
                        </button>
                      </div>
                    </Show>
                  </div>
                </div>
              </div>
            </header>

            <main class="mx-auto w-full max-w-7xl flex-1 px-5 py-6">
              <Show when={tab() === "live"}>
                <Show
                  when={camStore.cameras.length > 0}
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
                  <Show
                    when={effectiveViewMode() === "grid"}
                    fallback={
                      <Show when={activeCamera()}>
                        {(cam) => (
                          <VideoViewport
                            camera={cam()}
                            onCameraUpdated={updateCameraInStore}
                            onOpenSettings={() => setShowSettings(true)}
                            onToast={pushToast}
                          />
                        )}
                      </Show>
                    }
                  >
                    <div class="grid gap-4 lg:grid-cols-2" data-testid="camera-grid">
                      <For each={camStore.cameras} keyed={(c) => c.id}>
                        {(cam) => (
                          <VideoViewport
                            camera={cam()}
                            compact
                            onFocus={() => {
                              setActiveCamId(cam().id);
                              setViewMode("single");
                            }}
                            onCameraUpdated={updateCameraInStore}
                            onOpenSettings={() => {
                              setActiveCamId(cam().id);
                              setShowSettings(true);
                            }}
                            onToast={pushToast}
                          />
                        )}
                      </For>
                    </div>
                  </Show>
                </Show>
              </Show>

              <Show when={tab() === "gallery"}>
                <MediaGallery
                  cameraId={activeCamera()?.id}
                  refreshSignal={mediaVersion()}
                  onToast={pushToast}
                />
              </Show>

              <Show when={tab() === "alerts"}>
                <AlertsView refreshSignal={alertVersion()} onToast={pushToast} />
              </Show>
            </main>

            <Show when={showAddModal()}>
              <AddCameraModal
                onClose={() => setShowAddModal(false)}
                onCreated={(cam) => {
                  setCamStore((s) => {
                    s.cameras.push(normalizeCamera(cam));
                  });
                  setActiveCamId(cam.id);
                }}
                onToast={pushToast}
              />
            </Show>

            <Show when={showSettings() && activeCamera()}>
              {(cam) => (
                <CameraSettingsDrawer
                  camera={cam()}
                  onClose={() => setShowSettings(false)}
                  onUpdated={updateCameraInStore}
                  onDeleted={(id) => {
                    setCamStore((s) => {
                      s.cameras = s.cameras.filter((c) => c.id !== id);
                    });
                    setActiveCamId("");
                  }}
                  onToast={pushToast}
                />
              )}
            </Show>

            <Show when={showPasswordModal()}>
              <ChangePasswordModal
                onClose={() => setShowPasswordModal(false)}
                onToast={pushToast}
              />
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
