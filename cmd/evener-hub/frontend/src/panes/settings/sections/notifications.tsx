import { useId } from "react";
import { type NotificationKey, prefsStore, usePrefsStore } from "../../../stores/prefs";
import { InlineNotice, RadioGroup, type RadioGroupOption, Switch } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import { useDesktopNotifications } from "./DesktopNotifications";
import styles from "./notifications.module.css";
import { useIPhoneAlertPreferences } from "./useIPhoneAlertPreferences";

const CLASS = {
  root: requireClass(styles.root, "notifications.module.css", "root"),
  heading: requireClass(styles.heading, "notifications.module.css", "heading"),
  intro: requireClass(styles.intro, "notifications.module.css", "intro"),
};

const LOUD_SCOPE_OPTIONS: RadioGroupOption[] = [
  { value: "asks", label: "Questions, reply requests, approvals & errors" },
  { value: "all", label: "Everything needing me" },
];

export function NotificationsSection() {
  const notifications = usePrefsStore((s) => s.notifications);
  const loudScope = usePrefsStore((s) => s.notificationsLoudScope);
  const { preferences: iPhoneAlerts, setPreference: setIPhoneAlert } = useIPhoneAlertPreferences();
  const { enabled: desktopEnabled, control: desktopControl } = useDesktopNotifications();
  const nativeHeading = useId();
  const browserHeading = useId();

  function commitPlain(key: Exclude<NotificationKey, "os">, value: boolean) {
    prefsStore.getState().setNotification(key, value);
  }

  return (
    <div className={CLASS.root} data-switch-layout="trailing">
      {iPhoneAlerts && (
        <section aria-labelledby={nativeHeading} className={CLASS.root}>
          <h2 id={nativeHeading} className={CLASS.heading}>
            In-app alerts on this iPhone
          </h2>
          <Switch
            label="A session fails"
            checked={iPhoneAlerts.failures}
            onChange={(value) => setIPhoneAlert("failures", value)}
          />
          <Switch
            label="A session asks a question, needs approval, or needs your reply"
            checked={iPhoneAlerts.questions}
            onChange={(value) => setIPhoneAlert("questions", value)}
          />
          <Switch
            label="Hold alerts while reading or typing"
            checked={iPhoneAlerts.hold}
            onChange={(value) => setIPhoneAlert("hold", value)}
            description="They show when you leave the document or send."
          />
          <Switch
            label="Haptics"
            checked={iPhoneAlerts.haptics}
            onChange={(value) => setIPhoneAlert("haptics", value)}
          />
        </section>
      )}

      <section aria-labelledby={iPhoneAlerts ? browserHeading : undefined} className={CLASS.root}>
        {iPhoneAlerts ? (
          <h2 id={browserHeading} className={CLASS.heading}>
            In this browser
          </h2>
        ) : (
          <p className={CLASS.intro}>Saved in this browser.</p>
        )}
        <Switch
          label="Title bar count"
          checked={notifications.title}
          onChange={(value) => commitPlain("title", value)}
          description="Count sessions that need you, including failures, in the browser tab title."
        />

        <Switch
          label="Browser tab indicator"
          checked={notifications.favicon}
          onChange={(value) => commitPlain("favicon", value)}
          description="Color the tab icon by the most urgent session."
        />

        {desktopControl}

        <Switch
          label="Sound"
          checked={notifications.sound}
          onChange={(value) => commitPlain("sound", value)}
          description="Play a tone for new alerts while Evener is in the background."
        />

        {desktopEnabled || notifications.sound ? (
          <RadioGroup
            label="Alert for"
            value={loudScope}
            options={LOUD_SCOPE_OPTIONS}
            onChange={(value) => {
              prefsStore.getState().setNotificationsLoudScope(value as "asks" | "all");
            }}
            description="Applies to sound and desktop notifications only."
          />
        ) : (
          <InlineNotice tone="neutral" live="off">
            Turn on sound or desktop notifications to choose which events trigger alerts, including approval requests.
          </InlineNotice>
        )}
      </section>
    </div>
  );
}
