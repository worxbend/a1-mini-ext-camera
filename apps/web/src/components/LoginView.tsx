import { createSignal } from "solid-js";
import { Show } from "@solidjs/web";
import { api } from "../lib/api";
import type { AuthUser, BackendInfo } from "../types/protocol";

export function LoginView(props: { info: BackendInfo | null; onLoggedIn: (user: AuthUser) => void }) {
  const [username, setUsername] = createSignal("admin");
  const [password, setPassword] = createSignal("");
  const [error, setError] = createSignal<string | null>(null);
  const [submitting, setSubmitting] = createSignal(false);

  const handleSubmit = async (e: SubmitEvent) => {
    e.preventDefault();
    setError(null);
    setSubmitting(true);
    try {
      const res = await api.login(username(), password());
      props.onLoggedIn(res.user);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Login failed");
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div class="min-h-screen flex items-center justify-center bg-zinc-950 px-4">
      <div class="w-full max-w-sm rounded-2xl border border-zinc-800 bg-zinc-900/70 p-6 shadow-2xl">
        <div class="flex items-center gap-3">
          <span class="h-3 w-3 rounded-full bg-emerald-400 shadow-[0_0_12px_rgba(52,211,153,0.7)]" />
          <div>
            <h1 class="text-base font-semibold text-zinc-100">A1 Mini External Camera</h1>
            <p class="text-xs text-zinc-400">Private OCI ARM64 Studio Monitor</p>
          </div>
        </div>

        <form class="mt-6 space-y-4" onSubmit={handleSubmit}>
          <div>
            <label class="block text-xs font-medium text-zinc-300" for="username">
              Username
            </label>
            <input
              id="username"
              type="text"
              autocomplete="username"
              required
              value={username()}
              onInput={(e) => setUsername(e.currentTarget.value)}
              class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-sm text-zinc-100 outline-none focus:border-emerald-500"
            />
          </div>

          <div>
            <label class="block text-xs font-medium text-zinc-300" for="password">
              Password
            </label>
            <input
              id="password"
              type="password"
              autocomplete="current-password"
              required
              value={password()}
              onInput={(e) => setPassword(e.currentTarget.value)}
              class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-sm text-zinc-100 outline-none focus:border-emerald-500"
            />
          </div>

          <Show when={error()}>
            {(msg) => (
              <p class="rounded-lg border border-rose-800/70 bg-rose-950/60 px-3 py-2 text-xs text-rose-200">
                {msg()}
              </p>
            )}
          </Show>

          <button
            type="submit"
            disabled={submitting()}
            class="w-full rounded-lg bg-emerald-500 px-4 py-2 text-sm font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
          >
            {submitting() ? "Signing in..." : "Sign In"}
          </button>
        </form>

        <Show when={props.info}>
          {(info) => (
            <div class="mt-5 flex items-center justify-between border-t border-zinc-800 pt-3 text-[11px] text-zinc-500">
              <span>v{info().version}</span>
              <span class="uppercase">Storage: {info().storage_driver}</span>
            </div>
          )}
        </Show>
      </div>
    </div>
  );
}
