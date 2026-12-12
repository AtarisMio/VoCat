import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import { CallEndRegular, CallRegular, MicOffRegular, MicRegular } from "@fluentui/react-icons";
import { api, apiMessage } from "../api";
import { Button, PageHeader, RefreshButton } from "../components/ui";
import { useI18n } from "../lib/i18n";
import { canUsePhoneAudio, createPhoneAudio, requestPhoneMicrophone, type PhoneAudio } from "../lib/phoneAudio";
import { usePolling } from "../lib/usePolling";
import type { DeviceListItem, DevicesResponse } from "../types";

import { callKey, END_STATES, findCall, incomingCall, mediaPhase, normalize, voiceCalls, type BrowserCall, type CallFeed } from "../lib/phoneCalls";

type CallResult = { callId?: string };

const KEYS = ["1", "2", "3", "4", "5", "6", "7", "8", "9", "*", "0", "#"];
const CELLULAR_STATES: Record<number, string> = {
  0: "通话中", 1: "通话保留", 2: "正在拨号", 3: "对方振铃", 4: "来电", 5: "呼叫等待",
};
const IMS_STATES: Record<string, string> = {
  active: "通话中", dialing: "正在拨号", ringing: "对方振铃", early_media: "正在接通",
};

function pathFor(deviceId: string) {
  return `/devices/${encodeURIComponent(deviceId)}/calls`;
}

async function endCall(own: BrowserCall, keepalive = false) {
  let id = own.id;
  if (own.transport === "cellular" && !id) {
    // Never send an unscoped ATH for a dial which has not appeared in CLCC.
    const current = await api<CallFeed>(pathFor(own.deviceId), { signal: AbortSignal.timeout(4000), keepalive });
    const call = findCall(current, own);
    if (!call) return false;
    id = callKey(call);
  }
  await api(pathFor(own.deviceId) + "/hangup", {
    method: "POST", body: { callId: id, transport: own.transport }, keepalive,
  });
  return true;
}

export default function PhonePage() {
  const { t } = useI18n();
  const [devices, setDevices] = useState<DeviceListItem[]>([]);
  const [deviceId, setDeviceId] = useState("");
  const [feed, setFeed] = useState<CallFeed | null>(null);
  const [number, setNumber] = useState("");
  const [own, setOwn] = useState<BrowserCall | null>(null);
  const [notice, setNotice] = useState("");
  const [error, setError] = useState("");
  const [feedError, setFeedError] = useState("");
  const [pending, setPending] = useState<"dial" | "answer" | "hangup" | "microphone" | null>(null);
  const [microphoneGranted, setMicrophoneGranted] = useState(false);
  const [audioState, setAudioState] = useState<"connected" | "lost" | "waiting" | null>(null);
  const [muted, setMuted] = useState(false);
  const alive = useRef(true);
  const selected = useRef("");
  const callRequest = useRef<AbortController | null>(null);
  const owned = useRef<BrowserCall | null>(null);
  const audio = useRef<PhoneAudio | null>(null);
  const audioPath = useRef("");
  const audioAttempts = useRef({ early: 0, active: 0 });
  const audioPossible = canUsePhoneAudio();

  const releaseAudio = useCallback(() => {
    audioPath.current = "";
    audioAttempts.current = { early: 0, active: 0 };
    audio.current?.close();
    audio.current = null;
  }, []);

  const remember = useCallback((call: BrowserCall | null) => {
    owned.current = call;
    setOwn(call);
  }, []);

  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
      callRequest.current?.abort();
      callRequest.current = null;
      releaseAudio();
      if (owned.current) {
        void endCall(owned.current, true).catch(() => {});
        owned.current = null;
      }
    };
  }, [releaseAudio]);

  const loadDevices = useCallback(async () => {
    try {
      const response = await api<DevicesResponse>("/devices");
      if (!alive.current) return;
      setDevices(response.devices ?? []);
      if (!selected.current) {
        const first = response.devices?.find((device) => device.physicalPresent ?? device.running) ?? response.devices?.[0];
        if (first) {
          selected.current = first.id;
          setDeviceId(first.id);
        }
      }
    } catch (failure) {
      if (alive.current && !selected.current) setError(apiMessage(failure));
    }
  }, []);
  usePolling(loadDevices, 6000);

  const loadCalls = useCallback(async (id: string) => {
    if (!id || selected.current !== id || callRequest.current) return;
    const request = new AbortController();
    callRequest.current = request;
    const timer = window.setTimeout(() => request.abort(), 4000);
    try {
      const result = await api<CallFeed>(pathFor(id), { signal: request.signal });
      if (alive.current && selected.current === id && callRequest.current === request) {
        setFeed(result);
        setFeedError("");
      }
    } catch (failure) {
      if (alive.current && selected.current === id && callRequest.current === request) {
        audio.current?.setActive(false);
        setFeedError(request.signal.aborted ? t("读取通话状态超时，正在重试。") : apiMessage(failure));
        setFeed(null);
      }
    } finally {
      window.clearTimeout(timer);
      if (callRequest.current === request) callRequest.current = null;
    }
  }, [t]);

  useEffect(() => {
    void loadCalls(deviceId);
    const timer = window.setInterval(() => void loadCalls(deviceId), 1000);
    return () => window.clearInterval(timer);
  }, [deviceId, loadCalls]);

  const finish = useCallback((state: string, failure?: string) => {
    releaseAudio();
    remember(null);
    setAudioState(null);
    setMuted(false);
    setNotice(state);
    if (failure) setError(failure);
  }, [releaseAudio, remember]);

  // Independent of polling responses. A disappearing modem can stop CLCC
  // completely, including the empty list which normally ends a call.
  const missingFeed = !feed;
  useEffect(() => {
    if (!own || (own.observed && !missingFeed)) return;
    const delay = own.observed ? 5000 : Math.max(0, 12000 - (Date.now() - own.startedAt));
    const timer = window.setTimeout(() => {
      if (owned.current === own) finish("", missingFeed
        ? t("设备通话状态不可用，网页音频已关闭，请确认设备是否仍在通话。")
        : t("设备未建立通话，请检查 SIM 的语音服务和号码。"));
    }, delay);
    return () => window.clearTimeout(timer);
  }, [own, missingFeed, finish, t]);

  useEffect(() => {
    if (!feed || !own) return;
    const call = findCall(feed, own);
    if (!call) {
      if (feed.transport !== own.transport || own.observed) {
        finish(t("通话结束"));
      }
      return;
    }
    if (END_STATES.has(String(call.state))) {
      finish(t("通话结束"), call.state === "failed" ? call.reason || t("呼叫未接通") : undefined);
      return;
    }
    const id = callKey(call);
    if (!own.observed || own.id !== id) remember({ ...own, id, observed: true, number: own.number || call.number || "" });
    if (!own.webAudio || !id || !audio.current || pending === "hangup") return;
    const phase = mediaPhase(own, call);
    const source = audio.current;
    source.setActive(phase === "active");
    if (!phase) {
      if (audioPath.current) {
        source.disconnect();
        audioPath.current = "";
        setAudioState("waiting");
      }
      return;
    }
    if (audioPath.current || audioAttempts.current[phase] >= 3) return;
    const path = `/api${pathFor(own.deviceId)}/media?call_id=${encodeURIComponent(id)}`;
    audioPath.current = path;
    audioAttempts.current[phase]++;
    setAudioState("waiting");
    source.connect(path, (state) => {
      if (audio.current !== source || audioPath.current !== path) return;
      if (state === "lost") audioPath.current = "";
      setAudioState(state);
    });
  }, [feed, own, finish, remember, pending, t]);

  const device = devices.find((item) => item.id === deviceId);
  const available = Boolean((device?.physicalPresent ?? device?.running) && device?.controlOnline !== false);
  const formatted = normalize(number);
  const validNumber = /^\+?[\d*#]{2,32}$/.test(formatted);
  const otherCall = Boolean(feed && voiceCalls(feed).length);
  const canDial = available && Boolean(feed) && validNumber && !own && !pending && !otherCall;
  const webAudio = audioPossible && feed?.browserAudioAvailable === true;
  const incoming = !own && feed ? incomingCall(feed) : undefined;
  const call = own && feed ? findCall(feed, own) : undefined;
  let status = notice;
  if (own && !feed) {
    status = t("正在重新获取通话状态");
  } else if (own?.incoming && (!call || call.state === 4 || call.state === "ringing")) {
    status = t("正在接通");
  } else if (call) {
    const state = typeof call.state === "number" ? CELLULAR_STATES[call.state] : IMS_STATES[call.state];
    status = t(state || "正在拨号");
  } else if (own) {
    status = t("正在拨号");
  }

  async function openAudio() {
    const source = await createPhoneAudio();
    if (!alive.current) {
      source.close();
      return false;
    }
    audio.current = source;
    setMicrophoneGranted(true);
    setAudioState("waiting");
    return true;
  }

  function showPhoneError(failure: unknown) {
    if (failure instanceof DOMException && failure.name === "TimeoutError") {
      setError(t("等待麦克风授权超时。请允许麦克风后重试。"));
    } else if (failure instanceof DOMException && failure.name === "NotAllowedError") {
      setMicrophoneGranted(false);
      setError(t("麦克风未获授权。请在浏览器的站点设置中允许麦克风后重试。"));
    } else {
      setError(apiMessage(failure));
    }
  }

  async function checkMicrophone() {
    if (!audioPossible || own || pending) return;
    setPending("microphone");
    setError("");
    setMicrophoneGranted(false);
    try {
      await requestPhoneMicrophone();
      if (alive.current) setMicrophoneGranted(true);
    } catch (failure) {
      if (alive.current) showPhoneError(failure);
    } finally {
      if (alive.current) setPending(null);
    }
  }

  async function startCall(action: "dial" | "answer", feed: CallFeed, number: string, id: string, withAudio: boolean) {
    setPending(action);
    setError("");
    setNotice("");
    try {
      if (withAudio && !await openAudio()) return;
      const result = await api<CallResult>(pathFor(deviceId) + "/" + action, {
        method: "POST",
        body: action === "answer"
          ? { callId: id, transport: feed.transport, requireBrowserAudio: true }
          : { number, durationSeconds: 0, transport: feed.transport, requireBrowserAudio: withAudio },
      });
      const entry: BrowserCall = {
        deviceId, number, transport: feed.transport, id: result.callId || id,
        startedAt: Date.now(), incoming: action === "answer", observed: false, webAudio: withAudio,
      };
      if (!alive.current) {
        void endCall(entry, true).catch(() => {});
        return;
      }
      callRequest.current?.abort();
      callRequest.current = null;
      setFeed(null);
      remember(entry);
      void loadCalls(deviceId);
    } catch (failure) {
      releaseAudio();
      if (alive.current) {
        setAudioState(null);
        showPhoneError(failure);
      }
    } finally {
      if (alive.current) setPending(null);
    }
  }

  async function dial(event: FormEvent) {
    event.preventDefault();
    if (!feed || !canDial || (!webAudio && feed.transport !== "cellular")) return;
    await startCall("dial", feed, formatted, "", webAudio);
  }

  async function answer() {
    if (!feed || !incoming || !available || !webAudio || pending) return;
    await startCall("answer", feed, incoming.number ?? "", callKey(incoming), true);
  }

  async function hangup() {
    if (!own || pending) return;
    setPending("hangup");
    audio.current?.setActive(false);
    setError("");
    try {
      const accepted = await endCall(own);
      if (!accepted) {
        if (alive.current) setError(t("暂时无法确认本次通话，请稍后再挂断。"));
        return;
      }
      if (alive.current) {
        finish(t("通话结束"));
        void loadCalls(deviceId);
      }
    } catch (failure) {
      if (alive.current) {
        setError(apiMessage(failure));
        void loadCalls(deviceId);
      }
    } finally {
      if (alive.current) setPending(null);
    }
  }

  function chooseDevice(next: string) {
    selected.current = next;
    callRequest.current?.abort();
    callRequest.current = null;
    setDeviceId(next);
    setFeed(null);
    setFeedError("");
    setError("");
    setNotice("");
  }

  return (
    <section className="mx-auto max-w-2xl">
      <PageHeader title={t("电话")} actions={<RefreshButton onClick={() => { void loadDevices(); void loadCalls(deviceId); }} />} />
      <form onSubmit={dial} className="rounded-2xl border border-slate-200 bg-white p-5 shadow-sm dark:border-white/10 dark:bg-white/5 sm:p-7">
        <label className="mb-4 flex flex-col gap-2 text-sm font-medium">
          {t("通话设备")}
          <select
            className="h-10 rounded-lg border border-slate-200 bg-transparent px-3 dark:border-white/15"
            value={deviceId}
            disabled={Boolean(own || pending)}
            onChange={(event) => chooseDevice(event.target.value)}
          >
            {devices.length === 0 && <option value="">{t("没有可用设备")}</option>}
            {devices.map((item) => <option key={item.id} value={item.id}>{item.name || item.id}</option>)}
          </select>
        </label>

        {feed && (
          <div className="mb-4 flex flex-wrap items-center gap-2 text-xs text-slate-600 dark:text-slate-300">
            <span className="rounded-full bg-sky-100 px-2.5 py-1 font-medium text-sky-800 dark:bg-sky-400/15 dark:text-sky-200">
              {feed.transport === "vowifi" ? "VoWiFi" : t("蜂窝语音")}
            </span>
            {webAudio ? t("网页音频可用") : audioPossible ? t("设备音频未就绪") : t("网页音频需要 HTTPS 或 localhost")}
          </div>
        )}

        <div className="mb-5 flex flex-wrap items-center gap-2">
          <Button icon={<MicRegular />} loading={pending === "microphone"} disabled={!audioPossible || Boolean(own || pending)} onClick={() => void checkMicrophone()}>{t("请求麦克风权限")}</Button>
          <span role="status" className="text-sm text-emerald-700 dark:text-emerald-400">{microphoneGranted ? t("麦克风已授权") : ""}</span>
        </div>

        {incoming && (
          <div className="mb-5 rounded-xl border border-sky-200 bg-sky-50 p-4 dark:border-sky-900 dark:bg-sky-950/40">
            <div aria-live="polite" className="mb-3">
              <p className="text-sm font-medium text-sky-800 dark:text-sky-200">{t("来电")}</p>
              <p className="mt-1 break-all text-lg font-semibold">{incoming.number || t("未知号码")}</p>
            </div>
            <Button size="large" variant="primary" icon={<CallRegular />} loading={pending === "answer"} disabled={!webAudio || !available || Boolean(pending)} onClick={() => void answer()}>{t("接听")}</Button>
          </div>
        )}

        <label className="mb-2 block text-sm font-medium" htmlFor="phone-number">{t("电话号码")}</label>
        <input
          id="phone-number"
          type="tel"
          inputMode="tel"
          autoComplete="off"
          autoCorrect="off"
          spellCheck={false}
          maxLength={64}
          value={number}
          disabled={Boolean(own || pending)}
          onChange={(event) => setNumber(event.target.value)}
          className="mb-4 h-14 w-full rounded-xl border border-slate-200 bg-slate-50 px-4 text-center font-mono text-xl focus:outline-none focus:ring-2 focus:ring-sky-500 dark:border-white/15 dark:bg-slate-950/50"
        />
        <div className="mb-5 grid grid-cols-3 gap-2 sm:gap-3">
          {KEYS.map((key) => (
            <Button
              key={key} size="large" plain
              className="!h-12 !font-mono !text-xl"
              disabled={Boolean(own || pending) || formatted.length >= 32}
              onClick={() => setNumber((value) => value + key)}
            >
              {key}
            </Button>
          ))}
          <Button size="large" disabled={Boolean(own || pending) || number.length > 0} onClick={() => setNumber("+")}>+</Button>
          <Button size="large" className="col-span-2" disabled={Boolean(own || pending) || !number} onClick={() => setNumber((value) => value.slice(0, -1))}>{t("退格")}</Button>
        </div>

        <div className="flex flex-wrap gap-2">
          {own ? (
            <>
              <Button size="large" variant="danger" icon={<CallEndRegular />} loading={pending === "hangup"} onClick={() => void hangup()}>{t("挂断")}</Button>
              {own.webAudio && audioState === "connected" && (
                <Button size="large" icon={muted ? <MicOffRegular /> : <MicRegular />} aria-pressed={muted} onClick={() => {
                  setMuted(!muted);
                  audio.current?.mute(!muted);
                }}>{muted ? t("取消静音") : t("静音")}</Button>
              )}
            </>
          ) : !incoming && (
            <Button
              size="large" block type="submit" variant="primary" icon={<CallRegular />}
              loading={pending === "dial"} disabled={!canDial || (!webAudio && feed?.transport !== "cellular")}
            >{!feed || webAudio || feed.transport !== "cellular" ? t("拨打电话") : t("仅拨号（网页无音频）")}</Button>
          )}
        </div>

        <div role="status" className="mt-3 min-h-5 text-sm text-slate-600 dark:text-slate-300">
          {status || (!own && !incoming && otherCall ? t("设备上已有语音通话") : "")}
          {audioState === "connected" && own && call && <span className="ml-2 text-emerald-700 dark:text-emerald-400">
            {mediaPhase(own, call) === "early" ? t("正在收听呼叫提示音，麦克风已关闭") : t("音频已连接")}
          </span>}
          {audioState === "waiting" && <span className="ml-2">{t("正在等待通话音频")}</span>}
        </div>
        {(error || feedError || audioState === "lost") && (
          <p role="alert" className="mt-2 text-sm text-rose-700 dark:text-rose-300">
            {error || feedError || t("网页音频连接已中断，请挂断后重试。")}
          </p>
        )}
      </form>
    </section>
  );
}
