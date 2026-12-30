import { useEffect, useState } from "react";
import { prefsStore, usePrefsStore } from "../../../stores/prefs";
import { Button, Switch, useToasts } from "../../../widgets";
import styles from "./notifications.module.css";

type Permission = NotificationPermission | null;
type RequestState = "idle" | "pending" | "failed" | "dismissed";

function readPermission(): Permission {
  return window.Notification?.permission ?? null;
}

// Permission can change in site settings without a reload. Read the same
// property that the delivery channel checks, even on browsers without query().
function useNotificationPermission() {
  const [permission, setPermission] = useState(readPermission);
  useEffect(() => {
    let disposed = false;
    let status: PermissionStatus | undefined;
    const refresh = () => setPermission(readPermission());
    window.addEventListener("focus", refresh);
    window.addEventListener("pageshow", refresh);
    document.addEventListener("visibilitychange", refresh);
    async function subscribe() {
      try {
        const result = await navigator.permissions?.query({ name: "notifications" });
        if (disposed || !result) return;
        status = result;
        status.addEventListener("change", refresh);
        refresh();
      } catch {
        // Some browsers expose Permissions but reject the notifications name.
      }
    }
    void subscribe();
    return () => {
      disposed = true;
      status?.removeEventListener("change", refresh);
      window.removeEventListener("focus", refresh);
      window.removeEventListener("pageshow", refresh);
      document.removeEventListener("visibilitychange", refresh);
    };
  }, []);
  return [permission, setPermission] as const;
}

function notice(permission: Permission, request: RequestState, saved: boolean) {
  if (request === "pending") return "Waiting for your browser’s permission.";
  if (permission === null) return "This browser doesn’t support desktop notifications. Try Sound instead.";
  if (permission === "denied") return "Your browser blocks notifications. Allow them in this site’s permissions.";
  if (permission === "granted") return null;
  if (request === "failed") return "Couldn’t request permission. Check this site’s permissions and try again.";
  if (request === "dismissed" || saved) return "Turn on desktop notifications to request permission again.";
  return null;
}

function save(value: boolean) {
  prefsStore.getState().setNotification("os", value);
}

// Preserve a previously granted choice while blocked. Only expose effective
// delivery to the switch and alert scope, and let the user cancel resumption.
export function useDesktopNotifications() {
  const saved = usePrefsStore((s) => s.notifications.os);
  const [permission, setPermission] = useNotificationPermission();
  const [request, setRequest] = useState<RequestState>("idle");
  const { push } = useToasts();
  const enabled = saved && permission === "granted";

  async function change(value: boolean) {
    const current = readPermission();
    setPermission(current);
    setRequest("idle");
    if (!value || current === "granted") {
      save(value);
      return;
    }
    if (current !== "default") return;
    setRequest("pending");
    try {
      const decision = await Notification.requestPermission();
      setPermission(decision);
      setRequest(decision === "default" ? "dismissed" : "idle");
      save(decision === "granted");
      if (decision !== "granted") push("warning", "Browser notification permission was not granted");
    } catch {
      setPermission(readPermission());
      setRequest("failed");
      save(false);
      push("warning", "Could not request notification permission");
    }
  }

  return {
    enabled,
    control: (
      <DesktopNotifications
        enabled={enabled}
        saved={saved}
        permission={permission}
        request={request}
        onChange={change}
      />
    ),
  };
}

interface DesktopNotificationsProps {
  enabled: boolean;
  saved: boolean;
  permission: Permission;
  request: RequestState;
  onChange: (value: boolean) => void;
}

export function DesktopNotifications({ enabled, saved, permission, request, onChange }: DesktopNotificationsProps) {
  const message = notice(permission, request, saved);
  const paused = saved && !enabled && request !== "pending";
  return (
    <>
      <Switch
        label="Desktop notifications"
        checked={enabled}
        disabled={permission === null || permission === "denied"}
        pending={request === "pending"}
        onChange={onChange}
        description={
          <>
            Show a system alert when a session needs you or fails while this tab is in the background.
            {message && (
              <span
                role={request === "failed" ? "alert" : "status"}
                data-testid="notification-availability"
                className={request === "failed" ? styles.problem : styles.availability}
              >
                {message}
                {paused && " Alerts will resume when permission is granted."}
              </span>
            )}
          </>
        }
      />
      {message && paused && (
        <Button variant="secondary" onClick={() => onChange(false)}>
          Keep off
        </Button>
      )}
    </>
  );
}
