import { Option, Select } from "@mui/joy";
import { Button } from "@usememos/mui";
import copy from "copy-to-clipboard";
import { useCallback, useEffect, useState } from "react";
import { toast } from "react-hot-toast";
import { useTranslate } from "@/utils/i18n";

const endpoint = `${import.meta.env.VITE_API_ENDPOINT ?? window.location.origin}/api/v1/relay-tests`;
const columns = [
  "ranking",
  "model",
  "score",
  "last-10-average",
  "week-average",
  "latency",
  "speed",
  "usage",
  "last-test",
  "actions",
] as const;
interface Relay {
  id: string;
  name: string;
  url: string;
  model: string;
  interval_seconds: number;
  tested_at: number;
  latency_ms: number;
  first_token_ms: number;
  tokens_per_second: number;
  input_tokens: number;
  output_tokens: number;
  score: number;
  last_10_average_score: number | null;
  week_average_score: number | null;
  error?: string;
}

export default function RelayTestSection() {
  const t = useTranslate();
  const [relays, setRelays] = useState<Relay[]>([]);
  const [name, setName] = useState("");
  const [url, setUrl] = useState("");
  const [key, setKey] = useState("");
  const [model, setModel] = useState("");
  const [models, setModels] = useState<string[]>([]);
  const [editing, setEditing] = useState("");
  const [interval, setInterval] = useState(900);
  const [busy, setBusy] = useState("");
  const load = useCallback(async () => {
    const response = await fetch(endpoint, { credentials: "include" });
    if (!response.ok) throw new Error();
    setRelays((await response.json()).relays);
  }, []);
  useEffect(() => {
    void load().catch(() => toast.error(t("setting.relay-test-section.load-failed")));
    const timer = window.setInterval(() => {
      void load().catch(() => undefined);
    }, 15000);
    return () => window.clearInterval(timer);
  }, [load, t]);
  const reset = () => {
    setEditing("");
    setName("");
    setUrl("");
    setKey("");
    setModel("");
    setModels([]);
    setInterval(900);
  };
  const discover = async () => {
    if (busy || !url.trim() || (!key.trim() && !editing)) return;
    setBusy("models");
    try {
      let token = key;
      if (!token.trim() && editing) {
        const response = await fetch(`${endpoint}/${encodeURIComponent(editing)}/key`, { credentials: "include", cache: "no-store" });
        if (!response.ok) throw new Error();
        token = ((await response.json()) as { key: string }).key;
      }
      const response = await fetch(`${endpoint}/models`, {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ url, key: token }),
      });
      if (!response.ok) throw new Error();
      const available = (await response.json()).models as string[];
      setModels(available);
      if (!available.includes(model)) setModel(available.find((name) => name.startsWith("gpt-")) ?? available[0] ?? "");
      if (!available.length) toast.error(t("setting.relay-test-section.no-models"));
    } catch {
      toast.error(t("setting.relay-test-section.models-failed"));
    } finally {
      setBusy("");
    }
  };
  const create = async () => {
    setBusy("create");
    try {
      const response = await fetch(editing ? `${endpoint}/${encodeURIComponent(editing)}` : endpoint, {
        method: editing ? "PATCH" : "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name, url, key, model, interval_seconds: interval }),
      });
      if (!response.ok) throw new Error();
      reset();
      await load();
    } catch {
      toast.error(t("setting.relay-test-section.save-failed"));
    } finally {
      setBusy("");
    }
  };
  const copyKey = async (id: string) => {
    setBusy(`copy:${id}`);
    try {
      const response = await fetch(`${endpoint}/${encodeURIComponent(id)}/key`, { credentials: "include", cache: "no-store" });
      if (!response.ok) throw new Error();
      const { key } = (await response.json()) as { key: string };
      if (!copy(key)) throw new Error();
      toast.success(t("setting.relay-test-section.key-copied"));
    } catch {
      toast.error(t("setting.relay-test-section.copy-failed"));
    } finally {
      setBusy("");
    }
  };
  const action = async (id: string, run: boolean) => {
    if (!run && !window.confirm(t("setting.relay-test-section.delete-confirm"))) return;
    setBusy(id);
    try {
      const response = await fetch(`${endpoint}/${encodeURIComponent(id)}${run ? "/run" : ""}`, {
        method: run ? "POST" : "DELETE",
        credentials: "include",
      });
      if (response.status === 429 || response.status === 409) {
        toast.error(t("setting.relay-test-section.wait"));
        return;
      }
      if (!response.ok) throw new Error();
      if (!run && editing === id) reset();
      await load();
    } catch {
      toast.error(t("setting.relay-test-section.action-failed"));
    } finally {
      setBusy("");
    }
  };
  const inputClass = "w-full rounded border border-gray-300 dark:border-zinc-600 bg-transparent px-3 py-2 text-sm";
  return (
    <div className="w-full flex flex-col gap-4 py-2">
      <div>
        <p className="font-medium">{t("setting.relay-test")}</p>
        <p className="text-sm text-gray-500">{t("setting.relay-test-section.description")}</p>
      </div>
      <div className="grid gap-2 sm:grid-cols-2">
        <label>
          {t("setting.relay-test-section.name")}
          <input className={inputClass} maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />
        </label>
        <label>
          {t("setting.relay-test-section.url")}
          <input
            className={inputClass}
            placeholder="https://example.com/v1"
            value={url}
            onChange={(e) => {
              setUrl(e.target.value);
              setModels([]);
              setModel("");
            }}
          />
        </label>
        <label>
          API Key
          <input
            className={inputClass}
            type="password"
            autoComplete="off"
            placeholder={editing ? t("setting.relay-test-section.keep-key") : "API Key"}
            value={key}
            onChange={(e) => {
              setKey(e.target.value);
              setModels([]);
              setModel("");
            }}
          />
        </label>
        <label>
          {t("setting.relay-test-section.model")}
          <Select
            aria-label={t("setting.relay-test-section.model")}
            placeholder={t("setting.relay-test-section.select-model")}
            disabled={(!!busy && busy !== "models") || !url.trim() || (!key.trim() && !editing)}
            value={model || null}
            onChange={(_, value) => setModel(value ?? "")}
            onListboxOpenChange={(open) => {
              if (open) void discover();
            }}
          >
            {busy === "models" && (
              <Option disabled value="">
                {t("setting.relay-test-section.working")}
              </Option>
            )}
            {models.map((m) => (
              <Option key={m} value={m}>
                {m}
              </Option>
            ))}
          </Select>
        </label>
        <select
          aria-label={t("setting.relay-test-section.schedule")}
          className={inputClass}
          value={interval}
          onChange={(e) => setInterval(Number(e.target.value))}
        >
          <option value={0}>{t("setting.relay-test-section.schedule-off")}</option>
          <option value={900}>{t("setting.relay-test-section.every-minutes", { minutes: 15 })}</option>
          {[1, 6, 12, 24].map((hours) => (
            <option key={hours} value={hours * 3600}>
              {t("setting.relay-test-section.every-hours", { hours })}
            </option>
          ))}
        </select>
        <Button disabled={!!busy || !name.trim() || !url.trim() || (!editing && !key.trim()) || !model.trim()} onClick={create}>
          {t(editing ? "setting.relay-test-section.save" : "setting.relay-test-section.add")}
        </Button>
        {editing && (
          <Button disabled={!!busy} onClick={reset}>
            {t("setting.relay-test-section.cancel")}
          </Button>
        )}
      </div>
      <p className="text-xs text-gray-500">{t("setting.relay-test-section.scoring")}</p>
      <div className="w-full overflow-x-auto">
        <table className="w-full text-sm text-left">
          <thead>
            <tr>
              {columns.map((column) => (
                <th key={column} className="pr-3 whitespace-nowrap">
                  {t(`setting.relay-test-section.${column}`)}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {relays.map((relay, index) => (
              <tr key={relay.id} className="border-t border-gray-200 dark:border-zinc-700">
                <td className="py-2 pr-3">
                  {index + 1}. {relay.name}
                  <span className="block text-xs text-gray-500 break-all">{relay.url}</span>
                </td>
                <td className="pr-3">{relay.model}</td>
                <td className="pr-3">{relay.tested_at ? relay.score.toFixed(1) : "—"}</td>
                <td className="pr-3">{relay.last_10_average_score?.toFixed(1) ?? "—"}</td>
                <td className="pr-3">{relay.week_average_score?.toFixed(1) ?? "—"}</td>
                <td className="pr-3">{relay.tested_at && !relay.error ? `${relay.latency_ms} / ${relay.first_token_ms} ms` : "—"}</td>
                <td className="pr-3">
                  {relay.tested_at && !relay.error && relay.tokens_per_second > 0 ? `${relay.tokens_per_second.toFixed(1)} token/s` : "—"}
                </td>
                <td className="pr-3">{relay.tested_at ? `${relay.input_tokens} / ${relay.output_tokens}` : "—"}</td>
                <td className="pr-3">
                  {relay.tested_at ? new Date(relay.tested_at * 1000).toLocaleString() : t("setting.relay-test-section.untested")}
                  {relay.error && <span className="block text-red-500">{relay.error}</span>}
                </td>
                <td className="whitespace-nowrap">
                  <button disabled={!!busy} onClick={() => action(relay.id, true)}>
                    {busy === relay.id ? t("setting.relay-test-section.working") : t("setting.relay-test-section.test")}
                  </button>
                  {" · "}
                  <button
                    disabled={!!busy}
                    onClick={() => {
                      setEditing(relay.id);
                      setName(relay.name);
                      setUrl(relay.url);
                      setKey("");
                      setModel(relay.model);
                      setModels([relay.model]);
                      setInterval(relay.interval_seconds);
                    }}
                  >
                    {t("setting.relay-test-section.edit")}
                  </button>
                  {" · "}
                  <button disabled={!!busy} onClick={() => copyKey(relay.id)}>
                    {t("setting.relay-test-section.copy-key")}
                  </button>
                  {" · "}
                  <button disabled={!!busy} onClick={() => action(relay.id, false)}>
                    {t("setting.relay-test-section.delete")}
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        {relays.length === 0 && <p className="py-4 text-gray-500">{t("setting.relay-test-section.empty")}</p>}
      </div>
    </div>
  );
}
