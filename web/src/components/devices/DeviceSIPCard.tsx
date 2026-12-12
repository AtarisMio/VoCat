import { useEffect, useState, type FormEvent } from "react";
import { Link } from "react-router-dom";
import { ApiError, api } from "../../api";
import { tf, useI18n } from "../../lib/i18n";
import { SIPSetup } from "../settings/SIPSetup";
import { httpsRequired, saveErrors, sipAccounts, validateCredentials, type SIPAccount, type SIPSettings } from "../settings/sipAccounts";
import { Button, Input, Switch } from "../ui";

function draftFor(account?: SIPAccount) {
  return {
    extension: account?.extension ?? "",
    password: "",
    enabled: account?.enabled ?? true,
    outboundEnabled: account?.outboundEnabled ?? false,
  };
}

export function DeviceSIPCard({ deviceId }: { deviceId: string }) {
  const { t } = useI18n();
  const secure = window.location.protocol === "https:";
  const [saved, setSaved] = useState<SIPSettings | null>(null);
  const [draft, setDraft] = useState(() => draftFor());
  const [reload, setReload] = useState(0);
  const [loading, setLoading] = useState(secure);
  const [saving, setSaving] = useState(false);
  const [applied, setApplied] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    if (!secure) return;
    const controller = new AbortController();
    setLoading(true);
    setApplied(false);
    setError("");
    void api<SIPSettings>("/settings/sip", { cache: "no-store", signal: controller.signal }).then(data => {
      if (controller.signal.aborted) return;
      setSaved(data);
      setDraft(draftFor(sipAccounts(data).find(row => row.deviceId === deviceId)));
    }).catch(reason => {
      if (controller.signal.aborted) return;
      setError(reason instanceof ApiError && reason.code === "https_required" ? httpsRequired : "读取 SIP 设置失败，请重新加载。");
    }).finally(() => {
      if (!controller.signal.aborted) setLoading(false);
    });
    return () => controller.abort();
  }, [deviceId, reload, secure]);

  useEffect(() => {
    if (window.location.hash === "#sip-device") document.getElementById("sip-device")?.scrollIntoView();
  }, []);

  const accounts = sipAccounts(saved);
  const account = accounts.find(row => row.deviceId === deviceId);
  const needsPassword = !account?.passwordSet || draft.extension !== account.extension;
  const disabled = saving || loading;
  function edit(values: Partial<typeof draft>) {
    setDraft(current => ({ ...current, ...values }));
    setError("");
    setApplied(false);
  }

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (disabled || !secure || !saved?.configured) return;
    const duplicate = accounts.some(row => row.deviceId !== deviceId && row.extension === draft.extension);
    const invalid = duplicate ? "分机号不能重复。" : validateCredentials(draft.extension, draft.password, account);
    if (invalid) {
      setError(invalid);
      return;
    }
    setError("");
    setApplied(false);
    setSaving(true);
    try {
      const result = await api<SIPSettings>("/settings/sip/device", {
        method: "PUT", body: { revision: saved.revision, deviceId, ...draft },
      });
      setSaved(result);
      setDraft(draftFor(sipAccounts(result).find(row => row.deviceId === deviceId)));
      setApplied(true);
    } catch (reason) {
      setError((reason instanceof ApiError && saveErrors.get(reason.code)) || "保存 SIP 设置失败，请重试。");
    } finally {
      setSaving(false);
    }
  }

  return (
    <section id="sip-device" className="min-w-0 scroll-mt-6 space-y-4 rounded-xl border border-gray-200 p-4 text-sm text-gray-700 dark:border-white/10 dark:text-gray-200 lg:col-span-2"
      aria-labelledby="device-sip-title">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 id="device-sip-title" className="font-bold">{t("SIP 分机")} · {deviceId}</h3>
        <div className="flex flex-wrap items-center gap-3">
          <Link className="text-sky-700 hover:underline dark:text-sky-300" to="/settings#sip">{t("SIP 全局设置")}</Link>
          {secure && (saved?.configured || error) && <Button size="small" disabled={disabled} loading={loading}
            onClick={() => setReload(value => value + 1)}>{t("重新加载")}</Button>}
        </div>
      </div>
      {!secure && <p role="alert" className="text-amber-800 dark:text-amber-300">{t(httpsRequired)}</p>}
      {saved && !saved.configured && (saved.setupAvailable
        ? <SIPSetup deviceId={deviceId} onReady={() => setReload(value => value + 1)} />
        : <p>{t("当前部署未配置 SIP 分机。")}</p>)}
      {saved?.configured && (
        <form autoComplete="off" noValidate onSubmit={save} className="space-y-4">
          <div className="space-y-1 text-xs text-gray-600 dark:text-gray-300">
            <p className="break-all font-mono">
              {saved.transport === "tls" && saved.serverName ? saved.serverName : saved.listenIp}:{saved.port}
              {" · "}{saved.transport.toUpperCase()}{saved.mtls && " · mTLS"}{" · "}{saved.srtp ? "SDES-SRTP" : "RTP"}
            </p>
            <p>{t("所有分机共用端口、加密设置和 mTLS 证书。分机设置单独保存。")}</p>
            {!saved.enabled && <p className="text-amber-700 dark:text-amber-300">{t("请在 SIP 全局设置中启用服务。")}</p>}
            {account && <p>{tf("用户名和认证用户名均填 {extension}，密码填分机密码。", { extension: account.extension })}</p>}
          </div>
          <div className="flex flex-wrap items-center gap-x-6 gap-y-3">
            <div className="flex items-center gap-2">
              <Switch checked={draft.enabled} ariaLabel={t("启用分机")} disabled={disabled} onChange={enabled => edit({ enabled })} />
              {t("启用分机")}
            </div>
            <div className="flex items-center gap-2">
              <Switch checked={draft.outboundEnabled} ariaLabel={t("允许外拨")} disabled={disabled || !draft.enabled}
                onChange={outboundEnabled => edit({ outboundEnabled })} />
              {t("允许外拨")}
            </div>
            {account && <span className="text-xs">{t(!saved.enabled || !account.enabled ? "已停用"
              : !saved.running ? "SIP 服务未运行" : account.registered ? "分机已注册" : "等待分机注册")}</span>}
          </div>
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="space-y-1.5">
              <label htmlFor="sip-extension">{t("分机号")}</label>
              <Input id="sip-extension" value={draft.extension} inputMode="numeric" autoComplete="off" disabled={disabled}
                onChange={event => edit({ extension: event.target.value })} />
            </div>
            <div className="space-y-1.5">
              <label htmlFor="sip-password">{t("分机密码")}</label>
              <Input id="sip-password" type="password" value={draft.password} autoComplete="new-password" autoCapitalize="none" spellCheck={false}
                disabled={disabled} placeholder={t(needsPassword ? "请设置分机密码" : "留空则保留原密码")}
                aria-describedby="sip-password-hint" onChange={event => edit({ password: event.target.value })} />
              <p id="sip-password-hint" className="text-xs text-gray-500 dark:text-gray-400">{t("密码长度为 16 至 256 字节。修改分机号时需重新输入密码。")}</p>
            </div>
          </div>
          <div className="flex flex-wrap items-center gap-3">
            <Button variant="primary" type="submit" disabled={disabled} loading={saving}>{t("保存分机设置")}</Button>
            {applied && <p role="status" className="text-green-700 dark:text-green-300">{t("SIP 设置已应用。")}</p>}
          </div>
        </form>
      )}
      {error && <p role="alert" className="text-red-700 dark:text-red-300">{t(error)}</p>}
    </section>
  );
}
