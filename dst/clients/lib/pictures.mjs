// How a view names a picture: by the first 16 hex digits of the SHA-256 of its bytes.

import { createHash } from "node:crypto";

const digests = new Map();
const known = new WeakMap();
const digest = (bytes) => createHash("sha256").update(bytes).digest("hex").slice(0, 16);

export function digestOf(bytes) {
  let name = known.get(bytes);
  if (name === undefined) known.set(bytes, (name = digest(bytes)));
  return name;
}
export function sha(base64) {
  let name = digests.get(base64);
  if (name === undefined) {
    if (digests.size > 2000) digests.clear();
    digests.set(base64, (name = digest(Buffer.from(base64, "base64"))));
  }
  return name;
}

const INLINE = /^data:[^,]*;base64,(.*)$/s;
// What `src` promises. The hub's addresses hold the digest of the bytes behind them.
export const promised = (src) => {
  const inline = INLINE.exec(src)?.[1];
  return inline !== undefined ? sha(inline) : (/([0-9a-f]{16})[0-9a-f]{48}(?:[/?#]|$)/.exec(src)?.[1] ?? src);
};
// What `src` shows once it was asked for: the name of the bytes that came, or `broken:` and what it promises.
export function shownAs(realm, src) {
  const picture = realm.pictures.get(realm.absolute(src));
  if (picture === null) return `broken:${promised(src)}`;
  return picture?.bytes ? digestOf(picture.bytes) : promised(src);
}
// What a person sees of a picture that has loaded, was not one, or is not there yet.
export const describe = (picture) => (picture === null ? "<broken picture>" : picture === undefined ? "<no picture yet>" : picture.bytes === null ? "<picture>" : `<picture ${digestOf(picture.bytes)}>`);
