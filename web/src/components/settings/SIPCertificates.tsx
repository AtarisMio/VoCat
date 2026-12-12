import { useState, type FormEvent } from "react";
import { ApiError, api } from "../../api";
import { tf, useI18n } from "../../lib/i18n";
import { Button, Input, Textarea, confirmDialog, message } from "../ui";
import type { SIPSettings } from "./sipAccounts";

type CertificateInfo = { subject: string; issuer: string; expiresAt: string; sha256: string };
export type SIPCertificateState = {
  server?: CertificateInfo;
  serverInvalid?: boolean;
  clientCaInvalid?: boolean;
  clientRoots: CertificateInfo[];
  customServer: boolean;
  customClientCa: boolean;
  canIssue: boolean;
  clientCaPem: string;
};

type Kind = "server" | "client_ca";
type Editor = Kind | "issue" | null;
type Props = {
  saved: SIPSettings;
  disabled: boolean;
  onBusy: (busy: boolean) => void;
  onApplied: (settings: SIPSettings) => void;
};

const hint = "text-xs text-gray-500 dark:text-gray-400";
const fileClass = "mt-1.5 block w-full text-xs file:mr-2 file:cursor-pointer file:rounded-md file:border-0 file:bg-sky-50 file:px-3 file:py-2 file:text-sky-700 dark:file:bg-sky-900 dark:file:text-sky-100";
const invalidPEM = "请检查 PEM 证书和匹配的私钥。证书栏只接受公开证书。";
const invalidPassword = "导出密码需为 12 至 128 个 UTF-8 字节，不含换行、空字符或表情符号。";
const cannotIssue = "当前 CA 无可用的签发私钥。可导入匹配的私钥或生成本地 CA。";
const issueFailed = "签发客户端证书失败，请重试。";
const errors = new Map([
  ["sip_busy", "SIP 分机正在通话，请在通话结束后保存。"],
  ["sip_port_unavailable", "无法监听该端口，请检查端口占用或更换端口。"],
  ["sip_tls_invalid", "证书校验失败，请检查服务端证书和客户端 CA。"],
  ["sip_revision_conflict", "SIP 设置已变更，请重新加载后再编辑。"],
  ["https_required", "请通过 HTTPS 打开 VoCat，再管理 SIP 分机。"],
  ["sip_issuer_unavailable", cannotIssue],
  ["sip_issue_failed", issueFailed],
  ["sip_invalid", invalidPEM],
]);

function download(data: BlobPart, type: string, filename: string) {
  const url = URL.createObjectURL(new Blob([data], { type }));
  const link = document.createElement("a");
  link.href = url;
  link.download = filename;
  link.click();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

function CertificateDetails({ certificate }: { certificate: CertificateInfo }) {
  const { t } = useI18n();
  const expires = new Date(certificate.expiresAt);
  return (
    <div className="space-y-1 break-all text-xs">
      <p className="text-sm font-medium">{certificate.subject}</p>
      <p>{t("签发者")} · {certificate.issuer}</p>
      <p className={expires.getTime() <= Date.now() ? "text-red-600 dark:text-red-300" : ""}>
        {t("到期时间")} · <time dateTime={certificate.expiresAt}>{expires.toLocaleString()}</time>
      </p>
      <details>
        <summary className="cursor-pointer text-sky-700 dark:text-sky-300">{t("SHA-256 指纹")}</summary>
        <code className="block pt-1">{certificate.sha256}</code>
      </details>
    </div>
  );
}

export function SIPCertificates({ saved, disabled, onBusy, onApplied }: Props) {
  const { t } = useI18n();
  const [editor, setEditor] = useState<Editor>(null);
  const [error, setError] = useState("");
  const [paste, setPaste] = useState(false);
  const certs = saved.certificates;
  const roots = certs?.clientRoots ?? [];
  const server = editor === "server";
  const revision = saved.revision;

  function select(next: Editor) {
    setEditor(next);
    setError("");
    setPaste(false);
  }

  async function apply(kind: Kind | "generate_ca", restore: boolean, form?: HTMLFormElement) {
    if (disabled) return;
    setError("");
    const warning = kind === "server"
      ? "更换服务端证书会使 SIP 客户端重新连接。请确认证书包含服务器域名或监听地址。"
      : "这会替换 SIP 信任的客户端 CA。旧证书可能无法再注册，请为客户端重新签发并导入证书。";
    const title = restore ? "移除自定义证书并恢复默认配置？"
      : kind === "generate_ca" ? "生成新的本地客户端 CA？" : "应用证书配置？";
    const extra = restore ? "如无默认证书，此项将变为未配置。" : "";
    if (!await confirmDialog(t(warning) + (extra ? " " + t(extra) : ""), t(title), {
      confirmText: t("确认应用"), type: "warning",
    })) return;

    // Read private material only on explicit submission, never into React state.
    const fields = form && new FormData(form);
    onBusy(true);
    try {
      let certificatePem = "", keyPem = "";
      if (fields) {
        const cert = fields.get("certificate");
        const key = fields.get("key");
        if ((cert instanceof File && cert.size > 256 * 1024) || (key instanceof File && key.size > 64 * 1024)) {
          setError("证书不能超过 256 KiB，私钥不能超过 64 KiB。");
          return;
        }
        certificatePem = cert instanceof File ? await cert.text() : cert ?? "";
        keyPem = key instanceof File ? await key.text() : "";
        if (!certificatePem.includes("-----BEGIN CERTIFICATE-----") || certificatePem.includes("PRIVATE KEY") ||
          (kind === "server" && !keyPem) || (keyPem && !keyPem.includes("PRIVATE KEY-----"))) {
          setError(invalidPEM);
          return;
        }
      }
      const result = await api<SIPSettings>("/settings/sip/certificates", {
        method: "PUT", cache: "no-store", body: { revision, kind, restore, certificatePem, keyPem },
      });
      select(null);
      onApplied(result);
      message.success(t("证书配置已应用。"));
    } catch (reason) {
      setError((reason instanceof ApiError && errors.get(reason.code)) || "保存证书配置失败，请重试。");
    } finally {
      form?.reset();
      onBusy(false);
    }
  }

  async function issue(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (disabled || !certs?.canIssue) return;
    const form = event.currentTarget;
    const password = String(new FormData(form).get("password") ?? "");
    form.reset();
    const length = new TextEncoder().encode(password).length;
    if (length < 12 || length > 128 || /[\r\n\0\uD800-\uDFFF]/.test(password)) {
      setError(invalidPassword);
      return;
    }
    setError("");
    onBusy(true);
    try {
      const { pkcs12, filename } = await api<{ pkcs12: string; filename: string }>("/settings/sip/client-certificate", {
        method: "POST", cache: "no-store", body: { revision, password },
      });
      if (!pkcs12 || !filename.endsWith(".p12")) throw new Error();
      const bytes = Uint8Array.from(atob(pkcs12), (char) => char.charCodeAt(0));
      download(bytes, "application/x-pkcs12", filename);
      bytes.fill(0);
      select(null);
      message.success(t("请在 YakPhone 中导入下载的 .p12 文件，并输入导出密码。"));
    } catch (reason) {
      const code = reason instanceof ApiError ? reason.code : "";
      setError(code === "sip_invalid" ? invalidPassword : errors.get(code) || issueFailed);
    } finally {
      onBusy(false);
    }
  }

  return (
    <div className="space-y-3 border-t border-gray-200 pt-4 dark:border-white/10">
      <h4 className="font-medium">{t("TLS / mTLS 证书管理")}</h4>
      <div className="grid gap-3 md:grid-cols-2">
        {(["server", "client_ca"] as const).map((kind) => {
          const isServer = kind === "server";
          const custom = isServer ? certs?.customServer : certs?.customClientCa;
          const invalid = isServer ? certs?.serverInvalid : certs?.clientCaInvalid;
          const list = isServer ? (certs?.server ? [certs.server] : []) : roots;
          return (
            <div key={kind} className="flex min-w-0 flex-col gap-3 rounded-lg bg-gray-50 p-4 dark:bg-white/5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <h5 className="font-medium">{t(isServer ? "服务端证书" : "客户端 CA")}</h5>
                <span className={hint}>{t(custom ? "自定义" : list.length || invalid ? "默认" : "未配置证书")}</span>
              </div>
              {invalid && <p role="alert" className="text-xs text-red-700 dark:text-red-300">
                {t(isServer ? "服务端证书校验失败，请检查域名、有效期和私钥。" : "客户端 CA 校验失败，请检查证书和有效期。")}
              </p>}
              {list.map((certificate) => <CertificateDetails key={certificate.sha256} certificate={certificate} />)}
              <div className="mt-auto flex flex-wrap gap-2">
                <Button size="small" disabled={disabled} aria-expanded={editor === kind} onClick={() => select(editor === kind ? null : kind)}>
                  {t(isServer ? "导入服务端证书" : "导入客户端 CA")}
                </Button>
                {!isServer && <Button size="small" disabled={disabled} onClick={() => apply("generate_ca", false)}>{t("生成本地 CA")}</Button>}
                {!isServer && certs?.clientCaPem && (
                  <Button variant="text" size="small" onClick={() => download(certs.clientCaPem, "application/x-pem-file", "sip-client-ca.pem")}>
                    {t("下载 CA 公钥证书")}
                  </Button>
                )}
                {custom && <Button variant="text" size="small" disabled={disabled} onClick={() => apply(kind, true)}>
                  {t(isServer ? "恢复默认服务端证书" : "恢复默认客户端 CA")}
                </Button>}
              </div>
            </div>
          );
        })}
      </div>
      {(editor === "client_ca" || editor === "server") && (
        <form key={editor} autoComplete="off" className="space-y-3" onSubmit={(event) => {
          event.preventDefault();
          void apply(editor, false, event.currentTarget);
        }}>
          <div className="grid gap-4 md:grid-cols-2">
            <div className="min-w-0">
              <div className="flex flex-wrap items-center justify-between gap-1">
                <label htmlFor="sip-cert-pem">{t(server ? "服务端证书链 (PEM)" : "客户端 CA 证书 (PEM)")}</label>
                <Button variant="text" size="small" disabled={disabled} onClick={() => setPaste(!paste)}>{t(paste ? "选择文件" : "粘贴证书")}</Button>
              </div>
              {paste
                ? <Textarea id="sip-cert-pem" name="certificate" rows={4} required disabled={disabled} maxLength={262144} className="mt-1 font-mono text-xs"
                    placeholder="-----BEGIN CERTIFICATE-----" spellCheck={false} autoComplete="off"
                    onChange={(event) => {
                      if (event.target.value.includes("PRIVATE KEY")) {
                        event.target.value = "";
                        setError(invalidPEM);
                      } else setError("");
                    }} />
                : <input className={fileClass} id="sip-cert-pem" type="file" name="certificate" accept=".pem,.crt,.cer" required disabled={disabled} />}
            </div>
            <div className="min-w-0">
              <label htmlFor="sip-key-pem">{t(server ? "服务端私钥 (PEM)" : "客户端 CA 私钥 (PEM，可选)")}</label>
              <input className={fileClass} id="sip-key-pem" type="file" name="key" accept=".key,.pem" required={server} disabled={disabled} />
              <p className={hint + " mt-1.5"}>{t(server ? "请选择与证书匹配的未加密私钥文件。" : "仅在需要 VoCat 签发客户端证书时上传 CA 私钥。")}</p>
            </div>
          </div>
          <div className="flex flex-wrap gap-2">
            <Button type="submit" variant="primary" disabled={disabled}>{t("应用证书配置")}</Button>
            <Button disabled={disabled} onClick={() => select(null)}>{t("取消")}</Button>
          </div>
        </form>
      )}
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h5 className="font-medium">{saved.additionalExtensions?.length ? t("YakPhone 客户端证书 · 所有分机共用") : tf("YakPhone 客户端证书 · 分机 {extension}", { extension: saved.extension })}</h5>
        {certs?.canIssue
          ? <Button size="small" variant="primary" plain disabled={disabled} aria-expanded={editor === "issue"}
              onClick={() => select(editor === "issue" ? null : "issue")}>{t("签发客户端证书")}</Button>
          : <p className={hint}>{t(cannotIssue)}</p>}
      </div>
      {editor === "issue" && certs?.canIssue && (
        <form autoComplete="off" onSubmit={issue} className="space-y-2">
          <div className="flex flex-wrap items-center gap-2">
            <label htmlFor="sip-export-password">{t("导出密码")}</label>
            <Input id="sip-export-password" name="password" className="min-w-0 max-w-xs" type="password" autoComplete="new-password"
              autoCapitalize="none" spellCheck={false} required disabled={disabled} aria-describedby="sip-export-hint" />
            <Button type="submit" variant="primary" disabled={disabled}>{t("签发并下载 .p12")}</Button>
            <Button disabled={disabled} onClick={() => select(null)}>{t("取消")}</Button>
          </div>
          <p id="sip-export-hint" className={hint}>{t(invalidPassword)} {t("文件包含客户端私钥，仅提供一次下载。请妥善保管文件和密码。")} {t("签发新证书不会撤销旧证书。")}</p>
        </form>
      )}
      {error && <p role="alert" className="text-red-700 dark:text-red-300">{t(error)}</p>}
    </div>
  );
}
