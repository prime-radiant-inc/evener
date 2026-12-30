# Building web UI with Harbor

Read the [Harbor design system](../web-ui/design-system.md) before changing
the hub. This page covers implementation and verification. Keep the design
rule in Harbor and the public API in TypeScript.

## Where the truth lives

- **Tokens.** [tokens.css](../../cmd/evener-hub/frontend/src/styles/tokens.css)
  owns web colors, type, spacing, shape, depth and motion. Use semantic roles.
  When a value changes, check the corresponding [exported palette](../../appwire-client/typescript/palette.ts)
  and [documentation theme](../../docs-site/.vitepress/theme/style.css).
  The [Swift design system](../../ios/design/README.md) owns native views.
- **Widgets.** Choose from the [widget directory](../web-ui/design-system.md#widget-directory).
  Import from `src/widgets/index.ts`. Follow the linked declarations for
  current props. Use `SidebarTab` in Sessions and Overview, `Tabs` for an
  ordinary tab panel, `RadioGroup` for a preference and `SegmentedControl`
  for a change of view.
- **Icons:** use the [action icon guide](../web-ui/design-system.md#action-icons)
  to choose the Lucide drawing, stroke and size. Use `currentColor`, keep the
  glyph decorative (`aria-hidden="true"`, `focusable="false"`) and name the
  control. Preview icon-only and labeled controls at their actual size in
  `/dev/widgets`.
- **Shared surface recipes:** `src/styles/surface.module.css` owns the grouped
  surface and its hairline-divided rows and the [transcript tool-row spacing](../web-ui/design-system.md#inline-tools-and-delegates).
  `src/styles/railseat.module.css` owns the
  transcript's icon-rail seat. A stylesheet `composes:` these, one class per
  `composes` line, instead of restating the declarations.
- **Motion.** Follow the [motion recipes](../web-ui/motion.md) for timing,
  keyboard focus, cancellation and reduced motion.
- **Examples.** Open the [development galleries](../web-ui/README.md#the-examples-are-the-running-app)
  and the screen that uses the control. Check keyboard and pointer operation
  before and after changing the available width.

## The rules

1. **Compose from widgets.** A button is `Button` or `IconButton`, a text
   field is `Input` or `Textarea`, a choice is `Select`, `SegmentedControl`,
   `RadioGroup`, or `Switch`, a count is `Badge`, a label pill is `Chip`, an
   empty pane is `EmptyState` (`size="compact"` inside a list or section), a
   modal is `Dialog`/`Sheet`/`ConfirmDialog`. An inline status, hint, or
   error is `InlineNotice`; a list row is `ListRow`; an uppercase group label
   is `Eyebrow`; label/value facts are `PropertyList`; a shortcut reference
   is `ShortcutList`; an inline text action is `Button variant="link"`;
   screen-reader-only text is `VisuallyHidden`.
   Do not write a raw `<button>`, `<input>`, `<select>`, or `<textarea>`
   outside `src/widgets/`, and do not write a module class that re-creates a
   widget (`.chip`, `.card`, `.empty`, `.notice`, `.srOnly`, ...).
2. **Import widgets from the barrel.** Use `import { Button } from "../../widgets"`.
   Never import a widget from `widgets/button` or `widgets/internal/`.
3. **Never style a widget's insides.** No descendant, `:global`, or
   attribute selectors that reach into a widget's DOM, and no wrapper div
   whose only job is overriding a widget's look. If a widget needs to look
   different in your context, that is a widget change (below), not a local
   override. Layout around a widget (grid placement, gaps, alignment) is
   yours; the widget's own box is not.
4. **Tokens only.** Use `var(--name)` for color, space, radius, type,
   weight, z-index, shadow and duration. Keep intent regular. Share blue
   across attention, activity and selection, with distinct labels or shapes.
   Use danger ink for destructive actions and genuine failures.
5. **Use the right widget for the state.** Loading is `Skeleton` or
   `Loader`, not an `EmptyState` titled "Loading…". Destructive
   confirmation is `ConfirmDialog`, not a hand-built dialog.
6. **Show a status once.** Use `StatusDot` or `SubagentDot` where a mark
   adds information. Omit it when it duplicates the live section heading.
   Include a readable label or accessible name. Keep separate failure signals
   and respect reduced motion.

## When no widget fits

Work down this list and stop at the first step that holds:

1. **A widget fits as-is.** Use it. Visual drift from what you pictured is
   not a reason to hand-roll; the widget's look is the system's look.
2. **A widget almost fits.** Extend it: add the prop or variant to the
   widget, and only if a second call site needs it or it fixes a real misuse.
   A one-site need usually means the design should bend to the widget
   instead.
3. **The pattern recurs and no widget covers it.** Add a new widget.
4. **It is genuinely bespoke** (transcript grammar like `ToolRunGroup`, a
   composite with its own roving focus, a drag surface). Keep it local and
   say why in a comment at the definition.

Raise steps 2 and 3 with Jesse before building them: the widget API is
locked and documented, so changing it is a design decision.

## Adding or extending a widget

A widget is `src/widgets/<name>/` holding `index.tsx`, `<name>.module.css`,
and `<name>.test.tsx`. Every widget change lands with all of:

- a public export in `src/widgets/index.ts`,
- live examples of the new states under `src/dev/gallery-sections/` in both themes,
- a [directory entry](../web-ui/design-system.md#widget-directory) for a new export
  and a change to the owning usage rule where needed,
- tests that drive the widget through its role and accessible name.

A widget that portals, measures against the viewport, or listens on
`document`/`window` must resolve the realm it rendered into, not the
module-scope globals: a Dockview popout is a separate Window with its own
Document and constructors. Resolve from the widget's own root element ref on
each render/effect with `ownerDocumentOf`/`ownerWindowOf` from
`src/widgets/internal/documentRealm.ts` (internal, not barrelled), and compare
`nodeType` (`1` element, `9` document) rather than cross-realm `instanceof`.

## Checking your work

1. Run `node scripts/ds-audit.mjs` from `cmd/evener-hub/frontend`. Compare the
   result before and after. Use `--files bypass` to find candidate raw controls
   and widget lookalikes. Inspect each result. A literal zero, a custom property
   set at runtime or a class name alone cannot establish a defect.
2. Run the relevant [frontend gates](frontend-gates.md). `make test-web`
   includes typechecking, Biome and unit tests. Gallery discovery compares
   directories with sections. Review additional exports and states explicitly.
3. Use [Harbor’s visual checklist](../web-ui/design-system.md#review-before-shipping)
   to verify color contrast, wrapping, depth, focus visibility and reduced motion
   in the running app. Include the relevant screenshots in the change description.
   Keep [automated coverage](web-testing.md) focused on behavior.
