export type Transport = "cellular" | "vowifi";
export type Call = {
  id?: string;
  index?: number;
  direction?: string | number;
  state: string | number;
  mode?: number;
  multiparty?: number;
  number?: string;
  mediaReady?: boolean;
  reason?: string;
};
export type CallFeed = { transport: Transport; browserAudioAvailable?: boolean; calls: Call[] | null };
export type BrowserCall = {
  deviceId: string;
  transport: Transport;
  number: string;
  id: string;
  startedAt: number;
  incoming: boolean;
  observed: boolean;
  webAudio: boolean;
};

export const END_STATES = new Set(["ended", "failed"]);

export function normalize(number: string) {
  return number.replace(/[\s()-]/g, "");
}

export function callKey(call: Call) {
  return call.id || (call.index == null ? "" : String(call.index));
}

export function voiceCalls(feed: CallFeed) {
  return (feed.calls ?? []).filter((call) => (
    feed.transport === "cellular" ? call.mode === 0 : !END_STATES.has(String(call.state))
  ));
}

export function findCall(feed: CallFeed, own: BrowserCall) {
  if (feed.transport !== own.transport) return undefined;
  if (feed.transport === "vowifi") {
    return own.id ? feed.calls?.find((call) => callKey(call) === own.id) : undefined;
  }
  const calls = voiceCalls(feed);
  if (calls.length !== 1) return undefined;
  const [call] = calls;
  if (call.direction !== (own.incoming ? 1 : 0) || call.multiparty ||
      !Number.isInteger(call.index) || Number(call.index) < 1 ||
      (own.id && own.id !== callKey(call))) return undefined;
  if (call.number && own.number && !sameNumber(call.number, own.number)) return undefined;
  return call;
}

function sameNumber(a: string, b: string) {
  // Domestic service numbers can acquire the country prefix in CLCC.
  // Do not suffix-match unrelated subscribers or alter the actual dial string.
  function canonical(raw: string) {
    return normalize(raw).replace(/^(?:\+86|0086)(?=1\d{4}$)/, "");
  }
  return canonical(a) === canonical(b);
}

export function mediaPhase(own: BrowserCall, call: Call) {
  if (own.transport === "vowifi") return call.state === "active" && call.mediaReady ? "active" : null;
  if (call.mode !== 0 || call.multiparty) return null;
  if (call.state === 0) return "active";
  if (!own.incoming && call.direction === 0 && call.number?.trim() &&
      (call.state === 2 || call.state === 3)) return "early";
  return null;
}

export function incomingCall(feed: CallFeed) {
  const calls = voiceCalls(feed);
  if (calls.length !== 1) return undefined;
  const [call] = calls;
  const ringing = feed.transport === "cellular"
    ? call.direction === 1 && call.state === 4 && !call.multiparty
    : call.direction === "incoming" && call.state === "ringing";
  return ringing && callKey(call) ? call : undefined;
}
