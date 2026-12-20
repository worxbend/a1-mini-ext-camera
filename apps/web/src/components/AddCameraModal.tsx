import { createSignal, onSettled } from "solid-js";
import { Show } from "@solidjs/web";
import { api } from "../lib/api";
import type { Camera } from "../types/protocol";

async function copyTextWithFallback(text: string): Promise<boolean> {
  if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // Fall through to execCommand fallback for non-secure or restricted contexts
    }
  }
  const textarea = document.createElement("textarea");
  textarea.value = text;
  textarea.setAttribute("readonly", "");
  textarea.style.position = "fixed";
  textarea.style.opacity = "0";
  textarea.style.pointerEvents = "none";
  document.body.appendChild(textarea);
  textarea.focus();
  textarea.select();
  try {
    return typeof document.execCommand === "function" && document.execCommand("copy");
  } catch {
    return false;
  } finally {
    textarea.remove();
  }
}

export function AddCameraModal(props: {
  onClose: () => void;
  onCreated: (cam: Camera) => void;
  onToast?: (msg: string) => void;
}) {
  const [name, setName] = createSignal("A1 Mini Bed");
  const [slug, setSlug] = createSignal("a1-mini");
  const [error, setError] = createSignal<string | null>(null);
  const [busy, setBusy] = createSignal(false);
  const [copied, setCopied] = createSignal(false);
  const [enrolled, setEnrolled] = createSignal<{ token: string; edge_yaml: string } | null>(null);

  onSettled(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        props.onClose();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  });

  const handleSubmit = async (e: SubmitEvent) => {
    e.preventDefault();
    setError(null);
    setBusy(true);
    try {
      const res = await api.createCamera(name().trim(), slug().trim());
      props.onCreated(res.camera);
      setEnrolled({ token: res.token, edge_yaml: res.edge_yaml });
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to enroll camera");
    } finally {
      setBusy(false);
    }
  };

  const handleCopy = async (text: string) => {
    const ok = await copyTextWithFallback(text);
    if (ok) {
      setCopied(true);
      props.onToast?.("Copied edge.yaml snippet to clipboard");
    } else {
      props.onToast?.("Copy failed — select and copy the snippet manually");
    }
  };

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-labelledby="add-camera-title"
      onClick={(e) => {
        if (e.target === e.currentTarget) props.onClose();
      }}
      class="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-xs"
    >
      <div class="w-full max-w-lg rounded-2xl border border-zinc-800 bg-zinc-900 p-6 shadow-2xl">
        <div class="flex items-center justify-between">
          <h2 id="add-camera-title" class="text-sm font-semibold text-zinc-100">
            Enroll Pi Zero 2 W Camera
          </h2>
          <button
            type="button"
            onClick={props.onClose}
            class="rounded-lg border border-zinc-700 px-2.5 py-1 text-xs text-zinc-300 hover:bg-zinc-800"
          >
            Close
          </button>
        </div>

        <Show
          when={enrolled()}
          fallback={
            <form class="mt-4 space-y-4" onSubmit={handleSubmit}>
              <div>
                <label class="block text-xs text-zinc-300">Camera Name</label>
                <input
                  type="text"
                  required
                  value={name()}
                  onInput={(e) => setName(e.currentTarget.value)}
                  class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-sm text-zinc-100"
                />
              </div>
              <div>
                <label class="block text-xs text-zinc-300">Slug (lowercase, used for stream path & OCI prefix)</label>
                <input
                  type="text"
                  required
                  value={slug()}
                  onInput={(e) => setSlug(e.currentTarget.value)}
                  class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 font-mono text-sm text-zinc-100"
                />
              </div>
              <Show when={error()}>
                {(msg) => <p class="text-xs text-rose-300">{msg()}</p>}
              </Show>
              <button
                type="submit"
                disabled={busy()}
                class="w-full rounded-lg bg-emerald-500 px-4 py-2 text-sm font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
              >
                {busy() ? "Creating..." : "Create Camera & Generate Token"}
              </button>
            </form>
          }
        >
          {(data) => (
            <div class="mt-4 space-y-3 text-xs">
              <p class="text-amber-300">
                Save this one-time bearer token now — only its SHA-256 hash is stored on OCI.
              </p>
              <pre class="overflow-x-auto rounded-lg border border-zinc-700 bg-zinc-950 p-3 font-mono text-[11px] text-emerald-300">
                {data().edge_yaml}
              </pre>
              <div class="flex gap-2">
                <button
                  type="button"
                  onClick={() => void handleCopy(data().edge_yaml)}
                  class="flex-1 rounded-lg border border-zinc-700 bg-zinc-800 px-3 py-2 font-medium text-zinc-100 hover:bg-zinc-700"
                >
                  {copied() ? "Copied edge.yaml Snippet" : "Copy edge.yaml Snippet"}
                </button>
                <button
                  type="button"
                  onClick={props.onClose}
                  class="rounded-lg bg-emerald-500 px-4 py-2 font-semibold text-zinc-950 hover:bg-emerald-400"
                >
                  Done
                </button>
              </div>
            </div>
          )}
        </Show>
      </div>
    </div>
  );
}
