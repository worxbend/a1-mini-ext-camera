import { createEffect, createMemo, createSignal, onSettled } from "solid-js";
import { For, Show } from "@solidjs/web";
import { api } from "../lib/api";
import {
  alertRuleThresholdBounds,
  type AlertChannel,
  type AlertChannelConfigPatch,
  type AlertChannelKind,
  type AlertEvent,
  type AlertRule,
  type AlertRuleKey,
  type CreateAlertChannelRequest,
  type UpdateAlertChannelRequest,
  type UpdateAlertRuleRequest,
} from "../types/protocol";

const RULE_META: Record<AlertRuleKey, { label: string; thresholdUnit?: string }> = {
  print_started: { label: "Print Started" },
  print_finished: { label: "Print Finished" },
  print_failed: { label: "Print Failed" },
  pi_overheat: { label: "Pi Overheat", thresholdUnit: "°C" },
  pi_throttled: { label: "Pi Undervoltage / Throttled" },
  camera_online: { label: "Camera Online" },
  camera_offline: { label: "Camera Offline" },
  quota_warn: { label: "Storage Quota Warning", thresholdUnit: "%" },
};

function summarizeChannel(ch: AlertChannel): string {
  const s = ch.config_summary;
  if (ch.kind === "telegram") {
    const parts: string[] = [];
    if (s.chat_id) parts.push(`Chat ${s.chat_id}`);
    parts.push(s.has_bot_token ? "Token configured" : "No token");
    return parts.join(" · ");
  }
  if (ch.kind === "discord") {
    return `${s.webhook_host || "discord.com"} · ${s.has_webhook_url ? "Webhook masked" : "No URL"}`;
  }
  const parts: string[] = [s.webhook_host || "webhook"];
  if (s.has_secret) parts.push("HMAC secret set");
  return parts.join(" · ");
}

function RuleRow(props: {
  rule: AlertRule;
  onSave: (rule: AlertRule, patch: UpdateAlertRuleRequest) => Promise<void>;
  onToast: (msg: string) => void;
}) {
  const [enabled, setEnabled] = createSignal(() => props.rule.enabled);
  const [threshold, setThreshold] = createSignal(() =>
    props.rule.threshold_value !== undefined && props.rule.threshold_value !== null
      ? String(props.rule.threshold_value)
      : "",
  );
  const [cooldown, setCooldown] = createSignal(() => String(props.rule.cooldown_sec));
  const [saving, setSaving] = createSignal(false);
  let savingInFlight = false;

  const meta = createMemo(() => RULE_META[props.rule.rule_key] ?? { label: props.rule.rule_key });
  const bounds = createMemo(() => alertRuleThresholdBounds(props.rule.rule_key));
  const hasThreshold = createMemo(
    () => props.rule.threshold_value !== undefined && props.rule.threshold_value !== null,
  );

  const handleSave = async (e: SubmitEvent) => {
    e.preventDefault();
    if (saving() || savingInFlight) return;

    const cdRaw = cooldown().trim();
    const cdParsed = Number(cdRaw);
    if (cdRaw === "" || !Number.isFinite(cdParsed) || cdParsed < 0 || cdParsed > 604800) {
      props.onToast(`${meta().label}: cooldown must be between 0 and 604800 seconds`);
      return;
    }

    const patch: UpdateAlertRuleRequest = {
      enabled: enabled(),
      cooldown_sec: Math.round(cdParsed),
    };

    if (hasThreshold()) {
      const thRaw = threshold().trim();
      const thParsed = Number(thRaw);
      const b = bounds();
      const unit = meta().thresholdUnit ?? "";
      if (thRaw === "" || !Number.isFinite(thParsed)) {
        props.onToast(`${meta().label}: threshold is required`);
        return;
      }
      if (b && (thParsed < b.min || thParsed > b.max)) {
        props.onToast(`${meta().label}: threshold must be between ${b.min}${unit} and ${b.max}${unit}`);
        return;
      }
      patch.threshold_value = thParsed;
    }

    savingInFlight = true;
    setSaving(true);
    try {
      await props.onSave(props.rule, patch);
    } finally {
      savingInFlight = false;
      setSaving(false);
    }
  };

  return (
    <form
      onSubmit={handleSave}
      class="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-zinc-800 bg-zinc-950/60 px-3.5 py-2.5 text-xs"
    >
      <label class="flex min-w-[180px] items-center gap-2 font-medium text-zinc-200">
        <input type="checkbox" checked={enabled()} onChange={(e) => setEnabled(e.currentTarget.checked)} />
        <span>{meta().label}</span>
      </label>

      <div class="flex flex-wrap items-center gap-2">
        <Show when={hasThreshold()}>
          <label class="flex items-center gap-1.5 text-zinc-400">
            <span>Threshold</span>
            <input
              type="number"
              step="any"
              required
              min={bounds()?.min}
              max={bounds()?.max}
              aria-label={`${meta().label} threshold`}
              value={threshold()}
              onInput={(e) => setThreshold(e.currentTarget.value)}
              class="w-20 rounded border border-zinc-700 bg-zinc-900 px-2 py-1 font-mono text-zinc-100"
            />
            <Show when={meta().thresholdUnit}>{(u) => <span>{u()}</span>}</Show>
          </label>
        </Show>

        <label class="flex items-center gap-1.5 text-zinc-400">
          <span>Cooldown (s)</span>
          <input
            type="number"
            required
            min="0"
            max="604800"
            aria-label={`${meta().label} cooldown`}
            value={cooldown()}
            onInput={(e) => setCooldown(e.currentTarget.value)}
            class="w-20 rounded border border-zinc-700 bg-zinc-900 px-2 py-1 font-mono text-zinc-100"
          />
        </label>

        <button
          type="submit"
          disabled={saving()}
          class="rounded-md border border-zinc-700 bg-zinc-800 px-2.5 py-1 text-zinc-200 hover:bg-zinc-700 disabled:opacity-50"
        >
          {saving() ? "Saving..." : "Save"}
        </button>
      </div>
    </form>
  );
}

export function AlertsView(props: { refreshSignal?: number; onToast: (msg: string) => void }) {
  const [channels, setChannels] = createSignal<AlertChannel[]>([]);
  const [rules, setRules] = createSignal<AlertRule[]>([]);
  const [events, setEvents] = createSignal<AlertEvent[]>([]);
  const [kind, setKind] = createSignal<AlertChannelKind>("telegram");
  const [name, setName] = createSignal("");
  const [fieldA, setFieldA] = createSignal("");
  const [fieldB, setFieldB] = createSignal("");
  const [revealSecret, setRevealSecret] = createSignal(false);
  const [adding, setAdding] = createSignal(false);
  const [testingIds, setTestingIds] = createSignal<string[]>([]);

  // Inline channel edit state
  const [editingChannelId, setEditingChannelId] = createSignal<string | null>(null);
  const [editName, setEditName] = createSignal("");
  const [editChatOrUrl, setEditChatOrUrl] = createSignal("");
  const [editSecret, setEditSecret] = createSignal("");
  const [editClearSecret, setEditClearSecret] = createSignal(false);
  const [revealEditSecret, setRevealEditSecret] = createSignal(false);
  const [savingEdit, setSavingEdit] = createSignal(false);

  // Initial load on mount
  onSettled(() => {
    let stale = false;
    Promise.all([api.listAlertChannels(), api.listAlertRules(), api.listAlertEvents()])
      .then(([c, r, e]) => {
        if (stale) return;
        setChannels(c.channels);
        setRules(r.rules);
        setEvents(e.events);
      })
      .catch((err) => {
        if (!stale) {
          props.onToast(err instanceof Error ? err.message : "Failed to load alerts");
        }
      });
    return () => {
      stale = true;
    };
  });

  // Live WS alert refreshes ONLY update alert history so unsaved RuleRow edits stay intact
  let lastRefreshSig: number | undefined;
  createEffect(
    () => props.refreshSignal ?? 0,
    (sig) => {
      if (lastRefreshSig === undefined || sig === lastRefreshSig) {
        lastRefreshSig = sig;
        return;
      }
      lastRefreshSig = sig;
      let stale = false;
      api
        .listAlertEvents()
        .then((e) => {
          if (!stale) setEvents(e.events);
        })
        .catch(() => {});
      return () => {
        stale = true;
      };
    },
  );

  const handleAdd = async (e: SubmitEvent) => {
    e.preventDefault();
    if (adding()) return;
    const trimmedName = name().trim();
    const trimmedA = fieldA().trim();
    const trimmedB = fieldB().trim();

    let payload: CreateAlertChannelRequest;
    if (kind() === "telegram") {
      payload = {
        kind: "telegram",
        name: trimmedName,
        config: { bot_token: trimmedA, chat_id: trimmedB },
        enabled: true,
      };
    } else if (kind() === "discord") {
      payload = {
        kind: "discord",
        name: trimmedName,
        config: { webhook_url: trimmedA },
        enabled: true,
      };
    } else {
      payload = {
        kind: "webhook",
        name: trimmedName,
        config: trimmedB ? { url: trimmedA, secret: trimmedB } : { url: trimmedA },
        enabled: true,
      };
    }

    setAdding(true);
    try {
      const res = await api.createAlertChannel(payload);
      setChannels((prev) => [...prev, res.channel]);
      setName("");
      setFieldA("");
      setFieldB("");
      setRevealSecret(false);
      props.onToast("Alert channel added");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Failed to create channel");
    } finally {
      setAdding(false);
    }
  };

  const handleToggleEnabled = async (ch: AlertChannel) => {
    try {
      const res = await api.updateAlertChannel(ch.id, { enabled: !ch.enabled });
      setChannels((prev) => prev.map((c) => (c.id === ch.id ? res.channel : c)));
      props.onToast(res.channel.enabled ? "Channel enabled" : "Channel disabled");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Failed to update channel");
    }
  };

  const startEditChannel = (ch: AlertChannel) => {
    setEditingChannelId(ch.id);
    setEditName(ch.name);
    setEditChatOrUrl(ch.kind === "telegram" ? ch.config_summary.chat_id ?? "" : "");
    setEditSecret("");
    setEditClearSecret(false);
    setRevealEditSecret(false);
  };

  const cancelEditChannel = () => {
    setEditingChannelId(null);
    setEditName("");
    setEditChatOrUrl("");
    setEditSecret("");
    setEditClearSecret(false);
    setRevealEditSecret(false);
  };

  const saveEditChannel = async (ch: AlertChannel) => {
    if (savingEdit()) return;
    setSavingEdit(true);
    try {
      let configPatch: AlertChannelConfigPatch | undefined;
      const secretVal = editSecret().trim();
      const nonSecretVal = editChatOrUrl().trim();

      if (ch.kind === "telegram") {
        const patch: { chat_id?: string; bot_token?: string } = {};
        if (nonSecretVal) patch.chat_id = nonSecretVal;
        if (secretVal) patch.bot_token = secretVal;
        if (Object.keys(patch).length > 0) configPatch = patch;
      } else if (ch.kind === "discord") {
        if (secretVal) configPatch = { webhook_url: secretVal };
      } else {
        const patch: { url?: string; secret?: string; clear_secret?: boolean } = {};
        if (nonSecretVal) patch.url = nonSecretVal;
        if (editClearSecret()) {
          patch.clear_secret = true;
        } else if (secretVal) {
          patch.secret = secretVal;
        }
        if (Object.keys(patch).length > 0) configPatch = patch;
      }

      const payload: UpdateAlertChannelRequest = {
        name: editName().trim() || ch.name,
      };
      if (configPatch) {
        payload.config = configPatch;
      }

      const res = await api.updateAlertChannel(ch.id, payload);
      setChannels((prev) => prev.map((c) => (c.id === ch.id ? res.channel : c)));
      cancelEditChannel();
      props.onToast("Alert channel updated");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Failed to update channel");
    } finally {
      setSavingEdit(false);
    }
  };

  const isTesting = (id: string) => testingIds().includes(id);

  const handleTest = async (id: string) => {
    if (isTesting(id)) return;
    setTestingIds((prev) => [...prev, id]);
    try {
      await api.testAlertChannel(id);
      props.onToast("Test alert delivered!");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Test delivery failed");
    } finally {
      setTestingIds((prev) => prev.filter((item) => item !== id));
    }
  };

  const handleDelete = async (ch: AlertChannel) => {
    if (!window.confirm(`Delete alert channel "${ch.name}"?`)) return;
    try {
      await api.deleteAlertChannel(ch.id);
      if (editingChannelId() === ch.id) cancelEditChannel();
      setChannels((prev) => prev.filter((c) => c.id !== ch.id));
      props.onToast("Alert channel deleted");
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Delete failed");
    }
  };

  const handleSaveRule = async (rule: AlertRule, patch: UpdateAlertRuleRequest) => {
    try {
      const res = await api.updateAlertRule(rule.rule_key, patch);
      setRules((prev) => prev.map((r) => (r.rule_key === rule.rule_key ? res.rule : r)));
      props.onToast(`Saved rule: ${RULE_META[rule.rule_key]?.label ?? rule.rule_key}`);
    } catch (err) {
      props.onToast(err instanceof Error ? err.message : "Failed to update alert rule");
    }
  };

  const fieldAIsSecret = createMemo(() => kind() === "telegram" || kind() === "discord");
  const fieldBIsSecret = createMemo(() => kind() === "webhook");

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
              <For each={channels()} keyed={(ch) => ch.id}>
                {(ch) => (
                  <div class="rounded-xl border border-zinc-800 bg-zinc-950/60 px-4 py-3 text-xs">
                    <div class="flex flex-wrap items-center justify-between gap-2">
                      <div>
                        <div class="flex items-center gap-2">
                          <span class="font-semibold text-zinc-100">{ch().name}</span>
                          <span class="rounded bg-zinc-800 px-1.5 py-0.5 font-mono text-[10px] uppercase text-zinc-300">
                            {ch().kind}
                          </span>
                          <span
                            class={`rounded px-1.5 py-0.5 text-[10px] font-medium ${
                              ch().enabled
                                ? "bg-emerald-500/20 text-emerald-300"
                                : "bg-zinc-800 text-zinc-400"
                            }`}
                          >
                            {ch().enabled ? "Enabled" : "Disabled"}
                          </span>
                        </div>
                        <p class="mt-1 font-mono text-[11px] text-zinc-400">{summarizeChannel(ch())}</p>
                      </div>

                      <div class="flex flex-wrap items-center gap-1.5">
                        <button
                          type="button"
                          onClick={() => void handleToggleEnabled(ch())}
                          class="rounded-md border border-zinc-700 bg-zinc-800 px-2.5 py-1 text-zinc-200 hover:bg-zinc-700"
                        >
                          {ch().enabled ? "Disable" : "Enable"}
                        </button>
                        <button
                          type="button"
                          onClick={() =>
                            editingChannelId() === ch().id ? cancelEditChannel() : startEditChannel(ch())
                          }
                          class="rounded-md border border-zinc-700 bg-zinc-800 px-2.5 py-1 text-zinc-200 hover:bg-zinc-700"
                        >
                          {editingChannelId() === ch().id ? "Cancel" : "Edit"}
                        </button>
                        <button
                          type="button"
                          disabled={isTesting(ch().id)}
                          onClick={() => void handleTest(ch().id)}
                          class="rounded-md border border-zinc-700 bg-zinc-800 px-2.5 py-1 text-zinc-200 hover:bg-zinc-700 disabled:opacity-50"
                        >
                          {isTesting(ch().id) ? "Sending..." : "Send Test"}
                        </button>
                        <button
                          type="button"
                          onClick={() => void handleDelete(ch())}
                          class="rounded-md border border-rose-900/70 bg-rose-950/50 px-2.5 py-1 text-rose-300 hover:bg-rose-950"
                        >
                          Delete
                        </button>
                      </div>
                    </div>

                    <Show when={editingChannelId() === ch().id}>
                      <div class="mt-3 space-y-2.5 border-t border-zinc-800 pt-3">
                        <div>
                          <label class="block text-zinc-400">Channel Name</label>
                          <input
                            type="text"
                            aria-label="Edit channel name"
                            value={editName()}
                            onInput={(e) => setEditName(e.currentTarget.value)}
                            class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-900 px-2.5 py-1.5 text-zinc-100"
                          />
                        </div>

                        <Show when={ch().kind !== "discord"}>
                          <div>
                            <label class="block text-zinc-400">
                              {ch().kind === "telegram" ? "Chat ID" : "Webhook URL (leave blank to keep current)"}
                            </label>
                            <input
                              type="text"
                              aria-label={ch().kind === "telegram" ? "Edit chat ID" : "Edit webhook URL"}
                              value={editChatOrUrl()}
                              placeholder={ch().kind === "webhook" ? ch().config_summary.webhook_host : ""}
                              onInput={(e) => setEditChatOrUrl(e.currentTarget.value)}
                              class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-900 px-2.5 py-1.5 font-mono text-zinc-100"
                            />
                          </div>
                        </Show>

                        <div>
                          <div class="flex items-center justify-between">
                            <label class="text-zinc-400">
                              {ch().kind === "telegram"
                                ? "New Bot Token (leave blank to keep existing)"
                                : ch().kind === "discord"
                                  ? "New Discord Webhook URL (leave blank to keep existing)"
                                  : "New HMAC Secret (leave blank to keep existing)"}
                            </label>
                            <button
                              type="button"
                              onClick={() => setRevealEditSecret((v) => !v)}
                              class="text-[11px] text-zinc-400 hover:text-zinc-200"
                            >
                              {revealEditSecret() ? "Hide" : "Reveal"}
                            </button>
                          </div>
                          <input
                            type={revealEditSecret() ? "text" : "password"}
                            aria-label="Edit channel secret"
                            autocomplete="off"
                            disabled={editClearSecret()}
                            placeholder="•••••••• (preserved if empty)"
                            value={editSecret()}
                            onInput={(e) => setEditSecret(e.currentTarget.value)}
                            class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-900 px-2.5 py-1.5 font-mono text-zinc-100 disabled:opacity-40"
                          />
                        </div>

                        <Show when={ch().kind === "webhook" && ch().config_summary.has_secret}>
                          <label class="flex items-center gap-2 text-zinc-400">
                            <input
                              type="checkbox"
                              checked={editClearSecret()}
                              onChange={(e) => {
                                const checked = e.currentTarget.checked;
                                setEditClearSecret(checked);
                                if (checked) setEditSecret("");
                              }}
                            />
                            Clear stored HMAC secret
                          </label>
                        </Show>

                        <div class="flex justify-end gap-2">
                          <button
                            type="button"
                            onClick={cancelEditChannel}
                            class="rounded-md border border-zinc-700 bg-zinc-800 px-3 py-1 text-zinc-300 hover:bg-zinc-700"
                          >
                            Cancel
                          </button>
                          <button
                            type="button"
                            disabled={savingEdit()}
                            onClick={() => void saveEditChannel(ch())}
                            class="rounded-md bg-emerald-500 px-3 py-1 font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
                          >
                            {savingEdit() ? "Saving..." : "Save Changes"}
                          </button>
                        </div>
                      </div>
                    </Show>
                  </div>
                )}
              </For>
            </div>
          </Show>
        </div>

        <div class="rounded-2xl border border-zinc-800 bg-zinc-900/50 p-5">
          <h2 class="text-sm font-semibold text-zinc-100">Alert Rules &amp; Thresholds</h2>
          <Show
            when={rules().length > 0}
            fallback={<p class="mt-3 text-xs text-zinc-400">No alert rules loaded.</p>}
          >
            <div class="mt-3 space-y-2">
              <For each={rules()} keyed={(r) => r.rule_key}>
                {(rule) => <RuleRow rule={rule()} onSave={handleSaveRule} onToast={props.onToast} />}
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
              <For each={events()} keyed={(ev) => ev.id}>
                {(ev) => (
                  <li class="rounded-lg border border-zinc-800 bg-zinc-950/50 px-3 py-2">
                    <div class="flex justify-between text-[11px] text-zinc-400">
                      <span class="font-mono uppercase text-amber-300">{ev().rule_key}</span>
                      <span>{new Date(ev().created_at).toLocaleString()}</span>
                    </div>
                    <p class="mt-1 text-zinc-200">{ev().message}</p>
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
          <label class="block text-zinc-400" for="alert-provider">
            Provider
          </label>
          <select
            id="alert-provider"
            value={kind()}
            onChange={(e) => {
              setKind(e.currentTarget.value as AlertChannelKind);
              setFieldA("");
              setFieldB("");
              setRevealSecret(false);
            }}
            class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-zinc-100"
          >
            <option value="telegram">Telegram Bot</option>
            <option value="discord">Discord Webhook</option>
            <option value="webhook">Generic HMAC Webhook</option>
          </select>
        </div>

        <div>
          <label class="block text-zinc-400" for="alert-name">
            Channel Name
          </label>
          <input
            id="alert-name"
            type="text"
            required
            placeholder="e.g. Phone Ops"
            value={name()}
            onInput={(e) => setName(e.currentTarget.value)}
            class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-zinc-100"
          />
        </div>

        <div>
          <div class="flex items-center justify-between">
            <label class="block text-zinc-400" for="alert-field-a">
              {kind() === "telegram" ? "Bot Token" : kind() === "discord" ? "Discord Webhook URL" : "Webhook URL"}
            </label>
            <Show when={fieldAIsSecret()}>
              <button
                type="button"
                onClick={() => setRevealSecret((v) => !v)}
                class="text-[11px] text-zinc-400 hover:text-zinc-200"
              >
                {revealSecret() ? "Hide" : "Reveal"}
              </button>
            </Show>
          </div>
          <input
            id="alert-field-a"
            type={fieldAIsSecret() && !revealSecret() ? "password" : "text"}
            autocomplete={fieldAIsSecret() ? "off" : "url"}
            required
            value={fieldA()}
            onInput={(e) => setFieldA(e.currentTarget.value)}
            class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 font-mono text-zinc-100"
          />
        </div>

        <Show when={kind() !== "discord"}>
          <div>
            <div class="flex items-center justify-between">
              <label class="block text-zinc-400" for="alert-field-b">
                {kind() === "telegram" ? "Chat ID" : "Optional HMAC Secret"}
              </label>
              <Show when={fieldBIsSecret()}>
                <button
                  type="button"
                  onClick={() => setRevealSecret((v) => !v)}
                  class="text-[11px] text-zinc-400 hover:text-zinc-200"
                >
                  {revealSecret() ? "Hide" : "Reveal"}
                </button>
              </Show>
            </div>
            <input
              id="alert-field-b"
              type={fieldBIsSecret() && !revealSecret() ? "password" : "text"}
              autocomplete={fieldBIsSecret() ? "off" : undefined}
              required={kind() === "telegram"}
              value={fieldB()}
              onInput={(e) => setFieldB(e.currentTarget.value)}
              class="mt-1 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 font-mono text-zinc-100"
            />
          </div>
        </Show>

        <button
          type="submit"
          disabled={adding()}
          class="w-full rounded-lg bg-emerald-500 px-3 py-2 font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
        >
          {adding() ? "Adding..." : "Add Channel"}
        </button>
      </form>
    </div>
  );
}
