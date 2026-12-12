import { useState, type FormEvent } from "react";
import { ApiError, api } from "../../api";
import { useI18n } from "../../lib/i18n";
import { validateCredentials } from "./sipAccounts";
import { Button, Input, message } from "../ui";

const setupErrors = new Map([
  ["sip_invalid", "请检查通话设备、监听地址、允许的网段和服务器域名。"],
  ["sip_busy", "SIP 分机正在通话，请在通话结束后保存。"],
  ["sip_password_required", "更改分机号或首次配置时，请设置分机密码。"],
  ["sip_revision_conflict", "SIP 设置已变更，请重新加载后再编辑。"],
  ["sip_save_failed", "保存 SIP 设置失败，请重试。"],
  ["https_required", "请通过 HTTPS 打开 VoCat，再管理 SIP 分机。"],
]);

function privateIPv4(value: string) {
  const parts = value.split(".");
  if (parts.length !== 4 || parts.some((part) => !/^(0|[1-9]\d{0,2})$/.test(part) || Number(part) > 255)) return null;
  const [a, b, c, d] = parts.map(Number);
  const minBits = a === 10 || a === 127 ? 8 : a === 172 && b >= 16 && b <= 31 ? 12 : a === 192 && b === 168 ? 16 : 0;
  return minBits ? { address: (a << 24) | (b << 16) | (c << 8) | d, minBits } : null;
}

type SIPBinding = {
  deviceId: string;
  listenIp: string;
  lan: string;
  serverName: string;
  extension: string;
  port: number;
  revision: string;
};

type SetupProps = { deviceId: string; onReady: () => void; existing?: SIPBinding };

function initialDraft(deviceId: string, existing?: SIPBinding) {
  const host = window.location.hostname;
  return {
    deviceId,
    listenIp: existing?.listenIp ?? (privateIPv4(host) ? host : ""),
    lan: existing?.lan ?? "",
    serverName: existing?.serverName === existing?.listenIp ? "" : existing?.serverName ?? "",
    port: String(existing?.port ?? 5061),
    extension: existing?.extension ?? "6001",
    password: "",
  };
}

type SetupDraft = ReturnType<typeof initialDraft>;

function validate(draft: SetupDraft, existing?: SIPBinding) {
  if (!draft.deviceId) return "请选择设备";
  const ip = privateIPv4(draft.listenIp);
  if (!ip) return "监听地址必须是本机的私有或回环 IPv4 地址。";
  const cidr = /^([^/]+)\/(\d{1,2})$/.exec(draft.lan);
  const subnet = cidr && privateIPv4(cidr[1]);
  const bits = Number(cidr?.[2]);
  if (!subnet || bits < subnet.minBits || bits > 32 || (subnet.address >>> (32 - bits)) !== (ip.address >>> (32 - bits))) {
    return "请填写包含监听地址的私有或回环网段，使用 CIDR 格式。";
  }
  if (draft.serverName && (draft.serverName.length > 253 ||
    draft.serverName.split(".").some((label) => !/^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/i.test(label)))) {
    return "请输入有效的服务器域名，不含协议或端口。";
  }
  if (!/^[0-9]{1,5}$/.test(draft.port) || Number(draft.port) < 1 || Number(draft.port) > 65535) {
    return "监听端口应为 1 至 65535 的整数。";
  }
  return existing ? "" : validateCredentials(draft.extension, draft.password);
}

export function SIPSetup({ deviceId, onReady, existing }: SetupProps) {
  const { t } = useI18n();
  const [editing, setEditing] = useState(false);
  if (!existing) return <SetupForm deviceId={deviceId} onReady={onReady} />;
  return (
    <div className="space-y-3 border-t border-gray-200 pt-4 dark:border-white/10">
      <Button size="small" aria-expanded={editing} onClick={() => setEditing(!editing)}>
        {t(editing ? "取消编辑" : "修改监听设置")}
      </Button>
      {editing && <SetupForm deviceId={deviceId} existing={existing} onReady={() => { setEditing(false); onReady(); }} />}
    </div>
  );
}

function SetupForm({ deviceId, onReady, existing }: SetupProps) {
  const { t } = useI18n();
  const [draft, setDraft] = useState(() => initialDraft(deviceId, existing));
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  function edit(changes: Partial<SetupDraft>) {
    setDraft((current) => ({ ...current, ...changes }));
    setError("");
  }

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (saving) return;
    const values = { ...draft, listenIp: draft.listenIp.trim(), lan: draft.lan.trim(), serverName: draft.serverName.trim() };
    const invalid = validate(values, existing);
    if (invalid) {
      setError(invalid);
      return;
    }
    setError("");
    setSaving(true);
    try {
      await api("/settings/sip/setup", {
        method: "POST", body: { ...values, password: existing ? undefined : values.password, port: Number(values.port), revision: existing?.revision },
      });
      edit({ password: "" });
      message.success(t(existing ? "监听设置已保存，分机仍处于停用状态。" : "SIP 分机已创建，当前已停用。请配置证书后再启用。"));
      onReady();
    } catch (reason) {
      const detail = reason instanceof ApiError ? setupErrors.get(reason.code) : undefined;
      setError(detail || "保存 SIP 设置失败，请重试。");
      setSaving(false);
    }
  }

  return (
    <form onSubmit={submit} noValidate autoComplete="off" className="space-y-4">
      <p className="rounded-lg bg-gray-50 px-4 py-3 dark:bg-white/5">
        {t(existing ? "原有证书会保留。若更改域名或地址，请确认服务端证书仍然匹配。" : "新分机默认使用 TLS、mTLS 和 SRTP。创建后先配置证书，再启用分机。")}
      </p>
      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
        <div className="space-y-1.5">
          <label htmlFor="sip-setup-listen">{t("监听地址")}</label>
          <Input id="sip-setup-listen" value={draft.listenIp} placeholder="192.168.1.1" disabled={saving}
            onChange={(event) => edit({ listenIp: event.target.value })} />
        </div>
        <div className="space-y-1.5">
          <label htmlFor="sip-setup-lan">{t("允许的网段")}</label>
          <Input id="sip-setup-lan" value={draft.lan} placeholder="192.168.1.0/24" disabled={saving}
            onChange={(event) => edit({ lan: event.target.value })} />
        </div>
        <div className="space-y-1.5 sm:col-span-2">
          <label htmlFor="sip-setup-server">{t("SIP 服务器域名（可选）")}</label>
          <Input id="sip-setup-server" value={draft.serverName} placeholder="sip.example.net" autoCapitalize="none" spellCheck={false}
            aria-describedby="sip-setup-server-hint" disabled={saving} onChange={(event) => edit({ serverName: event.target.value })} />
          <p id="sip-setup-server-hint" className="text-xs text-gray-500 dark:text-gray-400">
            {t("留空将使用监听地址。服务端证书应包含此域名或 IP 地址。")}
          </p>
        </div>
        <div className="space-y-1.5">
          <label htmlFor="sip-setup-port">{t(existing ? "新的监听端口" : "监听端口")}</label>
          <Input id="sip-setup-port" inputMode="numeric" value={draft.port} disabled={saving} onChange={(event) => edit({ port: event.target.value })} />
        </div>
        {!existing && <>
          <div className="space-y-1.5">
            <label htmlFor="sip-setup-extension">{t("分机号")}</label>
            <Input id="sip-setup-extension" inputMode="numeric" value={draft.extension} disabled={saving} onChange={(event) => edit({ extension: event.target.value })} />
          </div>
          <div className="space-y-1.5 sm:col-span-2">
            <label htmlFor="sip-setup-password">{t("分机密码")}</label>
            <Input id="sip-setup-password" type="password" value={draft.password} autoComplete="new-password" autoCapitalize="none" spellCheck={false}
              disabled={saving} placeholder={t("请设置分机密码")}
              aria-describedby="sip-setup-password-hint" onChange={(event) => edit({ password: event.target.value })} />
            <p id="sip-setup-password-hint" className="text-xs text-gray-500 dark:text-gray-400">
              {t("密码长度为 16 至 256 字节。修改分机号时需重新输入密码。")}
            </p>
          </div>
        </>}
      </div>
      <div className="flex flex-wrap items-center gap-3">
        <Button variant="primary" type="submit" loading={saving} disabled={saving}>{t(existing ? "保存监听设置" : "创建 SIP 分机")}</Button>
        {error && <p role="alert" className="text-red-700 dark:text-red-300">{t(error)}</p>}
      </div>
    </form>
  );
}
