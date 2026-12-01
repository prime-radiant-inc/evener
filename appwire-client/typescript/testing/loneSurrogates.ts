// The surrogate halves in `text` that are not part of a complete pair: what a
// UTF-16 slice leaves behind when its cut lands inside a pair. A truncation
// test names the exact code unit a cut orphaned; a cut that drops the pair
// whole returns an empty list. The ranges are spelled out rather than read
// from surrogates.ts so this oracle stays independent of the predicates the
// code under test relies on.
export function loneSurrogateUnits(text: string): number[] {
  const lone: number[] = [];
  for (let i = 0; i < text.length; i += 1) {
    const code = text.charCodeAt(i);
    if (code >= 0xd800 && code <= 0xdbff) {
      const next = text.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) i += 1;
      else lone.push(code);
    } else if (code >= 0xdc00 && code <= 0xdfff) {
      lone.push(code);
    }
  }
  return lone;
}
