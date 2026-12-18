// isWebHref reports whether a value is an absolute web address. It is the one
// definition of "this href leaves the app", shared by widgets that decide link
// behavior and by pane logic that renders a server-provided pointer. It has no
// React or CSS dependency, so non-rendering modules can read it too.
export function isWebHref(href: string | undefined): boolean {
  return href !== undefined && /^https?:\/\//.test(href);
}
