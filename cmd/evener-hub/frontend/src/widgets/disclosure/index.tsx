import type { ReactNode } from "react";
import { Chevron } from "../chevron";
import { requireClass } from "../internal/requireClass";
import styles from "./disclosure.module.css";
import { isDisclosureOpen, setDisclosureOpen } from "./disclosureStore";

const CLASS = {
  details: requireClass(styles.details, "disclosure.module.css", "details"),
  summary: requireClass(styles.summary, "disclosure.module.css", "summary"),
  summaryContent: requireClass(styles.summaryContent, "disclosure.module.css", "summaryContent"),
  chevron: requireClass(styles.chevron, "disclosure.module.css", "chevron"),
  body: requireClass(styles.body, "disclosure.module.css", "body"),
};

interface DisclosureCommonProps {
  summary: ReactNode;
  /** The disclosure's own glyph, when it must lead the summary text instead of
   * trailing it. It receives the widget's open state, and supplying it replaces
   * the built-in trailing chevron: one triangle, turned by the widget, with no
   * caller descendant selector. */
  leading?: (open: boolean) => ReactNode;
  /** The summary's accessible name, for a caller whose visible summary content
   * is not the name a reader needs. It receives the widget's open state;
   * returning undefined leaves the visible content as the name. */
  summaryAriaLabel?: (open: boolean) => string | undefined;
  /** Caller layout for the widget's summary (card-row geometry and the like). */
  summaryClassName?: string;
  children: ReactNode;
  /** "quiet" drops the hover fill, the open-state wash, and the summary's
   * inline inset: chevron and summary text in the content column, the body
   * below. For rows inside a reading surface such as the transcript.
   * "rule" centres the summary as a caption between two hairlines, with no
   * chevron and no washes: a quiet divider that folds a run of transcript
   * actions. */
  variant?: "default" | "quiet" | "rule";
  disabled?: boolean;
  "data-testid"?: string;
}

type DisclosureStateProps =
  | { id: string; defaultOpen?: boolean; ignoreBaseline?: boolean; open?: never; onOpenChange?: never }
  | {
      open: boolean;
      onOpenChange(open: boolean): void;
      id?: never;
      defaultOpen?: never;
      ignoreBaseline?: never;
    };

export type DisclosureProps = DisclosureCommonProps & DisclosureStateProps;

type StoreBackedDisclosureProps = DisclosureCommonProps & {
  id: string;
  defaultOpen?: boolean;
  /** Keep the row on `defaultOpen` through the transcript's expand-all and
   * collapse-all baselines; a reader's own click still wins. */
  ignoreBaseline?: boolean;
};

type ControlledDisclosureProps = DisclosureCommonProps & {
  open: boolean;
  onOpenChange(open: boolean): void;
};

interface DisclosureViewProps extends DisclosureCommonProps {
  open: boolean;
  requestToggle(): void;
}

function DisclosureView({
  summary,
  leading,
  summaryAriaLabel,
  summaryClassName,
  children,
  variant = "default",
  disabled = false,
  open,
  requestToggle,
  "data-testid": testId,
}: DisclosureViewProps) {
  return (
    <details className={CLASS.details} open={open} data-testid={testId} data-variant={variant}>
      {/* biome-ignore lint/a11y/noStaticElementInteractions: <summary> is natively keyboard-operable; see ToolCallItem.tsx */}
      <summary
        className={summaryClassName ? `${CLASS.summary} ${summaryClassName}` : CLASS.summary}
        aria-label={summaryAriaLabel?.(open)}
        aria-disabled={disabled || undefined}
        tabIndex={disabled ? -1 : undefined}
        onClick={(event) => {
          if ((event.target as Element | null)?.closest?.("a[href]")) return;
          event.preventDefault();
          if (!disabled) requestToggle();
        }}
      >
        {variant === "rule" || leading !== undefined ? (
          <>
            {leading?.(open)}
            {summary}
          </>
        ) : (
          <span className={CLASS.summaryContent}>
            {summary}
            <span className={CLASS.chevron} aria-hidden="true">
              <Chevron open={open} />
            </span>
          </span>
        )}
      </summary>
      {open && <div className={CLASS.body}>{children}</div>}
    </details>
  );
}

function StoreBackedDisclosure({ ignoreBaseline, ...props }: StoreBackedDisclosureProps) {
  const open = isDisclosureOpen(props.id, props.defaultOpen ?? false, ignoreBaseline ? { ignoreBaseline } : undefined);
  // Flip what the reader sees: an expand-all baseline can hold the row open
  // with no explicit choice recorded, and the click must still close it.
  return <DisclosureView {...props} open={open} requestToggle={() => setDisclosureOpen(props.id, !open)} />;
}

function ControlledDisclosure(props: ControlledDisclosureProps) {
  return <DisclosureView {...props} open={props.open} requestToggle={() => props.onOpenChange(!props.open)} />;
}

export function Disclosure(props: DisclosureProps) {
  if ("open" in props) {
    return <ControlledDisclosure {...(props as ControlledDisclosureProps)} />;
  }
  return <StoreBackedDisclosure {...(props as StoreBackedDisclosureProps)} />;
}
