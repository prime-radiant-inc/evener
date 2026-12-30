// Package plugins manages Evener's plugin marketplaces and installed plugins.
// Under the account's plugin store it records marketplace sources, clones
// catalogs, publishes audited revisions, and selects directories at launch.
// It uses Git to fetch remote content and agent/plugin to validate it.
// See docs/internals/plugin-store.md for path and retention guarantees.
package plugins
