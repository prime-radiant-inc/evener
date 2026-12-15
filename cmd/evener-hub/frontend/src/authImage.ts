import { useEffect, useState } from "react";
import { authHeaders, readAuthToken } from "./authToken";

function isProtectedImage(src: string): boolean {
  if (!readAuthToken()) return false;
  try {
    const url = new URL(src, window.location.href);
    return url.origin === window.location.origin && url.protocol !== "data:" && url.protocol !== "blob:";
  } catch {
    return false;
  }
}
export async function loadProtectedImage(src: string): Promise<string> {
  if (!isProtectedImage(src)) return src;
  const response = await fetch(src, { headers: authHeaders() });
  if (!response.ok) throw new Error(`image request failed: ${response.status}`);
  return URL.createObjectURL(await response.blob());
}
export function useProtectedImage(src: string): string | null | undefined {
  const [resolved, setResolved] = useState<{ source: string; url: string | null | undefined }>(() => ({
    source: src,
    url: isProtectedImage(src) ? undefined : src,
  }));
  const current = resolved.source === src ? resolved.url : isProtectedImage(src) ? undefined : src;
  useEffect(() => {
    if (!isProtectedImage(src)) return setResolved({ source: src, url: src });
    let active = true;
    let objectUrl: string | undefined;
    setResolved({ source: src, url: undefined });
    loadProtectedImage(src).then(
      (url) => {
        if (!active) return URL.revokeObjectURL(url);
        objectUrl = url;
        setResolved({ source: src, url });
      },
      () => active && setResolved({ source: src, url: null }),
    );
    return () => {
      active = false;
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
  }, [src]);
  return current;
}
