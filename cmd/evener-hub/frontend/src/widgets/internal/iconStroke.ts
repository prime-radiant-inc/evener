/**
 * The one optical stroke weight every icon in the app paints, in CSS pixels.
 *
 * Icons are drawn on the icon family's 24-unit grid, whose units scale with
 * the box: the family's own 2-unit stroke paints ~1.17px on a 14px box and
 * thins further at 12px. An icon therefore declares this weight and exempts
 * it from that scale (`nonScalingStroke`), so the drawn thickness is the same
 * at every box size - the calibration the hand-drawn set never had.
 */
export const ICON_STROKE = 1.5;
