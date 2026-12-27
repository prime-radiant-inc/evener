import { expect, test } from "vitest";
import { steerTooltipLabel, submitTooltipLabel } from "./controlTooltips";

const modWord = /Mac|iPhone|iPad|iPod/.test(window.navigator.platform) ? "⌘" : "Ctrl";
const modEnter = `${modWord}+Enter`;
const steerChord = "Shift+Enter";

const sendCases = [
  { canQueue: false, enterToSend: false, chord: modEnter },
  { canQueue: true, enterToSend: false, chord: modEnter },
  { canQueue: false, enterToSend: true, chord: "Enter" },
  { canQueue: true, enterToSend: true, chord: "Enter" },
];

test.each(sendCases)(
  "the Send tooltip for canQueue=$canQueue enterToSend=$enterToSend",
  ({ canQueue, enterToSend, chord }) => {
    const label = submitTooltipLabel({ canQueue, enterToSend });
    expect(label).toContain(chord);
    if (enterToSend) expect(label).not.toContain(modEnter);
    expect(new Set(sendCases.map((sendCase) => submitTooltipLabel(sendCase))).size).toBe(sendCases.length);
  },
);

const steerCases = [
  { recoveryFenced: false, enterToSend: false, foreignHarness: undefined, chord: steerChord },
  { recoveryFenced: false, enterToSend: true, foreignHarness: undefined, chord: null },
  { recoveryFenced: false, enterToSend: false, foreignHarness: true, chord: steerChord },
  { recoveryFenced: false, enterToSend: true, foreignHarness: true, chord: null },
  { recoveryFenced: true, enterToSend: false, foreignHarness: undefined, chord: null },
  { recoveryFenced: true, enterToSend: true, foreignHarness: undefined, chord: null },
];

test.each(steerCases)(
  "the Steer tooltip for recoveryFenced=$recoveryFenced enterToSend=$enterToSend foreignHarness=$foreignHarness",
  ({ recoveryFenced, enterToSend, foreignHarness, chord }) => {
    const label = steerTooltipLabel({ recoveryFenced, enterToSend, foreignHarness });
    if (chord === null) expect(label).not.toContain(steerChord);
    else expect(label).toContain(chord);
    if (recoveryFenced) {
      expect(label).not.toBe(steerTooltipLabel({ recoveryFenced: false, enterToSend, foreignHarness }));
      expect(label).toBe(steerTooltipLabel({ recoveryFenced: true, enterToSend: !enterToSend }));
    } else if (foreignHarness) {
      expect(label).not.toBe(steerTooltipLabel({ recoveryFenced: false, enterToSend }));
    }
  },
);
