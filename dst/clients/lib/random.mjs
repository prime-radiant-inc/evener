// Seeded randomness (sfc32), one independent stream per client boot.

export function hash32(text) {
  let h = 2166136261;
  for (let i = 0; i < text.length; i++) h = Math.imul(h ^ text.charCodeAt(i), 16777619);
  h ^= h >>> 16;
  h = Math.imul(h, 2246822507);
  h ^= h >>> 13;
  return h >>> 0;
}

export class Random {
  constructor(label) {
    this.a = hash32(`${label}/a`);
    this.b = hash32(`${label}/b`);
    this.c = hash32(`${label}/c`);
    this.d = 1;
    for (let i = 0; i < 12; i++) this.u32();
  }
  u32() {
    const t = (((this.a + this.b) | 0) + this.d) | 0;
    this.d = (this.d + 1) | 0;
    this.a = this.b ^ (this.b >>> 9);
    this.b = (this.c + (this.c << 3)) | 0;
    this.c = (((this.c << 21) | (this.c >>> 11)) + t) | 0;
    return t >>> 0;
  }
  float() {
    return (this.u32() * 2097152 + (this.u32() >>> 11)) / 9007199254740992;
  }
  fill(view) {
    const bytes = new Uint8Array(view.buffer, view.byteOffset, view.byteLength);
    for (let i = 0; i < bytes.length; i += 4) {
      const v = this.u32();
      bytes[i] = v;
      if (i + 1 < bytes.length) bytes[i + 1] = v >>> 8;
      if (i + 2 < bytes.length) bytes[i + 2] = v >>> 16;
      if (i + 3 < bytes.length) bytes[i + 3] = v >>> 24;
    }
    return view;
  }
  uuid() {
    const b = this.fill(new Uint8Array(16));
    b[6] = (b[6] & 15) | 64;
    b[8] = (b[8] & 63) | 128;
    let s = "";
    for (let i = 0; i < 16; i++) s += (i === 4 || i === 6 || i === 8 || i === 10 ? "-" : "") + (b[i] + 256).toString(16).slice(1);
    return s;
  }
}
