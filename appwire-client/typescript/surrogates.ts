// A UTF-16 surrogate pair (a code point at U+10000 and up) is two code units
// that mean nothing alone. The client's head clips and tail slices step their
// cut one unit inward when the kept edge would be half of a pair whose mate
// fell on the dropped side, and the UTF-8 encoder rejects a surrogate code
// point outright; these two range predicates are the one owner of those
// decisions. Each reads a single UTF-16 code unit.
export function isHighSurrogate(codeUnit: number): boolean {
  return codeUnit >= 0xd800 && codeUnit <= 0xdbff;
}

export function isLowSurrogate(codeUnit: number): boolean {
  return codeUnit >= 0xdc00 && codeUnit <= 0xdfff;
}
