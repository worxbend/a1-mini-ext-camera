import { createEffect, createMemo, createSignal, untrack } from "solid-js";
import { For, Show } from "@solidjs/web";
import { api } from "../lib/api";
import {
  displayRotationDeg,
  type DisplayRotationDeg,
  type MediaItem,
  type MediaKind,
  type MediaKindStat,
} from "../types/protocol";

const DEFAULT_ROTATED_SCALE = 9 / 16;

function formatBytes(n: number): string {
  if (n >= 1 << 30) return `${(n / (1 << 30)).toFixed(2)} GB`;
  if (n >= 1 << 20) return `${(n / (1 << 20)).toFixed(1)} MB`;
  if (n >= 1 << 10) return `${(n / (1 << 10)).toFixed(1)} KB`;
  return `${n} B`;
}

function snapshotRotateDeg(item: MediaItem): DisplayRotationDeg {
  if (item.content_type.startsWith("video/")) {
    return 0;
  }
  return displayRotationDeg(item);
}

function snapshotRotateClass(item: MediaItem): string {
  const deg = snapshotRotateDeg(item);
  if (deg === 90) return "rotate-90";
  if (deg === 270) return "-rotate-90";
  return "";
}

function snapshotRotateStyle(item: MediaItem): { transform: string } | undefined {
  const deg = snapshotRotateDeg(item);
  if (deg === 90 || deg === 270) {
    return { transform: `scale(${DEFAULT_ROTATED_SCALE.toFixed(4)})` };
  }
  return undefined;
}

function applyRotatedImgScale(img: HTMLImageElement, item: MediaItem): void {
  const deg = snapshotRotateDeg(item);
  if (deg !== 90 && deg !== 270) return;
  const scale =
    img.naturalWidth > 0 && img.naturalHeight > 0
      ? Math.min(1, img.naturalHeight / img.naturalWidth)
      : DEFAULT_ROTATED_SCALE;
  img.style.transform = `scale(${scale.toFixed(4)})`;
}

export function MediaGallery(props: {
  cameraId?: string;
  refreshSignal?: number;
  onToast: (msg: string) => void;
}) {
  const [kind, setKind] = createSignal<string>("");
  const [pinnedOnly, setPinnedOnly] = createSignal(false);
  const [items, setItems] = createSignal<MediaItem[]>([]);
  const [usedBytes, setUsedBytes] = createSignal(0);
  const [quotaBytes, setQuotaBytes] = createSignal(18 * (1 << 30));
  const [byKind, setByKind] = createSignal<Partial<Record<MediaKind, MediaKindStat>>>({});
  const [selected, setSelected] = createSignal<MediaItem | null>(null);
  const [refreshTick, setRefreshTick] = createSignal(0);
  const [editingId, setEditingId] = createSignal<string | null>(null);
  const [editingTitle, setEditingTitle] = createSignal("");
  const [savingTitle, setSavingTitle] = createSignal(false);
  let savingTitleInFlight = false;
  const [backingUp, setBackingUp] = createSignal(false);

  // Memoize primitive query key so unrelated 1 Hz telemetry updates never re-fetch /api/v1/media.
  const queryKey = createMemo(
    () =>
      `${props.cameraId ?? ""}|${kind()}|${pinnedOnly() ? "1" : "0"}|${props.refreshSignal ?? 0}|${refreshTick()}`,
  );

  createEffect(
    () => queryKey(),
    () => {
      const camId = untrack(() => props.cameraId);
      const k = untrack(() => kind());
      const pin = untrack(() => pinnedOnly());
      let stale = false;

      api
        .listMedia({ camera_id: camId || undefined, kind: k || undefined, pinned: pin })
        .then((res) => {
          if (stale) return;
          setItems(res.items);
          setUsedBytes(res.used_bytes);
          setQuotaBytes(res.quota_bytes);
          setByKind(res.by_kind ?? {});
          const cur = untrack(() => selected());
          if (cur) {
            const match = res.items.find((it) => it.id === cur.id);
            setSelected(match ?? null);
          }
        })
        .catch((err) => {
          if (!stale) {
            props.onToast(err instanceof Error ? err.message : "Failed to load media");
          }
        });

      return () => {
        stale = true;
      };
    },
  );

  // Escape dismissal when the lightbox modal is open
  createEffect(
    () => Boolean(selected()),
    (open) => {
      if (!open) return;
      const onKeyDown = (e: KeyboardEvent) => {
        if (e.key === "Escape") {
          setSelected(null);
        }
      };
      window.addEventListener("keydown", onKeyDown);
      return () => window.removeEventListener("keydown", onKeyDown);
    },
  );

  const pct = createMemo(() => Math.min(100, quotaBytes() > 0 ? (usedBytes() / quotaBytes()) * 100 : 0));

  const togglePin = async (item: MediaItem) => {
    try {
      await api.patchMedia(item.id, { pinned: !item.pinned });
      setRefreshTick((n) => n + 1);
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Failed to toggle pin");
    }
  };

  const beginRename = (item: MediaItem) => {
    setEditingId(item.id);
    setEditingTitle(item.title);
  };

  const cancelRename = () => {
    setEditingId(null);
    setEditingTitle("");
  };

  const commitRename = async (item: MediaItem) => {
    if (savingTitle() || savingTitleInFlight) return;
    const nextTitle = editingTitle().trim();
    if (!nextTitle || nextTitle === item.title) {
      cancelRename();
      return;
    }
    savingTitleInFlight = true;
    setSavingTitle(true);
    try {
      const res = await api.patchMedia(item.id, { title: nextTitle });
      setItems((prev) => prev.map((it) => (it.id === item.id ? res.item : it)));
      if (selected()?.id === item.id) {
        setSelected(res.item);
      }
      cancelRename();
      props.onToast("Title updated");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Rename failed");
    } finally {
      savingTitleInFlight = false;
      setSavingTitle(false);
    }
  };

  const removeItem = async (item: MediaItem) => {
    if (!window.confirm(`Delete "${item.title}" from Oracle Object Storage?`)) return;
    try {
      await api.deleteMedia(item.id);
      if (selected()?.id === item.id) setSelected(null);
      setRefreshTick((n) => n + 1);
      props.onToast("Deleted from Oracle Object Storage");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Delete failed");
    }
  };

  const handleTriggerBackup = async () => {
    if (backingUp()) return;
    setBackingUp(true);
    try {
      await api.triggerBackup();
      props.onToast("SQLite backup uploaded to durable storage");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Backup failed");
    } finally {
      setBackingUp(false);
    }
  };

  const kindStat = (k: MediaKind): MediaKindStat => byKind()[k] ?? { count: 0, bytes: 0 };

  return (
    <div class="space-y-5">
      <div class="flex flex-wrap items-center justify-between gap-4 rounded-2xl border border-zinc-800 bg-zinc-900/50 p-4">
        <div class="flex flex-wrap items-center gap-2 text-xs">
          {(["", "timelapse", "recording", "snapshot"] as const).map((k) => (
            <button
              type="button"
              onClick={() => setKind(k)}
              class={`rounded-lg px-3 py-1.5 font-medium capitalize transition ${
                kind() === k ? "bg-emerald-500 text-zinc-950" : "bg-zinc-800 text-zinc-300 hover:bg-zinc-700"
              }`}
            >
              {k === "" ? "All" : `${k}s`}
            </button>
          ))}
          <label class="ml-2 flex items-center gap-1.5 text-zinc-300">
            <input type="checkbox" checked={pinnedOnly()} onChange={(e) => setPinnedOnly(e.currentTarget.checked)} />
            Pinned only
          </label>
          <button
            type="button"
            onClick={handleTriggerBackup}
            disabled={backingUp()}
            class="ml-2 rounded-lg border border-zinc-700 bg-zinc-800 px-3 py-1.5 text-zinc-200 hover:bg-zinc-700 disabled:opacity-50"
          >
            {backingUp() ? "Backing up..." : "Backup SQLite"}
          </button>
        </div>

        <div class="w-full max-w-sm space-y-1.5 text-xs">
          <div class="flex justify-between text-zinc-400">
            <span>Oracle Object Storage Quota</span>
            <span class="font-mono text-zinc-200">
              {formatBytes(usedBytes())} / {formatBytes(quotaBytes())}
            </span>
          </div>
          <div class="h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
            <div class="h-full bg-emerald-400 transition-all" style={{ width: `${pct()}%` }} />
          </div>
          <div class="flex flex-wrap justify-between gap-2 font-mono text-[11px] text-zinc-400" data-testid="storage-breakdown">
            <span>
              Timelapses: {kindStat("timelapse").count} ({formatBytes(kindStat("timelapse").bytes)})
            </span>
            <span>
              Clips: {kindStat("recording").count} ({formatBytes(kindStat("recording").bytes)})
            </span>
            <span>
              Snapshots: {kindStat("snapshot").count} ({formatBytes(kindStat("snapshot").bytes)})
            </span>
          </div>
        </div>
      </div>

      <Show
        when={items().length > 0}
        fallback={
          <div class="rounded-2xl border border-zinc-800 bg-zinc-900/30 p-12 text-center text-xs text-zinc-400">
            No snapshots, clips, or timelapses stored yet.
          </div>
        }
      >
        <div class="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
          <For each={items()} keyed={(it) => it.id}>
            {(item) => (
              <div class="flex flex-col overflow-hidden rounded-2xl border border-zinc-800 bg-zinc-900/50">
                <button
                  type="button"
                  onClick={() => setSelected(item())}
                  class="relative flex aspect-video w-full items-center justify-center overflow-hidden bg-zinc-950 text-left"
                >
                  <Show
                    when={item().thumb_key}
                    fallback={
                      <div class="flex h-full items-center justify-center text-xs uppercase text-zinc-500">
                        {item().kind}
                      </div>
                    }
                  >
                    <img
                      src={`/api/v1/media/${item().id}/thumb`}
                      alt={item().title}
                      loading="lazy"
                      onLoad={(e) => applyRotatedImgScale(e.currentTarget, item())}
                      style={snapshotRotateStyle(item())}
                      class={`h-full w-full transition-transform ${
                        snapshotRotateDeg(item()) !== 0 ? "object-contain" : "object-cover"
                      } ${snapshotRotateClass(item())}`}
                    />
                  </Show>
                  <span class="absolute left-2 top-2 rounded bg-zinc-950/80 px-2 py-0.5 text-[10px] font-semibold uppercase text-zinc-200">
                    {item().kind}
                  </span>
                  <Show when={item().pinned}>
                    <span class="absolute right-2 top-2 rounded bg-amber-500/25 px-2 py-0.5 text-[10px] font-semibold text-amber-200">
                      PINNED
                    </span>
                  </Show>
                </button>
                <div class="flex flex-1 flex-col justify-between p-3.5 text-xs">
                  <div>
                    <Show
                      when={editingId() === item().id}
                      fallback={
                        <div class="flex items-center justify-between gap-2">
                          <p
                            class="cursor-pointer truncate font-medium text-zinc-100 hover:text-emerald-300"
                            title="Click to rename"
                            onClick={() => beginRename(item())}
                          >
                            {item().title}
                          </p>
                          <button
                            type="button"
                            onClick={() => beginRename(item())}
                            class="shrink-0 rounded px-1.5 py-0.5 text-[10px] text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
                          >
                            Rename
                          </button>
                        </div>
                      }
                    >
                      <div class="flex items-center gap-1.5">
                        <input
                          type="text"
                          aria-label="Edit media title"
                          value={editingTitle()}
                          disabled={savingTitle()}
                          onInput={(e) => setEditingTitle(e.currentTarget.value)}
                          onKeyDown={(e) => {
                            if (e.key === "Enter") {
                              e.preventDefault();
                              void commitRename(item());
                            } else if (e.key === "Escape") {
                              e.preventDefault();
                              cancelRename();
                            }
                          }}
                          class="w-full rounded border border-emerald-500/70 bg-zinc-950 px-2 py-1 text-xs text-zinc-100 outline-none"
                        />
                        <button
                          type="button"
                          disabled={savingTitle()}
                          onClick={() => void commitRename(item())}
                          class="rounded bg-emerald-500 px-2 py-1 text-[10px] font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
                        >
                          Save
                        </button>
                        <button
                          type="button"
                          disabled={savingTitle()}
                          onClick={cancelRename}
                          class="rounded border border-zinc-700 bg-zinc-800 px-2 py-1 text-[10px] text-zinc-300 hover:bg-zinc-700 disabled:opacity-50"
                        >
                          Cancel
                        </button>
                      </div>
                    </Show>
                    <p class="mt-0.5 font-mono text-[11px] text-zinc-400">
                      {formatBytes(item().size_bytes)} · {new Date(item().created_at).toLocaleString()}
                    </p>
                  </div>
                  <div class="mt-3 flex items-center gap-2">
                    <button
                      type="button"
                      onClick={() => togglePin(item())}
                      class="rounded-md border border-zinc-700 bg-zinc-800 px-2 py-1 text-[11px] text-zinc-200 hover:bg-zinc-700"
                    >
                      {item().pinned ? "Unpin" : "Pin"}
                    </button>
                    <a
                      href={`/api/v1/media/${item().id}/file?download=1`}
                      class="rounded-md border border-zinc-700 bg-zinc-800 px-2 py-1 text-[11px] text-zinc-200 hover:bg-zinc-700"
                    >
                      Download
                    </a>
                    <button
                      type="button"
                      onClick={() => removeItem(item())}
                      class="ml-auto rounded-md border border-rose-900/70 bg-rose-950/50 px-2 py-1 text-[11px] text-rose-300 hover:bg-rose-950"
                    >
                      Delete
                    </button>
                  </div>
                </div>
              </div>
            )}
          </For>
        </div>
      </Show>

      <Show when={selected()}>
        {(item) => (
          <div
            role="dialog"
            aria-modal="true"
            aria-label={item().title}
            data-testid="media-lightbox"
            onClick={(e) => {
              if (e.target === e.currentTarget) setSelected(null);
            }}
            class="fixed inset-0 z-50 flex items-center justify-center bg-black/80 p-4 backdrop-blur-xs"
          >
            <div class="w-full max-w-4xl overflow-hidden rounded-2xl border border-zinc-800 bg-zinc-900 shadow-2xl">
              <div class="flex items-center justify-between border-b border-zinc-800 px-4 py-3 text-xs">
                <span class="font-semibold text-zinc-100">{item().title}</span>
                <button
                  type="button"
                  onClick={() => setSelected(null)}
                  class="rounded-lg border border-zinc-700 px-2.5 py-1 text-zinc-300 hover:bg-zinc-800"
                >
                  Close
                </button>
              </div>
              <div
                class={`flex items-center justify-center overflow-hidden bg-black ${
                  snapshotRotateDeg(item()) !== 0 ? "aspect-video max-h-[75vh] w-full" : ""
                }`}
              >
                <Show
                  when={item().content_type.startsWith("video/")}
                  fallback={
                    <img
                      src={`/api/v1/media/${item().id}/file`}
                      alt={item().title}
                      onLoad={(e) => applyRotatedImgScale(e.currentTarget, item())}
                      style={snapshotRotateStyle(item())}
                      class={`mx-auto object-contain transition-transform ${
                        snapshotRotateDeg(item()) !== 0 ? "h-full w-full" : "max-h-[75vh]"
                      } ${snapshotRotateClass(item())}`}
                    />
                  }
                >
                  <video
                    src={`/api/v1/media/${item().id}/file`}
                    controls
                    autoplay
                    class="mx-auto max-h-[75vh] w-full"
                  />
                </Show>
              </div>
            </div>
          </div>
        )}
      </Show>
    </div>
  );
}
