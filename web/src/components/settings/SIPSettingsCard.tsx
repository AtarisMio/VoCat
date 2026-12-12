import { useEffect, useState, type FormEvent } from "react";
import { ArrowSyncRegular, CallRegular } from "@fluentui/react-icons";
import { ApiError, api } from "../../api";
import { useI18n } from "../../lib/i18n";
import { Button, Input, StatusDot, Switch, confirmDialog } from "../ui";
import { CardDecor, CardIcon, CardTitle } from "./Cards";
import { SIPCertificates } from "./SIPCertificates";
import { SIPSetup } from "./SIPSetup";
import { Link } from "react-router-dom";
import type { DeviceListItem } from "../../types";
import { httpsRequired, saveErrors, sipAccounts, type SIPSettings } from "./sipAccounts";

type SIPDraft = Pick<SIPSettings, "enabled" | "transport" | "srtp" | "mtls"> & { port: string };
type Props = {
  devices: DeviceListItem[] | null;
  devicesFailed: boolean;
  onLoaded: (saved: SIPSettings | null) => void;
};

const endpoint = "/settings/sip";

function draftFor({ enabled, port, transport, srtp, mtls }: SIPSettings): SIPDraft {
  return { enabled, port: String(port), transport, srtp, mtls };
}

export function SIPSettingsCard({ devices, devicesFailed, onLoaded }: Props) {
  const { t } = useI18n();
  const secure = window.location.protocol === "https:";
  const [saved, setSaved] = useState<SIPSettings | null>(null);
  const [draft, setDraft] = useState<SIPDraft | null>(null);
  const [reload, setReload] = useState(0);
  const [loading, setLoading] = useState(secure);
  const [saving, setSaving] = useState(false);
  const [updatingCertificate, setUpdatingCertificate] = useState(false);
  const [error, setError] = useState("");
  const [applied, setApplied] = useState(false);

  useEffect(() => { onLoaded(saved); }, [onLoaded, saved]);
  useEffect(() => {
    if (window.location.hash === "#sip") document.getElementById("sip")?.scrollIntoView();
  }, []);
  useEffect(() => {
    if (!secure) return;
    const controller = new AbortController();
    setLoading(true);
    setApplied(false);
    setError("");
    void api<SIPSettings>(endpoint, { cache: "no-store", signal: controller.signal }).then((data) => {
      if (controller.signal.aborted) return;
      setSaved(data);
      setDraft(data.configured ? draftFor(data) : null);
    }).catch((reason) => {
      if (controller.signal.aborted) return;
      setError(reason instanceof ApiError && reason.code === "https_required" ? httpsRequired : "读取 SIP 设置失败，请重新加载。");
    }).finally(() => {
      if (!controller.signal.aborted) setLoading(false);
    });
    return () => controller.abort();
  }, [reload, secure]);

  function edit(changes: Partial<SIPDraft>) {
    setDraft((current) => current && { ...current, ...changes });
    setApplied(false);
    setError("");
  }

  const tls = draft?.transport === "tls";
  const warnings: string[] = [];
  if (draft && !tls) {
    warnings.push("UDP 会以明文传输 SIP 信令和通话音频。");
  } else if (draft) {
    if (!draft.srtp) warnings.push("关闭 SRTP 后，通话音频将以明文传输。");
    if (!draft.mtls) warnings.push("关闭 mTLS 后，客户端只需分机号和密码即可注册。");
  }
  const disabled = !secure || saving || loading || updatingCertificate;

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!saved || !draft || disabled) return;
    if (!/^[0-9]{1,5}$/.test(draft.port) || Number(draft.port) < 1 || Number(draft.port) > 65535) {
      setError("监听端口应为 1 至 65535 的整数。");
      return;
    }
    const downgrade = (saved.transport === "tls" && !tls) || (saved.srtp && !draft.srtp) || (saved.mtls && !draft.mtls);
    if (downgrade && !await confirmDialog(
      warnings.map((warning) => t(warning)).join(" "),
      t("确认降低 SIP 安全设置？"),
      { confirmText: t("仍然保存"), type: "warning" },
    )) return;
    setError("");
    setApplied(false);
    setSaving(true);
    try {
      const result = await api<SIPSettings>(endpoint, {
        method: "PUT",
        body: { ...draft, extension: saved.extension, port: Number(draft.port), revision: saved.revision },
      });
      setSaved(result);
      setDraft(draftFor(result));
      setApplied(true);
    } catch (reason) {
      const detail = reason instanceof ApiError ? saveErrors.get(reason.code) : undefined;
      setError(detail || "保存 SIP 设置失败，请重试。");
    } finally {
      setSaving(false);
    }
  }

  const statusLabel = !saved?.enabled ? "已停用" : saved.running ? "SIP 服务运行中" : "SIP 服务未运行";
  const accounts = sipAccounts(saved);
  const deviceIds = new Set([...accounts.map(row => row.deviceId), ...(devices ?? []).map(device => device.id)]);
  return (
    <section id="sip" className="scroll-mt-6 ui-card group relative overflow-hidden p-6 sm:p-8 lg:col-span-2" aria-labelledby="sip-settings-title">
      <CardDecor />
      <div className="relative z-10 space-y-5 text-sm text-gray-700 dark:text-gray-200">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div id="sip-settings-title" className="flex items-center gap-3">
            <CardIcon><CallRegular className="text-[24px]" /></CardIcon>
            <CardTitle title={t("SIP 分机")} subtitle={t("使用 YakPhone 等 SIP 客户端接听来电")} />
          </div>
          {secure && (
            <div className="flex flex-wrap items-center gap-3">
              {saved?.configured && (
                <span role="status" className="flex items-center gap-2 text-xs">
                  <StatusDot tone={!saved.enabled ? "neutral" : !saved.running ? "danger" : "success"} animated={false} />
                  {t(statusLabel)}
                </span>
              )}
              <Button size="small" loading={loading} disabled={disabled} icon={<ArrowSyncRegular />} onClick={() => setReload((value) => value + 1)}>
                {t("重新加载")}
              </Button>
            </div>
          )}
        </div>
        {!secure && <p role="alert" className="text-amber-800 dark:text-amber-300">{t(httpsRequired)}</p>}
        {saved && (saved.configured || saved.setupAvailable) && (
          <div className="space-y-2">
            <p>{t("在设备管理的配置页设置各设备的分机号和密码。所有分机共用端口、加密设置和 mTLS 证书，同时可接通一通电话。")}</p>
            {devicesFailed && <p role="alert">{t("设备列表加载失败")}</p>}
            {devices && !devicesFailed && !deviceIds.size && <Link to="/devices" className="text-sky-600 hover:underline">{t("请先在设备管理中添加设备。")}</Link>}
            <div className="grid gap-2 sm:grid-cols-2 lg:grid-cols-3">
              {Array.from(deviceIds, id => {
                const account = accounts.find(row => row.deviceId === id);
                const device = devices?.find(row => row.id === id);
                const label = !account ? "配置分机" : !account.enabled || !saved.enabled ? "已停用"
                  : account.registered ? "分机已注册" : "等待分机注册";
                return (
                  <Link key={id} to={`/devices?device=${encodeURIComponent(id)}&tab=config#sip-device`}
                    className="flex min-w-0 flex-wrap items-center justify-between gap-1 rounded-lg border border-gray-200 px-3 py-2 hover:border-sky-500 dark:border-white/15">
                    <span className="break-all font-medium">{device?.name || id}{account && <span className="ml-2 font-mono">{account.extension}</span>}</span>
                    <span className="text-xs text-sky-700 dark:text-sky-300">{t(label)}</span>
                  </Link>
                );
              })}
            </div>
          </div>
        )}
        {saved && !saved.configured && !saved.setupAvailable && <p>{t("当前部署未配置 SIP 分机。")}</p>}
        {draft && saved && (
          <form onSubmit={save} noValidate autoComplete="off" className="space-y-5">
            <div className="flex flex-wrap items-center gap-x-6 gap-y-2 rounded-lg bg-gray-50 px-4 py-3 dark:bg-white/5">
              <div className="flex items-center gap-2 font-medium">
                <Switch ariaLabel={t("启用 SIP 服务")} checked={draft.enabled} disabled={disabled} onChange={(enabled) => edit({ enabled })} />
                {t("启用 SIP 服务")}
              </div>
              <dl className="flex min-w-0 flex-wrap gap-x-6 gap-y-1 text-xs">
                {[[t("监听地址"), saved.listenIp], [t(saved.publicMtls ? "允许的内网网段" : "允许的网段"), saved.lan]].map(([label, value]) => (
                  <div key={label} className="flex min-w-0 gap-2">
                    <dt className="shrink-0 text-gray-500 dark:text-gray-400">{label}</dt>
                    <dd className="break-all font-mono">{value}</dd>
                  </div>
                ))}
              </dl>
            </div>
            {saved.publicMtls && (
              <div role="note" aria-labelledby="sip-public-title" className="space-y-1 rounded-lg bg-sky-50 px-4 py-3 text-xs leading-5 text-sky-900 dark:bg-sky-900/30 dark:text-sky-100">
                <p id="sip-public-title" className="text-sm font-medium">{t("允许公网 IPv4 接入")}</p>
                <p>{t("公网模式下，TLS 1.3 双向认证（mTLS）和 SDES-SRTP 媒体加密均不可关闭。")}</p>
                <p id="sip-public-port-hint">{t("SIP 信令使用 TCP，通话音频使用 UDP，两者共用同一端口号。修改端口后，请同步更新防火墙中的 TCP 和 UDP 规则。")}</p>
              </div>
            )}
            <div className="flex flex-wrap items-center gap-x-8 gap-y-3">
              <div className="flex items-center gap-3">
                <label htmlFor="sip-port" className="shrink-0">{t("监听端口")}</label>
                <Input id="sip-port" className="!w-24" value={draft.port} inputMode="numeric" disabled={disabled}
                  aria-describedby={saved.publicMtls ? "sip-public-port-hint" : undefined}
                  onChange={(event) => edit({ port: event.target.value })} />
              </div>
              <div className="flex items-center gap-3">
                <label htmlFor="sip-transport">{t("传输协议")}</label>
                <select id="sip-transport" className="h-8 rounded-lg border border-[#dcdfe6] bg-white px-3 outline-sky-500 dark:border-white/15 dark:bg-gray-900"
                  value={draft.transport} disabled={disabled || saved.publicMtls}
                  onChange={(event) => {
                    const useTLS = event.target.value === "tls";
                    edit({ transport: useTLS ? "tls" : "udp", mtls: useTLS && saved.mtlsAvailable, srtp: useTLS });
                  }}>
                  <option value="tls" disabled={!saved.tlsAvailable}>TLS</option>
                  <option value="udp" disabled={saved.publicMtls}>UDP</option>
                </select>
              </div>
              <div className="flex items-center gap-2">
                <Switch ariaLabel={t("媒体加密 (SDES-SRTP)")} checked={draft.srtp} disabled={disabled || saved.publicMtls || !tls} onChange={(srtp) => edit({ srtp })} />
                {t("媒体加密 (SDES-SRTP)")}
              </div>
              <div className="flex items-center gap-2">
                <Switch ariaLabel={t("双向认证 (mTLS)")} checked={draft.mtls} disabled={disabled || saved.publicMtls || !tls || !saved.mtlsAvailable} onChange={(mtls) => edit({ mtls })} />
                {t("双向认证 (mTLS)")}
              </div>
            </div>
            {!saved.tlsAvailable && <p className="text-xs">{t("配置服务端证书和私钥后即可选择 TLS。")}</p>}
            {tls && draft.mtls && !saved.publicMtls && <p className="text-xs">{t("mTLS 需要 TLS 1.3。请在客户端选择对应的证书。")}</p>}
            {tls && !saved.mtlsAvailable && <p className="text-xs">{t("配置客户端 CA 后即可开启 mTLS。")}</p>}
            {warnings.length > 0 && <p className="text-xs text-amber-800 dark:text-amber-300">{warnings.map((item) => t(item)).join(" ")}</p>}
            <div className="flex flex-wrap items-center gap-3">
              <Button type="submit" variant="primary" loading={saving} disabled={disabled}>{t("保存 SIP 设置")}</Button>
              {applied && <p role="status" className="text-green-700 dark:text-green-300">{t("SIP 设置已应用。")}</p>}
            </div>
          </form>
        )}
        {error && <p role="alert" className="text-red-700 dark:text-red-300">{t(error)}</p>}
        {saved?.setupAvailable && saved.configured && !saved.enabled && (
          <SIPSetup key={saved.revision} deviceId={saved.deviceId} existing={saved} onReady={() => setReload((value) => value + 1)} />
        )}
        {saved?.configured && (
          <SIPCertificates key={`${saved.revision}-${reload}`} saved={saved} disabled={disabled}
            onBusy={setUpdatingCertificate} onApplied={(result) => {
              // Certificate changes are independent of unsaved listener settings.
              setSaved(result);
              setApplied(false);
            }} />
        )}
        {saved?.configured && saved.enabled && (
          <div className="space-y-1.5 border-t border-gray-200 pt-4 dark:border-white/10">
            <h4 className="font-medium">{t("YakPhone 当前连接参数")}</h4>
            <p className="break-all font-mono">{saved.transport === "tls" && saved.serverName ? saved.serverName : saved.listenIp}:{saved.port} · {saved.transport.toUpperCase()} · {saved.srtp ? "SDES-SRTP" : "RTP"}</p>
            <p className="text-xs text-gray-500 dark:text-gray-400">
              {t("用户名和认证用户名均填对应的分机号，密码填该设备的分机密码。")}
              {saved.mtls && <> {t("请在客户端选择已签发的客户端证书及私钥。")}</>}
            </p>
          </div>
        )}
      </div>
    </section>
  );
}
