import { createEffect, createSignal } from "solid-js";
import { For, Show } from "@solidjs/web";
import { api } from "../lib/api";
import type { MediaItem } from "../types/protocol";

function formatBytes(n: number): string {
  if (n >= 1 << 30) return `${(n / (1 << 30)).toFixed(2)} GB`;
  if (n >= 1 << 20) return `${(n / (1 << 20)).toFixed(1)} MB`;
  if (n >= 1 << 10) return `${(n / (1 << 10)).toFixed(1)} KB`;
  return `${n} B`;
}

export function MediaGallery(props: { cameraId?: string; onToast: (msg: string) => void }) {
  const [kind, setKind] = createSignal<string>("");
  const [pinnedOnly, setPinnedOnly] = createSignal(false);
  const [items, setItems] = createSignal<MediaItem[]>([]);
  const [usedBytes, setUsedBytes] = createSignal(0);
  const [quotaBytes, setQuotaBytes] = createSignal(18 * (1 << 30));
  const [selected, setSelected] = createSignal<MediaItem | null>(null);
  const [refreshTick, setRefreshTick] = createSignal(0);

  createEffect(
    () => [props.cameraId, kind(), pinnedOnly(), refreshTick()] as const,
    ([camId, k, pin]) => {
      api
        .listMedia({ camera_id: camId || undefined, kind: k || undefined, pinned: pin })
        .then((res) => {
          setItems(res.items);
          setUsedBytes(res.used_bytes);
          setQuotaBytes(res.quota_bytes);
        })
        .catch((err) => props.onToast(err instanceof Error ? err.message : "Failed to load media"));
    },
  );

  const pct = () => Math.min(100, quotaBytes() > 0 ? (usedBytes() / quotaBytes()) * 100 : 0);

  const togglePin = async (item: MediaItem) => {
    try {
      await api.patchMedia(item.id, { pinned: !item.pinned });
      setRefreshTick((n) => n + 1);
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Failed to toggle pin");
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
        </div>

        <div class="w-full max-w-xs space-y-1 text-xs">
          <div class="flex justify-between text-zinc-400">
            <span>Oracle Object Storage Quota</span>
            <span class="font-mono text-zinc-200">
              {formatBytes(usedBytes())} / {formatBytes(quotaBytes())}
            </span>
          </div>
          <div class="h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
            <div class="h-full bg-emerald-400 transition-all" style={{ width: `${pct()}%` }} />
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
          <For each={items()}>
            {(item) => (
              <div class="flex flex-col overflow-hidden rounded-2xl border border-zinc-800 bg-zinc-900/50">
                <button
                  type="button"
                  onClick={() => setSelected(item)}
                  class="relative aspect-video w-full bg-zinc-950 text-left"
                >
                  <Show
                    when={item.thumb_key}
                    fallback={
                      <div class="flex h-full items-center justify-center text-xs uppercase text-zinc-500">
                        {item.kind}
                      </div>
                    }
                  >
                    <img
                      src={`/api/v1/media/${item.id}/thumb`}
                      alt={item.title}
                      loading="lazy"
                      class="h-full w-full object-cover"
                    />
                  </Show>
                  <span class="absolute left-2 top-2 rounded bg-zinc-950/80 px-2 py-0.5 text-[10px] font-semibold uppercase text-zinc-200">
                    {item.kind}
                  </span>
                  <Show when={item.pinned}>
                    <span class="absolute right-2 top-2 rounded bg-amber-500/25 px-2 py-0.5 text-[10px] font-semibold text-amber-200">
                      PINNED
                    </span>
                  </Show>
                </button>
                <div class="flex flex-1 flex-col justify-between p-3.5 text-xs">
                  <div>
                    <p class="truncate font-medium text-zinc-100">{item.title}</p>
                    <p class="mt-0.5 font-mono text-[11px] text-zinc-400">
                      {formatBytes(item.size_bytes)} · {new Date(item.created_at).toLocaleString()}
                    </p>
                  </div>
                  <div class="mt-3 flex items-center gap-2">
                    <button
                      type="button"
                      onClick={() => togglePin(item)}
                      class="rounded-md border border-zinc-700 bg-zinc-800 px-2 py-1 text-[11px] text-zinc-200 hover:bg-zinc-700"
                    >
                      {item.pinned ? "Unpin" : "Pin"}
                    </button>
                    <a
                      href={`/api/v1/media/${item.id}/file?download=1`}
                      class="rounded-md border border-zinc-700 bg-zinc-800 px-2 py-1 text-[11px] text-zinc-200 hover:bg-zinc-700"
                    >
                      Download
                    </a>
                    <button
                      type="button"
                      onClick={() => removeItem(item)}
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
          <div class="fixed inset-0 z-50 flex items-center justify-center bg-black/80 p-4 backdrop-blur-xs">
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
              <div class="bg-black">
                <Show
                  when={item().content_type.startsWith("video/")}
                  fallback={
                    <img
                      src={`/api/v1/media/${item().id}/file`}
                      alt={item().title}
                      class="mx-auto max-h-[75vh] object-contain"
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
