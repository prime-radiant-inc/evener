import { SESSION_ORDER_OPTIONS } from "../../../shell/sessionOrder";
import { useWebLayout } from "../../../shell/useIsMobile";
import {
  type ProjectSessionOrderPref,
  prefsStore,
  type SessionListStylePref,
  useDefaultSessionListStyle,
  usePrefsStore,
} from "../../../stores/prefs";
import { RadioGroup, type RadioGroupOption } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./theme.module.css";

const CLASS = {
  root: requireClass(styles.root, "theme.module.css", "root"),
  intro: requireClass(styles.intro, "theme.module.css", "intro"),
};

const THEME_OPTIONS: RadioGroupOption[] = [
  { value: "system", label: "System" },
  { value: "dark", label: "Dark" },
  { value: "light", label: "Light" },
];

const PHONE_DENSITY_OPTIONS: RadioGroupOption[] = [
  { value: "compact", label: "Compact" },
  { value: "comfortable", label: "Comfortable" },
];

const FONT_SIZE_OPTIONS: RadioGroupOption[] = [
  { value: "s", label: "S" },
  { value: "m", label: "M" },
  { value: "l", label: "L" },
  { value: "xl", label: "XL" },
];

const TRANSCRIPT_MEASURE_OPTIONS: RadioGroupOption[] = [
  { value: "reading", label: "Reading" },
  { value: "wide", label: "Wide" },
];

const SESSION_LIST_OPTIONS: RadioGroupOption[] = [
  { value: "auto", label: "Automatic" },
  { value: "flat", label: "Three lines" },
  { value: "compact", label: "Compact rows" },
];

// Appearance reads and writes browser preferences. System follows OS
// color changes.
export function ThemeSection() {
  const theme = usePrefsStore((s) => s.theme);
  const phoneDensity = usePrefsStore((s) => s.phoneDensity);
  const fontSize = usePrefsStore((s) => s.fontSize);
  const transcriptMeasure = usePrefsStore((s) => s.transcriptMeasure);
  const layout = useWebLayout();
  const sessionListStyle = usePrefsStore((s) => s.sessionListStyle[layout]);
  const projectSessionOrder = usePrefsStore((s) => s.projectSessionOrder);
  const automaticStyle = useDefaultSessionListStyle(layout) === "flat" ? "three lines" : "compact rows";

  return (
    <div className={CLASS.root} data-choice-layout="outlined">
      <p className={CLASS.intro}>Saved in this browser.</p>

      <RadioGroup
        label="Color theme"
        value={theme}
        options={THEME_OPTIONS}
        onChange={(value) => {
          prefsStore.getState().setTheme(value as "system" | "dark" | "light");
        }}
        description="System follows your device."
      />

      <RadioGroup
        label="Phone density"
        value={phoneDensity}
        options={PHONE_DENSITY_OPTIONS}
        onChange={(value) => prefsStore.getState().setPhoneDensity(value as "compact" | "comfortable")}
        description="Line spacing on screens under 900px."
      />

      <RadioGroup
        label="Font size"
        value={fontSize}
        options={FONT_SIZE_OPTIONS}
        onChange={(value) => prefsStore.getState().setFontSize(value as "s" | "m" | "l" | "xl")}
        description="Applies across the app."
      />

      <RadioGroup
        label="Transcript width"
        value={transcriptMeasure}
        options={TRANSCRIPT_MEASURE_OPTIONS}
        onChange={(value) => prefsStore.getState().setTranscriptMeasure(value as "reading" | "wide")}
        description="Reading keeps lines near 90 characters."
      />

      <div data-testid="session-list-style" className={styles.sessionStyle} data-layout={layout}>
        <RadioGroup
          label="Session list style"
          value={sessionListStyle}
          options={SESSION_LIST_OPTIONS}
          onChange={(value) => prefsStore.getState().setSessionListStyle(layout, value as SessionListStylePref)}
          description={`Automatic uses ${automaticStyle} on ${layout}.`}
        />
      </div>

      <RadioGroup
        label="Project session order"
        value={projectSessionOrder}
        options={SESSION_ORDER_OPTIONS}
        onChange={(value) => prefsStore.getState().setProjectSessionOrder(value as ProjectSessionOrderPref)}
        description="Sort each project by creation or last activity."
      />
    </div>
  );
}
