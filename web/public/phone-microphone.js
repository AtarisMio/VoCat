/* global AudioWorkletProcessor, registerProcessor, sampleRate */

class VoCatPhoneMicrophone extends AudioWorkletProcessor {
  constructor() {
    super();
    this.phase = 0;
    this.sum = 0;
    this.count = 0;
    this.offset = 0;
    this.frame = new DataView(new ArrayBuffer(320));
  }

  process(inputs) {
    const source = inputs[0]?.[0];
    if (!source) return true;
    for (const sample of source) {
      this.sum += sample;
      this.count++;
      this.phase += 8000;
      if (this.phase < sampleRate) continue;
      this.phase -= sampleRate;
      const averaged = Math.max(-1, Math.min(1, this.sum / this.count));
      this.frame.setInt16(this.offset, Math.round(averaged * (averaged < 0 ? 32768 : 32767)), true);
      this.offset += 2;
      this.count = 0;
      this.sum = 0;
      if (this.offset === 320) {
        this.port.postMessage(this.frame.buffer, [this.frame.buffer]);
        this.frame = new DataView(new ArrayBuffer(320));
        this.offset = 0;
      }
    }
    return true;
  }
}

registerProcessor("vocat-phone-microphone", VoCatPhoneMicrophone);
