import { useEffect } from "react";
import { settingsOverviewStore, useSettingsOverviewStore } from "../../../stores/settingsOverview";
import { CodeBlock, Disclosure, InlineNotice } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./about.module.css";
import { FieldDim } from "./settingsField";

const CLASS = {
  root: requireClass(styles.root, "about.module.css", "root"),
  identity: requireClass(styles.identity, "about.module.css", "identity"),
  help: requireClass(styles.help, "about.module.css", "help"),
};

// The MIT license text Beautiful UI's own terms require reproducing
// verbatim (LICENSES/beautiful-ui.txt) - hardcoded here rather than a
// build-time `?raw` import, because vitest's default `test.css: false`
// breaks `?raw` for stylesheets (token-contract.test.ts's own comment)
// and this needed to work under the exact same test config without
// touching vite.config.ts. about.test.tsx asserts this string against the
// file read straight off disk, so the two can't drift silently.
const MIT_LICENSE_TEXT = `MIT License

Copyright (c) 2026 Shane Levine

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
`;

export { MIT_LICENSE_TEXT };

// The ISC and Feather MIT notices `lucide-react` ships (LICENSES/lucide.txt),
// reproduced verbatim: the licence requires the notice to travel with the
// copies of the icons a release ships. Kept as a literal, not a build-time
// `?raw` import, for the same test-config reason as the Beautiful UI text
// above; about.test.tsx compares this string against the file on disk.
const LUCIDE_LICENSE_TEXT = `ISC License

Copyright (c) 2026 Lucide Icons and Contributors

Permission to use, copy, modify, and/or distribute this software for any
purpose with or without fee is hereby granted, provided that the above
copyright notice and this permission notice appear in all copies.

THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES
WITH REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES OF
MERCHANTABILITY AND FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR
ANY SPECIAL, DIRECT, INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY DAMAGES
WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS, WHETHER IN AN
ACTION OF CONTRACT, NEGLIGENCE OR OTHER TORTIOUS ACTION, ARISING OUT OF
OR IN CONNECTION WITH THE USE OR PERFORMANCE OF THIS SOFTWARE.

---

The following Lucide icons are derived from the Feather project:

airplay, alert-circle, alert-octagon, alert-triangle, aperture, arrow-down-circle, arrow-down-left, arrow-down-right, arrow-down, arrow-left-circle, arrow-left, arrow-right-circle, arrow-right, arrow-up-circle, arrow-up-left, arrow-up-right, arrow-up, at-sign, calendar, cast, check, chevron-down, chevron-left, chevron-right, chevron-up, chevrons-down, chevrons-left, chevrons-right, chevrons-up, circle, clipboard, clock, code, columns, command, compass, corner-down-left, corner-down-right, corner-left-down, corner-left-up, corner-right-down, corner-right-up, corner-up-left, corner-up-right, crosshair, database, divide-circle, divide-square, dollar-sign, download, external-link, feather, frown, hash, headphones, help-circle, info, italic, key, layout, life-buoy, link-2, link, loader, lock, log-in, log-out, maximize, meh, minimize, minimize-2, minus-circle, minus-square, minus, monitor, moon, more-horizontal, more-vertical, move, music, navigation-2, navigation, octagon, pause-circle, percent, plus-circle, plus-square, plus, power, radio, rss, search, server, share, shopping-bag, sidebar, smartphone, smile, square, table-2, tablet, target, terminal, trash-2, trash, triangle, tv, type, upload, x-circle, x-octagon, x-square, x, zoom-in, zoom-out

The MIT License (MIT) (for the icons listed above)

Copyright (c) 2013-present Cole Bemis

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
`;

export { LUCIDE_LICENSE_TEXT };

/**
 * Settings -> About: app identity plus the credits the design language's
 * borrowed terms require. Version/commit ride the same evener/settings/
 * overview fetch General already uses (settingsOverviewStore) rather than a
 * second request - hub.version/hub.commit are the same fields General's own
 * "Hub version" row shows. Unlike General, a failed or not-yet-connected
 * fetch isn't fatal here: the credits below don't depend on the hub at all,
 * so only the identity line degrades (to a bare "evener hub", with the
 * store's already-friendly error in the dim caption).
 */
export function AboutSection() {
  const data = useSettingsOverviewStore((s) => s.data);
  const error = useSettingsOverviewStore((s) => s.error);

  useEffect(() => {
    void settingsOverviewStore.getState().fetch();
  }, []);

  const hub = data?.hub;

  return (
    <div className={CLASS.root}>
      <p className={CLASS.identity} data-testid="about-identity">
        evener hub
        {hub?.version !== undefined && <> {hub.version}</>}
        {hub?.commit !== undefined && <FieldDim> ({hub.commit})</FieldDim>}
      </p>
      {data === null && (
        <div aria-live="polite" data-testid="about-version-status">
          {hub?.version === undefined && error !== null && (
            <InlineNotice tone="neutral" live="off" data-reason="unavailable" data-testid="about-version-unavailable">
              Version unavailable: {error}
            </InlineNotice>
          )}
        </div>
      )}

      <p className={CLASS.help} data-testid="design-credit">
        The visual design language is adapted from Beautiful UI (https://www.beautifului.dev) by Shane Levine, used
        under the MIT License.
      </p>
      <Disclosure id="about-mit-license" summary="MIT License" data-testid="about-mit-license">
        <CodeBlock text={MIT_LICENSE_TEXT} fold={false} />
      </Disclosure>

      <p className={CLASS.help}>
        Schibsted Grotesk, Source Serif 4 and JetBrains Mono, used under the SIL Open Font License.
      </p>

      <p className={CLASS.help}>Icons from Lucide (https://lucide.dev), used under the ISC License.</p>
      <Disclosure id="about-lucide-license" summary="Lucide icon license" data-testid="about-lucide-license">
        <CodeBlock text={LUCIDE_LICENSE_TEXT} fold={false} />
      </Disclosure>

      <p className={CLASS.help}>Full third-party notices live in the repository.</p>
    </div>
  );
}
