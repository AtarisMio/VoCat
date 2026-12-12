const SAMPLE_RATE = 8000;
const MICROPHONE_PERMISSION_TIMEOUT_MS = 15000;

export function canUsePhoneAudio() {
  return window.isSecureContext && typeof navigator.mediaDevices?.getUserMedia === "function"
    && typeof AudioContext !== "undefined" && typeof AudioWorkletNode !== "undefined";
}

export interface PhoneAudio {
  connect(path: string, onConnection: (state: "connected" | "lost") => void): void;
  disconnect(): void;
  setActive(active: boolean): void;
  mute(muted: boolean): void;
  close(): void;
}

async function capturePhoneMicrophone(): Promise<MediaStream> {
  let captureExpired = false;
  let permissionTimer = 0;
  const request = navigator.mediaDevices.getUserMedia({
    audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true, autoGainControl: true },
  }).then((input) => {
    if (captureExpired) input.getTracks().forEach((track) => track.stop());
    return input;
  });
  const timeout = new Promise<never>((_, reject) => {
    permissionTimer = window.setTimeout(() => {
      captureExpired = true;
      reject(new DOMException("Microphone permission timed out", "TimeoutError"));
    }, MICROPHONE_PERMISSION_TIMEOUT_MS);
  });
  try {
    return await Promise.race([request, timeout]);
  } finally {
    window.clearTimeout(permissionTimer);
  }
}

export async function requestPhoneMicrophone(): Promise<void> {
  const stream = await capturePhoneMicrophone();
  stream.getTracks().forEach((track) => track.stop());
}

export async function createPhoneAudio(): Promise<PhoneAudio> {
  const audio = new AudioContext({ latencyHint: "interactive" });
  const resume = audio.resume();
  void resume.catch(() => {});
  let stream: MediaStream | undefined;
  let socket: WebSocket | null = null;
  let playbackAt = 0;
  let active = false;
  let muted = false;
  const silence = new ArrayBuffer(320);

  try {
    // Request audio while the call button's user gesture is still active.
    stream = await capturePhoneMicrophone();
    const input = stream;
    const updateTracks = () => {
      for (const track of input.getAudioTracks()) track.enabled = active && !muted;
    };
    updateTracks();
    await resume;
    await audio.audioWorklet.addModule("/phone-microphone.js");
    const microphone = audio.createMediaStreamSource(stream);
    const encoder = new AudioWorkletNode(audio, "vocat-phone-microphone");
    const quiet = audio.createGain();
    quiet.gain.value = 0;
    microphone.connect(encoder).connect(quiet).connect(audio.destination);
    encoder.port.onmessage = (event: MessageEvent<ArrayBuffer>) => {
      if (socket?.readyState === WebSocket.OPEN && socket.bufferedAmount < 320 * 12) {
        // Keep the PCM cadence during early media without exposing the microphone.
        socket.send(active && !muted ? event.data : silence);
      }
    };
    function disconnect() {
      active = false;
      updateTracks();
      const current = socket;
      socket = null;
      current?.close();
    }
    return {
      connect(path, onConnection) {
        socket?.close();
        const url = new URL(path, window.location.origin);
        url.protocol = window.location.protocol === "https:" ? "wss:" : "ws:";
        const channel = new WebSocket(url);
        socket = channel;
        channel.binaryType = "arraybuffer";
        channel.onopen = () => { if (socket === channel) onConnection("connected"); };
        const deadline = window.setTimeout(() => {
          if (socket === channel && channel.readyState === WebSocket.CONNECTING) channel.close();
        }, 4000);
        channel.onclose = () => {
          window.clearTimeout(deadline);
          if (socket === channel) {
            disconnect();
            onConnection("lost");
          }
        };
        channel.onmessage = (event: MessageEvent<ArrayBuffer>) => {
          if (socket !== channel) return;
          const data = event.data;
          if (!(data instanceof ArrayBuffer) || data.byteLength % 2 || !data.byteLength) return;
          const now = audio.currentTime;
          if (playbackAt > now + 0.24) return;
          // The wire format is little-endian mono PCM, independent of browser hardware rate.
          const pcm = new DataView(data);
          const buffer = audio.createBuffer(1, data.byteLength / 2, SAMPLE_RATE);
          const samples = buffer.getChannelData(0);
          for (let i = 0; i < samples.length; i++) samples[i] = pcm.getInt16(i * 2, true) / 32768;
          const player = audio.createBufferSource();
          player.buffer = buffer;
          player.connect(audio.destination);
          playbackAt = Math.max(playbackAt, now + 0.04);
          player.start(playbackAt);
          playbackAt += buffer.duration;
        };
      },
      disconnect,
      setActive(value) {
        if (active === value) return;
        active = value;
        updateTracks();
      },
      mute(value) {
        muted = value;
        updateTracks();
      },
      close() {
        disconnect();
        microphone.disconnect();
        encoder.port.onmessage = null;
        encoder.disconnect();
        quiet.disconnect();
        for (const track of input.getTracks()) track.stop();
        void audio.close().catch(() => {});
      },
    };
  } catch (error) {
    for (const track of stream?.getTracks() ?? []) track.stop();
    void audio.close().catch(() => {});
    throw error;
  }
}
