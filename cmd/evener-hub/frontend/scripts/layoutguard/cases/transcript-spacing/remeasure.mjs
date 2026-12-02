import { isDeepStrictEqual } from "node:util";

// Keep the same mounted controls and the reader's explicit disclosure choices
// throughout reflow. Virtual-list restoration is covered by transcriptscrollguard.
export async function checkRemeasurement({ read, viewport, controls, edges, states, check }) {
  const chosen = await read(states, controls);
  const results = [];
  for (const [width, coarse, size, density, theme] of [
    [382, true, "s", "compact", "dark"],
    [382, true, "xl", "comfortable", "light"],
    [699, true, "m", "compact", "light"],
    [700, true, "m", "comfortable", "dark"],
    [951, true, "m", "compact", "dark"],
    [1200, false, "m", "compact", "light"],
  ]) {
    await viewport(width, coarse);
    const m = await read(
      ([size, density, theme]) => {
        const root = document.documentElement;
        root.dataset.theme = theme;
        Object.assign(document.body.dataset, { fontSize: size, phoneDensity: density });
        const call = document.querySelector('[data-item-id="failed-call"]');
        const btn = call.querySelector('[data-testid="tool-row-trigger"]');
        const divider = document.querySelector('[data-guard-group="first-call"] summary');
        const icon = call.querySelector('[data-testid="tool-row-icon-slot"]').getBoundingClientRect();
        const intent = call.querySelector('[data-testid="tool-row-intent"]');
        const text = intent.getBoundingClientRect();
        const box = call.getBoundingClientRect();
        return {
          width: innerWidth,
          coarse: matchMedia("(any-pointer: coarse)").matches,
          fine: matchMedia("(pointer: fine)").matches,
          size: getComputedStyle(intent).fontSize,
          density: getComputedStyle(document.body).getPropertyValue("--density-scale").trim(),
          ink: getComputedStyle(intent).color,
          overflow: root.scrollWidth - root.clientWidth,
          iconOffset: icon.left - box.left,
          textOffset: text.left - box.left,
          firstLineOffset: icon.top - text.top,
          callHeight: box.height,
          intentHeight: btn.getBoundingClientRect().height,
          dividerHeight: divider.getBoundingClientRect().height,
          dividerPadding: getComputedStyle(divider).paddingBlock,
        };
      },
      [size, density, theme],
    );
    const note = `${width}/${size}/${density}/${theme}: ${JSON.stringify(m)}`;
    check(m.width === width && m.coarse === coarse && m.overflow === 0, note);
    // The failed call's own box is the band: its --surface-1 slab spans the
    // icon rail above 700px (toolcallitem.module.css), so its leading glyph
    // sits on the box's left edge with the text one gutter in - the shape a
    // phone row already has, where the gutter has collapsed.
    check(m.iconOffset === 0 && m.textOffset > 0, note);
    check(Math.abs(m.firstLineOffset) < 1 && m.dividerPadding === "2px", note);
    if (!coarse) check(m.dividerHeight < 44, `desktop header ${note}`);
    for (const selector of controls) {
      const e = await read(edges, selector);
      check(
        (!coarse || (e.height >= 44 && e.width >= 44)) && e.contained && e.hits.every(Boolean),
        `${note} ${selector}: ${JSON.stringify(e)}`,
      );
    }
    check(isDeepStrictEqual(await read(states, controls), chosen), `lost disclosure choices: ${note}`);
    results.push(m);
  }
  check(
    parseFloat(results[0].size) < parseFloat(results[1].size) &&
      results[0].callHeight < results[1].callHeight &&
      results[0].density === "1" &&
      results[1].density === "1.25" &&
      results[0].ink !== results[1].ink,
    `font, theme or density did not reflow: ${JSON.stringify(results.slice(0, 2))}`,
  );
  return results;
}
