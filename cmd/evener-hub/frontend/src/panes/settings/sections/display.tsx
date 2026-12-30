import { prefsStore, usePrefsStore } from "../../../stores/prefs";
import { Switch } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./display.module.css";

const CLASS = {
  root: requireClass(styles.root, "display.module.css", "root"),
  intro: requireClass(styles.intro, "display.module.css", "intro"),
};

/**
 * Browser-local composer preference, composed into Input & shortcuts.
 */
export function DisplaySection() {
  const enterToSend = usePrefsStore((s) => s.enterToSend);

  return (
    <div className={CLASS.root}>
      <p className={CLASS.intro}>These switches apply across tabs in this browser.</p>

      <Switch
        label="Enter sends"
        checked={enterToSend}
        onChange={(value) => prefsStore.getState().setEnterToSend(value)}
        description={
          enterToSend
            ? "Enter sends a message or starts a new session. Shift + Enter adds a line. Use Steer to redirect a running agent."
            : "Enter adds a line. ⌘/Ctrl + Enter sends a message or starts a new session. Shift + Enter steers a running agent."
        }
      />
    </div>
  );
}
