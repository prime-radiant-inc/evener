import { _resetIOSDetectionForTests } from "@tanstack/react-virtual";

const IPHONE_USER_AGENT =
  "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1";

/** Installs the iPhone WebKit user agent for iOS gesture tests and restores it after. */
export function installIosUserAgent() {
  const original = Object.getOwnPropertyDescriptor(navigator, "userAgent");
  Object.defineProperty(navigator, "userAgent", { configurable: true, get: () => IPHONE_USER_AGENT });
  _resetIOSDetectionForTests();
  return () => {
    if (original) Object.defineProperty(navigator, "userAgent", original);
    else Reflect.deleteProperty(navigator, "userAgent");
    _resetIOSDetectionForTests();
  };
}
