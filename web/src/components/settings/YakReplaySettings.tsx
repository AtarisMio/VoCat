import { useEffect, useState, type FormEvent } from "react";
import { api } from "../../api";
import { tf, useI18n } from "../../lib/i18n";
import { Button } from "../ui/Button";
import { Input } from "../ui/Input";
import { Switch } from "../ui/Switch";

const endpoint = "/settings/yak-push/replay";
const limits = [
  { key: "retentionDays", label: "保留天数", max: 90 },
  { key: "perDeviceLimit", label: "每台设备上限（条）", max: 2000 },
  { key: "pollSeconds", label: "检查间隔（秒）", max: 300 },
  { key: "batchSize", label: "每批条数", max: 50 },
] as const;
const defaults = {
  autoReplay: true, previewBody: false, retryUnconfirmed: false, retentionDays: 7, perDeviceLimit: 200, pollSeconds: 2, batchSize: 8,
};
type Settings = Omit<typeof defaults, "previewBody"> & { pendingCount: number; previewBody?: boolean };
type Draft = Pick<Settings, "autoReplay" | "retryUnconfirmed" | "previewBody"> & Record<typeof limits[number]["key"], number | "">;

function inRange(value: number | "", max: number) {
  return typeof value === "number" && Number.isInteger(value) && value >= 1 && value <= max;
}

export function YakReplaySettings({ onPreviewChange }: { onPreviewChange: (enabled: boolean) => void }) {
  const { t } = useI18n();
  const [saved, setSaved] = useState<Settings | null>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [reload, setReload] = useState(0);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const values = draft ?? saved;
  // Older servers reject additional settings, even when restoring defaults.
  const supportsPreview = typeof saved?.previewBody === "boolean";
  const previewBody = values?.previewBody ?? saved?.previewBody ?? defaults.previewBody;
  const valid = values && limits.every(({ key, max }) => inRange(values[key], max));
  const reducing = saved && draft && valid &&
    (Number(draft.retentionDays) < saved.retentionDays || Number(draft.perDeviceLimit) < saved.perDeviceLimit);

  useEffect(() => {
    onPreviewChange(saved?.previewBody === true);
  }, [saved?.previewBody, onPreviewChange]);

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    void api<Settings>(endpoint, { cache: "no-store", signal }).then(result => {
      if (!signal.aborted) setSaved(result);
    }).catch(() => {
      if (!signal.aborted) setError("读取补发设置失败，请重试。");
    }).finally(() => {
      if (!signal.aborted) setLoading(false);
    });
    return () => controller.abort();
  }, [reload]);

  function refresh() {
    setError("");
    setNotice("");
    setLoading(true);
    setReload(value => value + 1);
  }

  function edit(next: Draft, hint = "") {
    setDraft(next);
    setError("");
    setNotice(hint);
  }

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!draft || !valid || loading || saving) return;
    const { autoReplay, retentionDays, perDeviceLimit, pollSeconds, batchSize, retryUnconfirmed } = draft;
    setSaving(true);
    setError("");
    setNotice("");
    try {
      const result = await api<Settings>(endpoint, {
        method: "PUT",
        body: {
          autoReplay, retentionDays, perDeviceLimit, pollSeconds, batchSize, retryUnconfirmed,
          ...(supportsPreview ? { previewBody } : {}),
        },
      });
      setSaved(result);
      setDraft(null);
      setNotice("补发设置已保存。");
    } catch {
      setError("保存补发设置失败，请重试。");
    } finally {
      setSaving(false);
    }
  }

  return (
    <form className="space-y-4 border-t border-gray-200 pt-5 text-sm text-gray-700 dark:border-white/10 dark:text-gray-200"
      aria-labelledby="yak-replay-title" onSubmit={save}>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 id="yak-replay-title" className="font-semibold text-gray-900 dark:text-gray-100">{t("离线短信补发")}</h3>
        {saved && (
          <div className="flex items-center gap-2">
            <span role="status" className="rounded-md bg-sky-50 px-2 py-1 text-xs font-medium tabular-nums text-sky-800 dark:bg-sky-900/30 dark:text-sky-200">
              {tf("待发 {count} 条", { count: saved.pendingCount })}
            </span>
            <Button size="small" onClick={refresh} loading={loading} disabled={saving}>{t("刷新待发数")}</Button>
          </div>
        )}
      </div>
      {!values ? (
        loading ? <p role="status">{t("正在读取补发设置…")}</p> : <Button size="small" onClick={refresh}>{t("重新加载")}</Button>
      ) : (
        <>
          <div className="flex items-start justify-between gap-4">
            <div className="space-y-1">
              <p className="font-medium">{t("自动补发")}</p>
              <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">{t("分机重新注册后自动补发短信原文。关闭后仍保留待发队列和锁屏提醒，在线分机照常接收新短信。")}</p>
            </div>
            <Switch checked={values.autoReplay} ariaLabel={t("自动补发")} disabled={saving}
              onChange={autoReplay => edit({ ...values, autoReplay })} />
          </div>
          {supportsPreview && (
            <div className="flex items-start justify-between gap-4">
              <div className="space-y-1">
                <p className="font-medium">{t("锁屏预览短信正文")}</p>
                <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">{t("开启后，VoCat 会将收件卡名、发件人和短信正文（含验证码）发给 Apple 推送服务（APNs），这些内容不使用 push_secret 加密。锁屏显示取决于 iOS 通知预览设置。")}</p>
              </div>
              <Switch checked={previewBody} ariaLabel={t("锁屏预览短信正文")} disabled={saving}
                onChange={previewBody => edit({ ...values, previewBody })} />
            </div>
          )}
          <div className="space-y-2">
            <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
              {limits.map(({ key, label, max }) => (
                <div key={key} className="flex min-w-0 flex-col gap-1">
                  <label htmlFor={`yak-${key}`} className="grow text-xs font-medium">{t(label)}</label>
                  <Input type="number" id={`yak-${key}`} min={1} max={max} step={1} required inputMode="numeric"
                    disabled={saving} value={values[key]} aria-invalid={!inRange(values[key], max)}
                    aria-describedby={`yak-${key}-range`}
                    onChange={event => edit({ ...values, [key]: event.target.value === "" ? "" : event.target.valueAsNumber })} />
                  <span id={`yak-${key}-range`} className={inRange(values[key], max)
                    ? "text-xs text-gray-500 dark:text-gray-400" : "text-xs font-medium text-red-700 dark:text-red-300"}>
                    {tf("1 至 {max} 的整数", { max })}
                  </span>
                </div>
              ))}
            </div>
            <p className={reducing ? "rounded-lg bg-amber-50 p-2 text-xs leading-5 text-amber-900 dark:bg-amber-900/30 dark:text-amber-200"
              : "text-xs leading-5 text-gray-500 dark:text-gray-400"}>
              {t("缩短保留时间或降低每台设备的上限后，系统会自动移除超限的待发条目。VoCat 中的原短信会保留。")}
            </p>
          </div>
          <div className="flex items-start justify-between gap-4">
            <div className="space-y-1">
              <p className="font-medium">{t("未确认时重试一次")}</p>
              <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">{t("默认关闭。仅对开启后发送且未收到确认的短信，在分机重新注册后重试一次。你可能会收到重复短信。")}</p>
            </div>
            <Switch checked={values.retryUnconfirmed} ariaLabel={t("未确认时重试一次")} disabled={saving}
              onChange={retryUnconfirmed => edit({ ...values, retryUnconfirmed })} />
          </div>
          <div className="flex flex-wrap gap-2">
            <Button type="submit" variant="primary" disabled={loading || !draft || !valid} loading={saving}>{t("保存补发设置")}</Button>
            <Button disabled={saving} onClick={() => edit(defaults, "已填入默认值，保存后生效。")}>{t("恢复默认")}</Button>
          </div>
        </>
      )}
      {error && <p role="alert" className="text-red-700 dark:text-red-300">{t(error)}</p>}
      {notice && <p role="status" className="text-green-700 dark:text-green-300">{t(notice)}</p>}
    </form>
  );
}
