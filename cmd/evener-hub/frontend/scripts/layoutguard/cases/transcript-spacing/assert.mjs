import { applyViewport, clearViewportOverride, evaluate, navigateTo } from "../../../browserGuardCdp.mjs";
import { readFileSync } from "node:fs";
import { checkActivity } from "./activity.mjs";

const { viewport: desktopViewport } = JSON.parse(readFileSync(new URL("./case.json", import.meta.url), "utf8"));
const phoneViewport = { width: 466, height: 678, mobile: true, touch: true, deviceScaleFactor: 3 };

export default async function assert(desktop, { page }) {
  let phone;
  let intentRead;
  const toolRow = (...args) =>
    evaluate(page.send, `import('/src/dev/transcript-spacing-guard.tsx').then(m => m.measureToolRow(...${JSON.stringify(args)}))`);
  const toolsRead = await toolRow("tools");
  const toolsEdit = await toolRow("tools", "edit_file");
  const toolsWrite = await toolRow("tools", "write_file");
  const expandedEdit = await toolRow("tools", "edit_file", true);
  const noInline = await toolRow("tools", "shell");
  const failures = [];
  const check = (condition, reason) => {
    if (!condition) failures.push(reason);
  };
  const fileDivider = await checkActivity(page, check, "mouse");
  check(fileDivider.fine === desktop.fine, `desktop pointer changed before file clicks: fine ${desktop.fine} -> ${fileDivider.fine}`);
  try {
    await applyViewport(page.send, phoneViewport);
    phone = await evaluate(page.send, "window.measure()");
    await applyViewport(page.send, { ...phoneViewport, width: 382 });
    intentRead = await toolRow("intent");
  } finally {
    await clearViewportOverride(page.send);
    await applyViewport(page.send, desktopViewport);
  }
  // Linux headless Chrome may report pointer:none. Message spacing is the same
  // for fine and absent pointers; exercise desktop CSS with touch disabled.
  check(desktop.width === 1200 && !desktop.coarse && phone.width === 466 && phone.coarse, "incorrect viewport or pointer");
  check(
    toolsRead.width === 1200 && !toolsRead.coarse && toolsRead.intent && toolsRead.callHeight <= 50,
    `anchored Tools read exceeded the 50px baseline: ${JSON.stringify(toolsRead)}`,
  );
  check(
    intentRead.width === 382 && intentRead.coarse && !intentRead.intent &&
      Math.abs(intentRead.firstTextCenter - intentRead.iconCenter) <= 1,
    `anchored Intent read lost first-line icon alignment: ${JSON.stringify(intentRead)}`,
  );
  for (const [sample, min] of [[toolsRead, 28], [intentRead, 44]]) {
    check(
      sample.bodyClosed && sample.anchored && sample.textLines === 1 && sample.openSize.every((size) => size >= min) &&
        sample.openInsets.every((inset) => inset >= 0) && sample.openHits.every(Boolean),
      `anchored Open lost its independent ${min}px target: ${JSON.stringify(sample)}`,
    );
  }
  for (const [tool, sample] of [["edit_file", toolsEdit], ["write_file", toolsWrite]]) {
    check(
      sample.intent && sample.bodyClosed && !sample.anchored && sample.textLines === 1 && sample.callHeight <= 50 &&
        sample.openSize.length === 2 && sample.openSize.every((size) => size >= 28) &&
        sample.openInsets.every((inset) => inset >= 0) && sample.openHits.every(Boolean),
      `${tool}: expected a compact Tools row with an independent 28px trailing Open: ${JSON.stringify(sample)}`,
    );
  }
  check(expandedEdit.intent && !expandedEdit.bodyClosed && expandedEdit.callPadding === "4px" && expandedEdit.openSize.length === 2,
    `expanded edit lost its regular inset or inline target: ${JSON.stringify(expandedEdit)}`);
  check(noInline.intent && noInline.bodyClosed && noInline.callPadding === "4px" && noInline.openSize.length === 0,
    `Tools row without inline Open lost its regular inset: ${JSON.stringify(noInline)}`);
  for (const [surface, { conversation, specimen, fontsLoaded }] of Object.entries({ desktop, phone })) {
    check(fontsLoaded, `${surface}: local font did not load`);
    check(specimen.map(({ theme }) => theme).join("/") === "dark/light", `${surface}: expected both specimen themes`);
    for (const { theme, heights, printed } of specimen) {
      check(heights.join("/") === "2/4/8/16", `${surface}/${theme}: bars were ${heights.join("/")}, expected 2/4/8/16`);
      check(printed.join("/") === heights.join("/"), `${surface}/${theme}: ${printed.join("/")} printed for ${heights.join("/")} bars`);
    }
    const [opener, reply, continuation, next] = conversation;
    check(opener.margin === 16 && next.margin === 16, `${surface}: exchange margins were ${opener.margin}/${next.margin}, expected 16/16`);
    check(continuation.margin === 4, `${surface}: continuation margin was ${continuation.margin}, expected 4`);
    check(continuation.gap < next.gap && reply.gap < next.gap, `${surface}: exchange boundary must exceed within-exchange gaps`);
    for (const message of conversation) {
      check(message.fontSize === 16 && message.lineHeight === 23.2, `${surface}/${message.id}: changed text metrics`);
    }
    for (const message of [opener, continuation, next]) {
      check(message.fill !== "rgba(0, 0, 0, 0)", `${surface}/${message.id}: expected a filled bubble`);
      check(message.padding.join("/") === "8/12/8/12", `${surface}/${message.id}: changed filled padding`);
    }
    check(reply.padding.join("/") === "2/0/2/0", `${surface}: reply padding was ${reply.padding.join("/")}, expected 2/0/2/0`);
  }
  const activity = phone.activity;
  if (!activity) return { pass: false, reason: [...failures, "phone activity was not measured"].join("; ") };
  check(activity.columnWidths.join("/") === "350/350" && activity.groupSizes.join("/") === "1/1" && activity.groupsOpen,
    "expected two open 1-action dividers at a 350px column width");
  check(activity.thoughtBetween && !activity.thoughtOpen && activity.exitMark, "expected collapsed Thought between the groups and the first call's exit mark");
  check(activity.lines.join("/") === "2/2", `expected 2/2 lines, got ${activity.lines.join("/")}`);
  const interval = activity.centers[1] - activity.centers[0];
  check(interval >= 132 && interval <= 136 && 165.953125 - interval >= 30, `reference interval ${interval}px`);
  const { adjacent, grouped, rows } = phone.staticCalls;
  const staticLineGap = rows[1].line[0] - rows[0].line[1];
  const staticTextGap = rows[1].text[0] - rows[0].text[1];
  check(
    adjacent && grouped && rows.every(({ height, interactive, text }) => !interactive && height < 44 && text[1] > text[0]),
    `expected adjacent noninteractive calls in one action group: ${JSON.stringify(phone.staticCalls)}`,
  );
  check(staticLineGap === 4 && staticTextGap >= 4, `static line/text gaps: ${staticLineGap}/${staticTextGap}px`);
  const reducedMotion = () => evaluate(page.send, 'matchMedia("(prefers-reduced-motion: reduce)").matches');
  const before = await reducedMotion();
  const interactions = await checkActivity(page, check);
  // Use the same target as the next case, after replacing the document.
  await navigateTo(page, "about:blank");
  const after = await reducedMotion();
  check(before === after, `reduced motion changed across case navigation: ${before} -> ${after}`);
  const measurements = JSON.stringify({
    desktop, phone, toolsRead, intentRead, toolsEdit, toolsWrite, expandedEdit, noInline, interval, staticLineGap, staticTextGap, fileDivider, interactions, reducedMotion: { before, after },
  });
  return { pass: failures.length === 0, reason: [...failures, measurements].join("; ") };
}
