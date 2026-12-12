import { useEffect, useState, type FormEvent } from "react";
import { AlertRegular } from "@fluentui/react-icons";
import { ApiError, api } from "../../api";
import { tf, useI18n } from "../../lib/i18n";
import { Button } from "../ui/Button";
import { Textarea } from "../ui/Input";
import { Switch } from "../ui/Switch";
import { sipAccounts, type SIPSettings } from "./sipAccounts";
import { CardDecor, CardIcon, CardTitle } from "./Cards";
import { YakPushDevices } from "./YakPushDevices";
import { YakReplaySettings } from "./YakReplaySettings";

type YakPushStatus = {
  available: boolean;
  configured: boolean;
  callsEnabled: boolean;
  smsEnabled: boolean;
  state: "unconfigured" | "applying" | "ready" | "error";
  maskedConfig?: {
    token: string;
    alertToken: string;
    pushSecret: string;
    endpoint: string;
    environment: string;
    topic: string;
  };
};

type TestKind = "message" | "call" | "alert";

const endpoint = "/settings/yak-push";
const maskedFields = [
  ["token", "token"],
  ["alertToken", "alert_token"],
  ["pushSecret", "push_secret"],
  ["endpoint", "endpoint"],
  ["environment", "environment"],
  ["topic", "topic"],
] as const;
const stateLabels = {
  unconfigured: "尚未配置自建推送",
  applying: "正在应用自建推送配置…",
  ready: "自建推送配置已就绪",
  error: "自建推送应用失败。请检查配置后重试。",
};
const testLabels = {
  message: {
    button: "发送测试消息",
    pending: "正在发送测试消息…",
    success: "分机 {extension} 已确认收到测试消息。",
    failure: "未收到分机 {extension} 的确认。请在 YakPhone 中检查消息和注册状态。",
  },
  alert: {
    button: "测试锁屏提醒",
    pending: "正在发送锁屏提醒…",
    success: "锁屏提醒已提交给推送服务。",
    failure: "锁屏提醒发送失败。请检查自建推送配置。",
  },
  call: {
    button: "拨打测试电话",
    pending: "正在等待 YakPhone 接听测试电话…",
    success: "测试电话已接通。",
    failure: "测试电话未完成。请确认 YakPhone 已注册，再接听测试来电。",
  },
} as const;
const testErrors = new Map([
  ["yak_message_offline", "请打开 YakPhone，等待分机 {extension} 通过 TLS 注册后再试。"],
  ["yak_push_not_ready", "对应的推送功能尚未就绪。确认已开启并保存后重试。"],
  ["yak_test_busy", "SIP 分机正在通话，请稍后再拨打测试电话。"],
  ["yak_test_timeout", "测试电话无人接听。请检查 YakPhone，再试一次。"],
]);

export function YakPushCard({ sipSettings }: { sipSettings: SIPSettings | null }) {
  const [selected, setSelected] = useState("");
  const accounts = sipAccounts(sipSettings);
  const targets = accounts.filter(row => row.enabled);
  const extension = targets.find(row => row.extension === selected)?.extension ?? targets[0]?.extension;
  const noTarget = sipSettings?.configured && (!sipSettings.enabled || targets.length === 0);
  const { t } = useI18n();
  const secure = window.location.protocol === "https:";
  const [status, setStatus] = useState<YakPushStatus | null>(null);
  const [configJSON, setConfigJSON] = useState("");
  const [callsEnabled, setCallsEnabled] = useState(true);
  const [smsEnabled, setSMSEnabled] = useState(true);
  const [previewEnabled, setPreviewEnabled] = useState(false);
  const [deviceRevision, setDeviceRevision] = useState(0);
  const [reload, setReload] = useState(0);
  const [loadFailed, setLoadFailed] = useState(false);
  const [saveError, setSaveError] = useState("");
  const [saving, setSaving] = useState(false);
  const [testing, setTesting] = useState<TestKind | null>(null);
  const [testResult, setTestResult] = useState<{ message: string; success: boolean; extension?: string } | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    void api<YakPushStatus>(endpoint, { cache: "no-store", signal: controller.signal }).then((result) => {
      if (controller.signal.aborted) return;
      setStatus(result);
      if (result.configured) {
        setCallsEnabled(result.callsEnabled);
        setSMSEnabled(result.smsEnabled);
      }
    }).catch(() => {
      if (!controller.signal.aborted) setLoadFailed(true);
    });
    return () => controller.abort();
  }, [reload]);

  const applying = status?.state === "applying";
  useEffect(() => {
    if (!applying || saving) return;
    const controller = new AbortController();
    let timer: number;
    const poll = async () => {
      try {
        const result = await api<YakPushStatus>(endpoint, { cache: "no-store", signal: controller.signal });
        if (controller.signal.aborted) return;
        setStatus(result);
        if (result.state !== "applying") return;
      } catch {
        if (controller.signal.aborted) return;
      }
      timer = window.setTimeout(poll, 1500);
    };
    timer = window.setTimeout(poll, 1500);
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [applying, saving]);

  const disabled = !secure || !status?.available || saving || testing !== null;
  const hasConfiguration = Boolean(status?.configured || configJSON.trim());
  const testsDisabled = disabled || status?.state !== "ready";
  const needsTLS = !extension || noTarget || sipSettings?.transport !== "tls";
  const testDisabled = {
    message: testsDisabled || !status?.smsEnabled || needsTLS,
    alert: testsDisabled || !status?.smsEnabled,
    call: testsDisabled || !status?.callsEnabled || noTarget,
  };
  const maskedConfig = status?.maskedConfig;

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (disabled || !hasConfiguration) return;
    setSaveError("");
    const nextConfig = configJSON.trim();
    if (nextConfig) {
      try {
        const parsed: unknown = JSON.parse(nextConfig);
        if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
          setSaveError("请粘贴 YakPhone 导出的完整 JSON 对象。");
          return;
        }
      } catch {
        setSaveError("请粘贴 YakPhone 导出的完整 JSON 对象。");
        return;
      }
    }
    setSaving(true);
    setTestResult(null);
    try {
      const result = await api<YakPushStatus>(endpoint, {
        method: "PUT",
        body: { ...(nextConfig ? { configJson: nextConfig } : {}), callsEnabled, smsEnabled },
      });
      setStatus(result);
      setConfigJSON("");
      setDeviceRevision(n => n + 1);
      setCallsEnabled(result.callsEnabled);
      setSMSEnabled(result.smsEnabled);
    } catch (error) {
      if (error instanceof ApiError && error.status === 400) {
        setSaveError("配置无效。请检查 YakPhone 导出的 JSON。");
      } else {
        setSaveError("保存 YakPhone 推送配置失败，请重试。");
      }
    } finally {
      setSaving(false);
    }
  }

  async function runTest(test: TestKind) {
    if (testDisabled[test]) return;
    const kind = test === "alert" ? "message" : test;
    // An unaddressed message tests APNs only, even if an extension is selected.
    const targeted = test === "message" || (test === "call" && accounts.length > 1);
    setTesting(test);
    setTestResult(null);
    try {
      const result = await api<{ kind: "message" | "call"; success: boolean }>(`${endpoint}/test`, {
        method: "POST",
        body: targeted ? { kind, extension } : { kind },
      });
      const success = result.kind === kind && result.success === true;
      setTestResult({ message: success ? testLabels[test].success : testLabels[test].failure, success, extension });
    } catch (error) {
      const detail = error instanceof ApiError ? testErrors.get(error.code) : undefined;
      setTestResult({ message: detail || testLabels[test].failure, success: false, extension });
    } finally {
      setTesting(null);
    }
  }

  return (
    <section className="ui-card group relative overflow-hidden p-5 sm:p-8 lg:col-span-2" aria-labelledby="yak-push-title">
      <CardDecor />
      <div className="relative z-10 space-y-4">
        <div className="flex items-center gap-3" id="yak-push-title">
          <CardIcon><AlertRegular className="text-[24px]" /></CardIcon>
          <CardTitle title={t("YakPhone 自建推送")} subtitle={t("管理 YakPhone 的来电唤醒与短信提醒")} />
        </div>

        {loadFailed ? (
          <div className="flex flex-wrap items-center gap-3 text-sm">
            <p role="alert" className="text-red-700 dark:text-red-300">{t("读取 YakPhone 推送状态失败。")}</p>
            <Button size="small" onClick={() => { setLoadFailed(false); setReload((value) => value + 1); }}>{t("重新加载")}</Button>
          </div>
        ) : !status ? (
          <p role="status" className="text-sm text-gray-500 dark:text-gray-400">{t("正在读取 YakPhone 推送状态…")}</p>
        ) : !status.available ? (
          <p role="status" className="text-sm text-gray-500 dark:text-gray-400">{t("当前部署未启用 YakPhone 自建推送。")}</p>
        ) : (
          <form className="space-y-4" onSubmit={save}>
            <p role="status" className={status.state === "error" ? "text-sm text-red-700 dark:text-red-300" : "text-sm text-gray-600 dark:text-gray-300"}>
              {t(stateLabels[status.state])}
            </p>
            {!secure ? <p role="alert" className="text-sm text-amber-800 dark:text-amber-300">{t("请通过 HTTPS 打开 VoCat，再输入或保存推送配置。")}</p> : null}
            <h3 className="font-semibold text-gray-900 dark:text-gray-100">{t("主设备配置与推送总开关")}</h3>
            {maskedConfig && (
              <div className="space-y-2 rounded-lg border border-gray-200 p-3 dark:border-white/10">
                <h3 className="text-sm font-medium text-gray-700 dark:text-gray-200">{t("已保存的配置（脱敏）")}</h3>
                <dl className="grid gap-2 text-sm sm:grid-cols-2 lg:grid-cols-3">
                  {maskedFields.map(([field, label]) => (
                    <div className="min-w-0" key={field}>
                      <dt className="font-mono text-xs text-gray-500 dark:text-gray-400">{label}</dt>
                      <dd className="break-all font-mono text-gray-700 dark:text-gray-200">{maskedConfig[field]}</dd>
                    </div>
                  ))}
                </dl>
              </div>
            )}
            <div className="space-y-2">
              <label htmlFor="yak-push-json" className="block text-sm font-medium text-gray-700 dark:text-gray-200">{t("YakPhone 导出的配置 JSON")}</label>
              <Textarea id="yak-push-json" aria-describedby="yak-push-json-hint" value={configJSON} onChange={(event) => setConfigJSON(event.target.value)}
                disabled={disabled} className="font-mono" rows={5} autoComplete="off" autoCapitalize="none" spellCheck={false} />
              <p id="yak-push-json-hint" className="text-xs text-gray-500 dark:text-gray-400">
                {t(status.configured ? "留空保留主设备凭据。更换凭据后，请重新复制回调地址并在 YakPhone 中更新。" : "在 YakPhone 的自建推送设置中复制完整的导出 JSON，再粘贴到此处。")}
              </p>
            </div>
            <div className="flex flex-wrap gap-x-8 gap-y-3 text-sm text-gray-700 dark:text-gray-200">
              <div className="flex items-center gap-3">
                <Switch checked={callsEnabled} onChange={setCallsEnabled} disabled={disabled} ariaLabel={t("来电唤醒")} />
                <span>{t("来电唤醒")}</span>
              </div>
              <div className="flex items-center gap-3">
                <Switch checked={smsEnabled} onChange={setSMSEnabled} disabled={disabled} ariaLabel={t("短信提醒")} />
                <span>{t("短信提醒")}</span>
              </div>
            </div>
            <p className="text-xs text-gray-500 dark:text-gray-400">{t("来电唤醒和短信提醒是所有设备的总开关。短信原文通过 TLS 投递到收件卡对应的 SIP 分机。")}</p>
            {saveError ? <p role="alert" className="text-sm text-red-700 dark:text-red-300">{t(saveError)}</p> : null}
            <Button type="submit" variant="primary" loading={saving} disabled={disabled || !hasConfiguration}>{t("保存 YakPhone 推送配置")}</Button>
            <div className="space-y-2 border-t border-gray-200 pt-4 dark:border-white/10">
              <p className="text-xs text-gray-500 dark:text-gray-400">{t("测试使用已保存的配置。开启锁屏预览后，测试提醒会显示示例短信。接听测试电话后会播放提示音。")}</p>
              {needsTLS && status.smsEnabled && <p className="text-xs text-amber-800 dark:text-amber-300">{t("发送测试消息需要启用 SIP 分机，并将传输协议设为 TLS。")}</p>}
              <div className="flex flex-wrap items-center gap-2">
                {targets.length > 0 && (
                  <label className="flex min-w-0 items-center gap-2">
                    <span className="shrink-0">{t("测试分机")}</span>
                    <select className="h-8 min-w-0 rounded-lg border border-[#dcdfe6] bg-white px-2 dark:border-white/15 dark:bg-gray-900"
                      value={extension} disabled={testDisabled.message && testDisabled.call}
                      onChange={event => { setSelected(event.target.value); setTestResult(null); }}>
                      {targets.map(row => <option key={row.extension} value={row.extension}>{row.extension} · {row.deviceId}</option>)}
                    </select>
                  </label>
                )}
                <Button type="button" disabled={testDisabled.message} loading={testing === "message"}
                  onClick={() => void runTest("message")}>{t(testLabels.message.button)}</Button>
                <Button type="button" disabled={testDisabled.call} loading={testing === "call"}
                  onClick={() => void runTest("call")}>{t(testLabels.call.button)}</Button>
                <Button type="button" disabled={testDisabled.alert} loading={testing === "alert"}
                  onClick={() => void runTest("alert")}>{t(testLabels.alert.button)}</Button>
              </div>
              {testing !== null && <p role="status" className="text-sm text-gray-600 dark:text-gray-300">{t(testLabels[testing].pending)}</p>}
              {testResult && (
                <p role={testResult.success ? "status" : "alert"}
                  className={testResult.success ? "text-sm text-green-700 dark:text-green-300" : "text-sm text-red-700 dark:text-red-300"}>
                  {tf(testResult.message, { extension: testResult.extension })}
                </p>
              )}
            </div>
          </form>
        )}
        {secure && status?.available && status.configured && (
          <YakPushDevices accounts={accounts} revision={deviceRevision}
            gates={{ callsEnabled: status.callsEnabled, smsEnabled: status.smsEnabled, previewBody: previewEnabled }} />
        )}
        {secure && status?.available && <YakReplaySettings onPreviewChange={setPreviewEnabled} />}
      </div>
    </section>
  );
}
