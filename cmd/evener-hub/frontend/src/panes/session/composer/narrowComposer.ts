// The composer's narrow-layout queries: the Duo cover and the landscape phone
// both reshape the control row. Stop/Send share a draft-aware slot at every
// width; Stop also stays in the menu. Steer is inline at every width, so its
// word is the only part a narrow pane drops, through composer.module.css's own
// container query rather than a JS gate.

import { LANDSCAPE_PHONE_QUERY, useMediaQuery } from "../../../shell/useIsMobile";

// The 466pt Duo cover is a viewport layout, not a narrow docked pane. Keep the
// lower edge above ordinary portrait phones so their composer stays unchanged.
export const DUO_COVER_QUERY = "(min-width: 440px) and (max-width: 500px) and (max-aspect-ratio: 3 / 4)";

export function useDuoCoverLayout(): boolean {
  return useMediaQuery(DUO_COVER_QUERY);
}

export function useLandscapePhoneLayout(): boolean {
  return useMediaQuery(LANDSCAPE_PHONE_QUERY);
}
