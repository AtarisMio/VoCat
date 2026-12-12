import type { SIPCertificateState } from "./SIPCertificates";

export type SIPAccount = {
  deviceId: string;
  extension: string;
  enabled: boolean;
  outboundEnabled: boolean;
  passwordSet: boolean;
  registered: boolean;
};

export type SIPSettings = {
  configured: boolean;
  setupAvailable?: boolean;
  certificates?: SIPCertificateState;
  enabled: boolean;
  accountEnabled: boolean;
  outboundEnabled: boolean;
  additionalExtensions?: SIPAccount[];
  running: boolean;
  registered: boolean;
  deviceId: string;
  listenIp: string;
  lan: string;
  extension: string;
  port: number;
  transport: "tls" | "udp";
  srtp: boolean;
  mtls: boolean;
  publicMtls?: boolean;
  tlsAvailable: boolean;
  mtlsAvailable: boolean;
  serverName: string;
  passwordSet: boolean;
  revision: string;
};

const passwordRequired = "更改分机号或首次配置时，请设置分机密码。";
export const httpsRequired = "请通过 HTTPS 打开 VoCat，再管理 SIP 分机。";
export const saveErrors = new Map([
  ["sip_unavailable", "当前部署未配置 SIP 分机。"],
  ["sip_invalid", "请检查分机号、密码、端口和加密选项。"],
  ["sip_password_required", passwordRequired],
  ["sip_busy", "SIP 分机正在通话，请在通话结束后保存。"],
  ["sip_port_unavailable", "无法监听该端口，请检查端口占用或更换端口。"],
  ["sip_tls_invalid", "证书校验失败，请检查服务端证书和客户端 CA。"],
  ["sip_revision_conflict", "SIP 设置已变更，请重新加载后再编辑。"],
  ["https_required", httpsRequired],
]);

export function sipAccounts(settings: SIPSettings | null): SIPAccount[] {
  if (!settings?.configured) return [];
  const { deviceId, extension, passwordSet, registered, accountEnabled, outboundEnabled } = settings;
  return [
    { deviceId, extension, passwordSet, registered, enabled: accountEnabled !== false, outboundEnabled: !!outboundEnabled },
    ...(settings.additionalExtensions ?? []),
  ];
}

export function validateCredentials(extension: string, password: string, saved?: SIPAccount) {
  if (!/^[0-9]{1,16}$/.test(extension)) return "分机号应为 1 至 16 位数字。";
  if (!password) return saved?.passwordSet && saved.extension === extension ? "" : passwordRequired;
  const length = new TextEncoder().encode(password).length;
  if (length < 16 || length > 256 || /[\r\n\0]/.test(password)) {
    return "分机密码需为 16 至 256 字节，且不能包含换行或空字符。";
  }
  return "";
}
