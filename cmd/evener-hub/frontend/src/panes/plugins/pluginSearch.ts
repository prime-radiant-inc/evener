// Catalog search includes the description even though it appears only
// in the sheet. An installed entry alone has only its two names to search.
type CatalogQueryFields = { name: string; description?: string; category?: string };
type InstalledQueryFields = { plugin: string; marketplace: string };

export function pluginMatchesQuery(plugin: CatalogQueryFields | InstalledQueryFields, query: string): boolean {
  const q = query.toLowerCase();
  return "plugin" in plugin
    ? plugin.plugin.toLowerCase().includes(q) || plugin.marketplace.toLowerCase().includes(q)
    : plugin.name.toLowerCase().includes(q) ||
        (plugin.description ?? "").toLowerCase().includes(q) ||
        (plugin.category ?? "").toLowerCase().includes(q);
}

/** A marketplace row is addressed by its name. */
export function marketplaceMatchesQuery(name: string, query: string): boolean {
  return name.toLowerCase().includes(query.toLowerCase());
}
