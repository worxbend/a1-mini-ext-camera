import { createEffect, createSignal } from "solid-js";
import { For, Show } from "@solidjs/web";
import { api } from "../lib/api";
import type { AlertChannel, AlertEvent } from "../types/protocol";

export function AlertsView(props: { onToast: (msg: string) => void }) {
  const [channels, setChannels] = createSignal<AlertChannel[]>([]);
  const [events, setEvents] = createSignal<AlertEvent[]>([]);
  const [kind, setKind] = createSignal<"telegram" | "discord" | "webhook">("telegram");
  const [name, setName] = createSignal("");
  const [fieldA, setFieldA] = createSignal("");
  const [fieldB, setFieldB] = createSignal("");
  const [tick, setTick] = createSignal(0);

  createEffect(
    () => tick(),
    () => {
      Promise.all([api.listAlertChannels(), api.listAlertEvents()])
        .then(([c, e]) => {
          setChannels(c.channels);
          setEvents(e.events);
        })
        .catch((err) => props.onToast(err instanceof Error ? err.message : "Failed to load alerts"));
    },
  );

  const handleAdd = async (e: SubmitEvent) => {
    e.preventDefault();
    let config: Record<string, unknown> = {};
    if (kind() === "telegram") {
      config = { bot_token: fieldA(), chat_id: fieldB() };
    } else if (kind() === "discord") {
      config = { webhook_url: fieldA() };
    } else {
      config = { url: fieldA(), secret: fieldB() };
    }
    try {
      await api.createAlertChannel({ kind: kind(), name: name(), config, enabled: true });
      setName("");
      setFieldA("");
      setFieldB("");
      setTick((n) => n + 1);
      props.onToast("Alert channel added");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Failed to create channel");
    }
  };

  const handleTest = async (id: string) => {
    try {
      await api.testAlertChannel(id);
      props.onToast("Test alert delivered!");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Test delivery failed");
    }
  };

  const handleDelete = async (id: string) => {
    try {
      await api.deleteAlertChannel(id);
      setTick((n) => n + 1);
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Delete failed");
    }
  };

  return (
    <div class="grid gap-6 lg:grid-cols-[1fr_360px]">
      <div class="space-y-4">
        <div class="rounded-2xl border border-zinc-800 bg-zinc-900/50 p-5">
          <h2 class="text-sm font-semibold text-zinc-100">Notification Channels</h2>
          <Show
            when={channels().length > 0}
            fallback={<p class="mt-3 text-xs text-zinc-400">No notification channels configured yet.</p>}
          >
            <div class="mt-3 space-y-2.5">
              <For each={channels()}>
                {(ch) => (
                  <div class="flex items-center justify-between rounded-xl border border-zinc-800 bg-zinc-950/60 px-4 py-3 text-xs">
                    <div>
                      <span class="font-semibold text-zinc-100">{ch.name}</span>
                      <span class="ml-2 rounded bg-zinc-800 px-1.5 py-0.5 font-mono text-[10px] uppercase text-zinc-300">
                        {ch.kind}
                      </span>
                    </div>
                    <div class="flex items-center gap-2">
                      <button
                        type="button"
                        onClick={() => handleTest(ch.id)}
                        class="rounded-md border border-zinc-700 bg-zinc-800 px-2.5 py-1 text-zinc-200 hover:bg-zinc-700"
                      >
                        Send Test
                      </button>
                      <button
                        type="button"
                        onClick={() => handleDelete(ch.id)}
                        class="rounded-md border border-rose-900/70 bg-rose-950/50 px-2.5 py-1 text-rose-300 hover:bg-rose-950"
                      >
                        Delete
                      </button>
                    </div>
                  </div>
                )}
              </For>
            </div>
          </Show>
        </div>

        <div class="rounded-2xl border border-zinc-800 bg-zinc-900/50 p-5">
          <h2 class="text-sm font-semibold text-zinc-100">Recent Alert History</h2>
          <Show
            when={events().length > 0}
            fallback={<p class="mt-3 text-xs text-zinc-400">No alert events recorded.</p>}
          >
            <ul class="mt-3 space-y-2 text-xs">
              <For each={events()}>
                {(ev) => (
                  <li class="rounded-lg border border-zinc-800 bg-zinc-950/50 px-3 py-2">
                    <div class="flex justify-between text-[11px] text-zinc-400">
                      <span class="font-mono uppercase text-amber-300">{ev.rule_key}</span>
                      <span>{new Date(ev.created_at).toLocaleString()}</span>
                    </div>
                    <p class="mt-1 text-zinc-200">{ev.message}</p>
                  </li>
                )}
              </For>
            </ul>
          </Show>
        </div>
      </div>

      <form class="h-fit space-y-3 rounded-2xl border border-zinc-800 bg-zinc-900/50 p-5 text-xs" onSubmit={handleAdd}>
        <h2 class="text-sm font-semibold text-zinc-100">Add Alert Channel</h2>
        <div>
          <label class="block text-zinc-400">Provider</label>
          <select
            value={kind()}
            onChange={(e) => {
              setKind(e.currentTarget.value as "telegram" | "discord" | "webhook");
              setFieldA("");
              setFieldB("");
            }}
            class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-zinc-100"
          >
            <option value="telegram">Telegram Bot</option>
            <option value="discord">Discord Webhook</option>
            <option value="webhook">Generic HMAC Webhook</option>
          </select>
        </div>

        <div>
          <label class="block text-zinc-400">Channel Name</label>
          <input
            type="text"
            required
            placeholder="e.g. Phone Ops"
            value={name()}
            onInput={(e) => setName(e.currentTarget.value)}
            class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-zinc-100"
          />
        </div>

        <div>
          <label class="block text-zinc-400">
            {kind() === "telegram" ? "Bot Token" : kind() === "discord" ? "Discord Webhook URL" : "Webhook URL"}
          </label>
          <input
            type="text"
            required
            value={fieldA()}
            onInput={(e) => setFieldA(e.currentTarget.value)}
            class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 font-mono text-zinc-100"
          />
        </div>

        <Show when={kind() !== "discord"}>
          <div>
            <label class="block text-zinc-400">
              {kind() === "telegram" ? "Chat ID" : "Optional HMAC Secret"}
            </label>
            <input
              type="text"
              required={kind() === "telegram"}
              value={fieldB()}
              onInput={(e) => setFieldB(e.currentTarget.value)}
              class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 font-mono text-zinc-100"
            />
          </div>
        </Show>

        <button
          type="submit"
          class="w-full rounded-lg bg-emerald-500 px-3 py-2 font-semibold text-zinc-950 hover:bg-emerald-400"
        >
          Add Channel
        </button>
      </form>
    </div>
  );
}
