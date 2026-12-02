/** The wash on Find's current match (ruling 29): blue means selected. Shared
 * by the list's rows and by an entry inside a `details` group, so stepping
 * between matches inside one group paints the entry, not the whole group. */
export function findMatchHighlight(backgroundColor: string) {
	return { backgroundColor, borderRadius: 12, marginHorizontal: -8, paddingHorizontal: 8 };
}
