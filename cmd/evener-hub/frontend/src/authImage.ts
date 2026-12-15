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
  const [resolved, setResolved] = useState<string | null | undefined>(() => (isProtectedImage(src) ? undefined : src));
  useEffect(() => {
    if (!isProtectedImage(src)) return setResolved(src);
    let active = true;
    let objectUrl: string | undefined;
    setResolved(undefined);
    loadProtectedImage(src).then(
      (url) => {
        if (!active) return URL.revokeObjectURL(url);
        objectUrl = url;
        setResolved(url);
      },
      () => active && setResolved(null),
    );
    return () => {
      active = false;
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
  }, [src]);
  return resolved;
}
