import { useEffect, useState, type FormEvent } from "react";
import { ApiError, api } from "../../api";
import { tf, useI18n } from "../../lib/i18n";
import { Button, Input, Modal, Switch, Tag, Textarea, confirmDialog } from "../ui";
import type { SIPAccount } from "./sipAccounts";

const endpoint = "/settings/yak-push/devices";

type Subscription = {
  id: string;
  name: string;
  callsEnabled: boolean;
  smsEnabled: boolean;
  previewBody: boolean;
  extensions: string[];
};

type Receiver = Subscription & {
  callbackEnabled: boolean;
  lastReportAt?: string;
  maskedConfig?: { token: string; alertToken: string };
};

type Registry = { callbackAvailable: boolean; devices: Receiver[] };
type Action = "copy" | "rotate" | "revoke" | "remove";
type Gates = { callsEnabled: boolean; smsEnabled: boolean; previewBody: boolean };
type Draft = Subscription & { configJson: string };

const warnings = {
  rotate: ["重置并复制", "旧地址会立即失效。请在这台设备的 YakPhone 中保存新地址。"],
  revoke: ["撤销回调", "旧地址会立即失效。此设备将停止自动更新来电 Token，保留已保存的推送配置。"],
  remove: ["移除接收设备", "这台设备将停止接收推送，回调地址也会失效。SIP 分机和其他设备不受影响。"],
} as const;

const errors = new Map([
  ["invalid_yak_device", "请检查设备名称、分机和导出的 JSON。"],
  ["duplicate_yak_device", "这台设备已添加。请编辑原来的设备。"],
  ["yak_device_limit", "最多可添加 16 台接收设备。"],
  ["yak_device_not_found", "设备已移除，请刷新设备列表。"],
  ["yak_callback_unavailable", "当前部署未启用 HTTPS 回调。"],
]);

function errorText(error: unknown) {
  return (error instanceof ApiError && errors.get(error.code)) || "操作失败，请刷新设备列表后重试。";
}

function receiverName(device: Receiver, t: (text: string) => string) {
  return device.id === "primary" && device.name === "主设备" ? t("主设备") : device.name;
}

function ReceiverForm({ device, accounts, gates, onSave, onClose }: {
  device?: Receiver;
  accounts: SIPAccount[];
  gates: Gates;
  onSave: (registry: Registry) => void;
  onClose: () => void;
}) {
  const { t } = useI18n();
  const [draft, setDraft] = useState<Draft>(() => ({
    id: device?.id ?? "", name: device?.name ?? "", configJson: "",
    callsEnabled: device?.callsEnabled ?? true, smsEnabled: device?.smsEnabled ?? true,
    previewBody: device?.previewBody ?? false, extensions: device?.extensions ?? [],
  }));
  const [all, setAll] = useState(!draft.extensions.length);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  // Preserve an explicit subscription even if its account is currently unavailable.
  const choices = [...new Set([...accounts.map(account => account.extension), ...(device?.extensions ?? [])])];
  const name = draft.name.trim();
  const configJson = draft.configJson.trim();
  const valid = name && [...name].length <= 40 && (device || configJson) && (all || draft.extensions.length > 0);

  async function submit(event: FormEvent) {
    event.preventDefault();
    if (saving || !valid) return;
    if (configJson) {
      try {
        const value = JSON.parse(configJson);
        if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error();
      } catch {
        setError("请粘贴 YakPhone 导出的完整 JSON 对象。");
        return;
      }
    }
    setSaving(true);
    setError("");
    try {
      const result = await api<Registry>(endpoint, {
        method: "PUT", cache: "no-store",
        body: { ...draft, name, configJson, extensions: all ? [] : draft.extensions },
      });
      onSave(result);
    } catch (err) {
      setError(errorText(err));
      setSaving(false);
    }
  }

  return (
    <Modal open title={t(device ? "编辑接收设备" : "添加接收设备")} closeOnOverlay={false}
      onClose={() => { if (!saving) onClose(); }}>
      <form className="space-y-4 text-sm" onSubmit={submit} autoComplete="off">
        <label className="block space-y-1.5">
          <span>{t("设备名称")}</span>
          <Input value={draft.name} required disabled={saving} autoFocus autoComplete="off"
            placeholder={t("例如，客厅 iPad")} onChange={event => setDraft({ ...draft, name: event.target.value })} />
          {[...name].length > 40 && <span className="text-xs text-red-600">{t("设备名称最多 40 个字符。")}</span>}
        </label>
        {device?.id === "primary" ? (
          <p className="text-xs text-gray-500 dark:text-gray-400">{t("如需更换主设备凭据，请在上方的主设备配置中导入 JSON。")}</p>
        ) : (
          <div className="space-y-1.5">
            <label htmlFor="yak-receiver-json">{t("此设备的 YakPhone 配置 JSON")}</label>
            <Textarea id="yak-receiver-json" rows={4} className="font-mono" autoComplete="off" autoCapitalize="none"
              spellCheck={false} required={!device} value={draft.configJson} disabled={saving}
              onChange={event => setDraft({ ...draft, configJson: event.target.value })} />
            <p className="text-xs text-gray-500 dark:text-gray-400">{t(device
              ? "留空保留凭据。更换凭据后，请重新复制回调地址并在 YakPhone 中更新。"
              : "请从这台设备的 YakPhone 导出完整 JSON，每台设备的凭据不同。")}</p>
          </div>
        )}
        <fieldset disabled={saving} className="space-y-2">
          <legend className="font-medium">{t("订阅分机")}</legend>
          <label className="flex items-center gap-2">
            <input type="checkbox" checked={all} onChange={event => setAll(event.target.checked)} disabled={!choices.length} />
            {t("所有分机（含以后新增的分机）")}
          </label>
          {!all && (
            <div className="flex flex-wrap gap-x-4 gap-y-2 rounded-lg border border-gray-200 p-3 dark:border-white/10">
              {choices.map(ext => {
                const account = accounts.find(row => row.extension === ext);
                return (
                  <label key={ext} className="flex min-w-0 items-center gap-2">
                    <input type="checkbox" checked={draft.extensions.includes(ext)}
                      onChange={event => setDraft({ ...draft, extensions: event.target.checked
                        ? [...draft.extensions, ext] : draft.extensions.filter(saved => saved !== ext) })} />
                    <span className="break-all">{ext}{account?.deviceId && " · " + account.deviceId}</span>
                  </label>
                );
              })}
              {!draft.extensions.length && <p className="w-full text-xs text-amber-700 dark:text-amber-300">{t("请至少选择一个分机。")}</p>}
            </div>
          )}
          <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">{t("订阅只控制推送。SIP 注册和会话仍按分机处理。")}</p>
        </fieldset>
        <div className="space-y-3 border-t border-gray-200 pt-3 dark:border-white/10">
          {([["callsEnabled", "来电唤醒"], ["smsEnabled", "短信提醒"], ["previewBody", "锁屏预览短信正文"]] as const).map(([key, label]) => (
            <div className="flex items-center justify-between gap-2" key={key}>
              <span>{t(label)} {!gates[key] && <span className="text-xs text-amber-700 dark:text-amber-300">{t("总开关已关闭")}</span>}</span>
              <Switch ariaLabel={t(label)} checked={draft[key]} disabled={saving || (key === "previewBody" && !draft.smsEnabled)}
                onChange={value => setDraft({ ...draft, [key]: value })} />
            </div>
          ))}
          <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">{t("锁屏预览可能包含验证码。短信内容会通过 APNs 发送，不使用 push_secret 加密。")}</p>
        </div>
        {error && <p role="alert" className="text-red-700 dark:text-red-300">{t(error)}</p>}
        <div className="flex flex-wrap justify-end gap-2">
          <Button onClick={onClose} disabled={saving}>{t("取消")}</Button>
          <Button type="submit" variant="primary" loading={saving} disabled={!valid}>{t("保存接收设备")}</Button>
        </div>
      </form>
    </Modal>
  );
}

function ManualCopy({ url, onClose }: { url: string; onClose: () => void }) {
  const { t } = useI18n();
  const [visible, setVisible] = useState(false);
  useEffect(() => {
    const timer = window.setTimeout(onClose, 60000);
    window.addEventListener("pagehide", onClose);
    return () => { window.clearTimeout(timer); window.removeEventListener("pagehide", onClose); };
  }, [onClose]);
  return (
    <Modal open title={t("手动复制回调地址")} onClose={onClose}>
      <div className="space-y-3 text-sm">
        <p>{t("浏览器未允许自动复制。回调地址包含密钥，请在私密环境中查看。窗口将在一分钟后关闭。")}</p>
        {visible ? (
          <Textarea aria-label={t("回调地址")} value={url} readOnly autoFocus rows={4} onFocus={event => event.target.select()}
            autoComplete="off" className="break-all font-mono text-xs" spellCheck={false} />
        ) : <Button onClick={() => setVisible(true)}>{t("显示回调地址")}</Button>}
        <div className="text-right"><Button onClick={onClose}>{t("关闭")}</Button></div>
      </div>
    </Modal>
  );
}

export function YakPushDevices({ accounts, gates, revision }: {
  accounts: SIPAccount[];
  gates: Gates;
  revision: number;
}) {
  const { t, lang } = useI18n();
  const [registry, setRegistry] = useState<Registry | null>(null);
  const [reload, setReload] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [edit, setEdit] = useState<Receiver | "new" | null>(null);
  const [manualUrl, setManualUrl] = useState("");

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    setBusy(true);
    setError("");
    void api<Registry>(endpoint, { cache: "no-store", signal }).then(result => {
      if (!signal.aborted) setRegistry(Array.isArray(result?.devices) ? result : null);
    }).catch(err => {
      if (signal.aborted) return;
      if (err instanceof ApiError && err.status === 404) setRegistry(null);
      else setError("读取接收设备失败，请重试。");
    }).finally(() => { if (!signal.aborted) setBusy(false); });
    return () => controller.abort();
  }, [reload, revision]);

  async function act(device: Receiver, action: Action) {
    if (busy) return;
    if (action !== "copy") {
      const [label, warning] = warnings[action];
      if (!await confirmDialog(t(warning), t(label) + " · " + receiverName(device, t),
        { type: "danger", confirmText: t(label) })) return;
    }
    setError("");
    setNotice("");
    setBusy(true);
    try {
      // Never retain the private URL in the device list or include it in a request URL.
      const { devices, callbackAvailable, callbackUrl } = await api<Registry & { callbackUrl?: string }>(endpoint, {
        method: "POST", cache: "no-store", body: { id: device.id, action },
      });
      setRegistry({ devices, callbackAvailable });
      if (action === "copy" || action === "rotate") {
        if (!callbackUrl || !callbackUrl.startsWith("https://")) throw new Error();
        try {
          await navigator.clipboard.writeText(callbackUrl);
          setNotice("回调地址已复制，请在对应设备的 YakPhone 中粘贴并保存。");
        } catch {
          setManualUrl(callbackUrl);
        }
      } else setNotice(action === "remove" ? "接收设备已移除。" : "回调地址已撤销。");
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  if (!registry && !error) return null;
  return (
    <section aria-labelledby="yak-devices-heading" className="space-y-3 border-t border-gray-200 pt-5 text-sm text-gray-700 dark:border-white/10 dark:text-gray-200">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 id="yak-devices-heading" className="font-semibold text-gray-900 dark:text-gray-100">{t("Apple 接收设备")}</h3>
        <div className="flex flex-wrap gap-2">
          <Button disabled={busy} onClick={() => { setNotice(""); setReload(n => n + 1); }}>{t("刷新设备列表")}</Button>
          {registry && <Button variant="primary" plain disabled={busy || registry.devices.length >= 16}
            onClick={() => setEdit("new")}>{t("添加接收设备")}</Button>}
        </div>
      </div>
      {registry && (
        <>
          <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">{t("每台设备使用独立的回调地址。在 YakPhone「我的 → Token 上报」中粘贴到「回调 URL」，保存后点「发送当前 Token」。地址含密钥，请勿分享。")}</p>
          <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">{t("回调只更新来电 voip_token。短信 alert_token 或 push_secret 变更后，请重新导入这台设备的 JSON。")}</p>
          {!registry.callbackAvailable && <p className="text-xs text-amber-700 dark:text-amber-300">{t("当前部署未启用 HTTPS 回调。")}</p>}
          {registry.devices.length > 1 && (
            <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">{t("多设备模式下，即使分机在线，各订阅设备也会收到短信推送。Yak 会话记录可通过 iCloud 同步。")}</p>
          )}
          {registry.devices.map(device => {
            const name = receiverName(device, t);
            const report = device.lastReportAt ? new Date(device.lastReportAt) : null;
            const calls = device.callsEnabled && gates.callsEnabled;
            const sms = device.smsEnabled && gates.smsEnabled;
            const preview = sms && device.previewBody && gates.previewBody;
            return (
              <article aria-label={name} key={device.id} className="space-y-2 rounded-lg border border-gray-200 p-3 dark:border-white/10">
                <div className="flex flex-wrap items-center gap-2">
                  <h4 className="min-w-0 break-all font-semibold">{name}</h4>
                  {device.id === "primary" && name !== t("主设备") && <Tag type="primary">{t("主设备")}</Tag>}
                  {calls && <Tag type="success">{t("来电唤醒")}</Tag>}
                  {sms && <Tag type="success">{t(preview ? "短信预览" : "短信提醒")}</Tag>}
                  {!calls && !sms && <Tag>{t("推送已关闭")}</Tag>}
                </div>
                <div className="space-y-1 text-xs leading-5 text-gray-500 dark:text-gray-400">
                  <p className="break-words">{t("订阅分机")}　{device.extensions?.length ? device.extensions.join(" · ") : t("所有分机")}</p>
                  {device.maskedConfig && <p className="break-all font-mono">token {device.maskedConfig.token}　alert_token {device.maskedConfig.alertToken}</p>}
                  <p>{device.callbackEnabled ? t("回调已启用") : t("回调未启用")} · {report && !Number.isNaN(report.valueOf())
                    ? tf("最近上报 {time}", { time: report.toLocaleString(lang === "zh" ? "zh-CN" : "en-US") }) : t("尚未上报")}</p>
                </div>
                <div className="flex flex-wrap gap-2">
                  {registry.callbackAvailable && <Button variant="primary" disabled={busy} onClick={() => void act(device, "copy")}>
                    {t(device.callbackEnabled ? "复制回调地址" : "生成并复制回调地址")}
                  </Button>}
                  <Button disabled={busy} onClick={() => setEdit(device)}>{t("编辑")}</Button>
                  {device.callbackEnabled && registry.callbackAvailable && (
                    <Button disabled={busy} onClick={() => void act(device, "rotate")}>{t("重置并复制")}</Button>
                  )}
                  {device.callbackEnabled && <Button disabled={busy} onClick={() => void act(device, "revoke")}>{t("撤销回调")}</Button>}
                  {device.id !== "primary" && <Button variant="danger" plain disabled={busy} onClick={() => void act(device, "remove")}>{t("移除接收设备")}</Button>}
                </div>
              </article>
            );
          })}
          {registry.devices.length >= 16 && <p>{t("最多可添加 16 台接收设备。")}</p>}
        </>
      )}
      {error && <p role="alert" className="text-red-700 dark:text-red-300">{t(error)}</p>}
      {notice && <p role="status" className="text-green-700 dark:text-green-300">{t(notice)}</p>}
      {edit && <ReceiverForm device={edit === "new" ? undefined : edit} accounts={accounts} gates={gates}
        onClose={() => setEdit(null)} onSave={saved => {
          setRegistry(saved);
          setEdit(null);
          setError("");
          setNotice("接收设备已保存。");
        }} />}
      {manualUrl && <ManualCopy url={manualUrl} onClose={() => setManualUrl("")} />}
    </section>
  );
}
