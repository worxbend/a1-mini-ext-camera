import { createSignal, onSettled } from "solid-js";
import { Show } from "@solidjs/web";
import { api } from "../lib/api";

export function ChangePasswordModal(props: {
  onClose: () => void;
  onToast: (msg: string) => void;
}) {
  const [currentPassword, setCurrentPassword] = createSignal("");
  const [newPassword, setNewPassword] = createSignal("");
  const [confirmPassword, setConfirmPassword] = createSignal("");
  const [error, setError] = createSignal<string | null>(null);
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

  const handleSubmit = async (e: SubmitEvent) => {
    e.preventDefault();
    setError(null);

    const cur = currentPassword();
    const next = newPassword();
    const confirm = confirmPassword();

    if (!cur) {
      setError("Current password is required.");
      return;
    }
    if (next.length < 8) {
      setError("New password must be at least 8 characters.");
      return;
    }
    if (next !== confirm) {
      setError("New password and confirmation do not match.");
      return;
    }
    if (next === cur) {
      setError("New password must be different from your current password.");
      return;
    }

    setSaving(true);
    try {
      await api.changePassword(cur, next);
      props.onToast("Password updated and other sessions rotated");
      props.onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to change password");
    } finally {
      setSaving(false);
    }
  };

  return (
    <div
      class="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-xs"
      role="dialog"
      aria-modal="true"
      aria-labelledby="change-password-title"
      onClick={(e) => {
        if (e.target === e.currentTarget) props.onClose();
      }}
    >
      <div class="w-full max-w-md rounded-2xl border border-zinc-800 bg-zinc-900 p-6 shadow-2xl">
        <div class="flex items-center justify-between">
          <h2 id="change-password-title" class="text-sm font-semibold text-zinc-100">
            Change Owner Password
          </h2>
          <button
            type="button"
            onClick={() => props.onClose()}
            class="rounded-lg border border-zinc-700 px-2.5 py-1 text-xs text-zinc-300 hover:bg-zinc-800"
          >
            Close
          </button>
        </div>

        <form class="mt-4 space-y-4 text-xs" onSubmit={handleSubmit}>
          <div>
            <label class="block text-zinc-300" for="cp-current">
              Current Password
            </label>
            <input
              id="cp-current"
              type="password"
              autocomplete="current-password"
              required
              value={currentPassword()}
              onInput={(e) => setCurrentPassword(e.currentTarget.value)}
              class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-sm text-zinc-100 outline-none focus:border-emerald-500"
            />
          </div>

          <div>
            <label class="block text-zinc-300" for="cp-new">
              New Password (min 8 characters)
            </label>
            <input
              id="cp-new"
              type="password"
              autocomplete="new-password"
              required
              minlength={8}
              value={newPassword()}
              onInput={(e) => setNewPassword(e.currentTarget.value)}
              class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-sm text-zinc-100 outline-none focus:border-emerald-500"
            />
          </div>

          <div>
            <label class="block text-zinc-300" for="cp-confirm">
              Confirm New Password
            </label>
            <input
              id="cp-confirm"
              type="password"
              autocomplete="new-password"
              required
              minlength={8}
              value={confirmPassword()}
              onInput={(e) => setConfirmPassword(e.currentTarget.value)}
              class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-sm text-zinc-100 outline-none focus:border-emerald-500"
            />
          </div>

          <Show when={error()}>
            {(msg) => (
              <p class="rounded-lg border border-rose-800/70 bg-rose-950/60 px-3 py-2 text-rose-200">{msg()}</p>
            )}
          </Show>

          <div class="flex justify-end gap-2 pt-1">
            <button
              type="button"
              onClick={() => props.onClose()}
              class="rounded-lg border border-zinc-700 bg-zinc-800 px-3.5 py-2 text-zinc-300 hover:bg-zinc-700"
            >
              Cancel
            </button>
            <button
              type="submit"
              disabled={saving()}
              class="rounded-lg bg-emerald-500 px-4 py-2 font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
            >
              {saving() ? "Updating..." : "Update Password"}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}
