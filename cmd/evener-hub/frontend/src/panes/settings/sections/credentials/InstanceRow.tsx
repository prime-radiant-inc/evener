// InstanceRow.tsx: one provider instance in Providers & credentials. Local
// rows have a left availability Switch and a separate edit chevron; credential
// actions and layered details live in InstanceSheet. The section owns writes.
// Remote host listings use a read-only ListRow with no local availability or
// edit controls. Both variants share identity, chips, and endpoint metadata.
import type { InstanceEntry } from "@evener/appwire-client";
import { activeSourceLabel, fromEnvironment, styleInfoText } from "@evener/appwire-client";
import { Button, Chevron, Chip, IconButton, ListRow, Switch, VisuallyHidden } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { type CredentialState, credentialState } from "./credentialState";
import styles from "./InstanceRow.module.css";

const CLASS = {
  row: requireClass(styles.row, "InstanceRow.module.css", "row"),
  meta: requireClass(styles.meta, "InstanceRow.module.css", "meta"),
  main: requireClass(styles.main, "InstanceRow.module.css", "main"),
  chips: requireClass(styles.chips, "InstanceRow.module.css", "chips"),
};

// The one meta line: the unconfigured label is the more important signal and
// leads; style info (a gateway's base URL is the interesting part of "No key
// set · optional") follows it.
// A credential the hub found an error with leads the line the same way:
// "Error" is the most important thing the row can say (#3539).
function instanceMeta(instance: InstanceEntry, state: CredentialState) {
  const styleInfo = styleInfoText(instance);
  const status = state === "error" ? "Error" : activeSourceLabel(instance);
  return (
    <span className={CLASS.meta}>
      {status}
      {styleInfo && (
        <>
          {" "}
          · <span>{styleInfo}</span>
        </>
      )}
    </span>
  );
}

/** The two variants, as a type rather than a comment: an interactive row MUST
 * carry onSelect (or its button renders with no handler), and a read-only row
 * has nothing to select. */
export type InstanceRowProps = {
  instance: InstanceEntry;
  /** The hub's error for this instance's credential (AuthStatusResponse.error):
   * a credential the provider rejected, or one it could not read. */
  authError?: string;
} & (
  | {
      readOnly: true;
      /** Remote scope only: begins a device-code sign-in ON the host that owns
       * this instance (component 07d's "Sign in on host"). Absent leaves the row
       * exactly the read-only row it was. */
      onHostSignIn?: (name: string) => void;
    }
  | {
      readOnly?: false;
      onSelect: () => void;
      onDisabledChange?: (disabled: boolean) => void;
      pending?: boolean;
      writesRefused?: boolean;
    }
);

export function InstanceRow(props: InstanceRowProps) {
  const { instance, authError } = props;
  const state = credentialState(instance, authError);
  const meta = instanceMeta(instance, state);
  const chips =
    instance.isDefault || fromEnvironment(instance) ? (
      <>
        {instance.isDefault && <Chip kind="default">★ default</Chip>}
        {fromEnvironment(instance) && <Chip kind="environment">from environment</Chip>}
      </>
    ) : null;
  const identity = {
    "data-credential-state": state,
    label: instance.name,
    chips: chips ?? undefined,
    meta,
  };
  if (props.readOnly) {
    return (
      <li>
        <ListRow
          {...identity}
          // "Sign in on host" is offered only where the caller supplies the
          // action: the remote scope's Codex rows (ProviderInstanceGroups gates
          // on supportsHostDeviceSignIn), never a local row and never a
          // provider whose sign-in needs a browser the host does not have.
          action={
            props.onHostSignIn !== undefined ? (
              <>
                {/* The visible text is the same for every Codex row, so the
                accessible name must also name the instance this control signs
                in on: with two Codex-capable instances on one host, a
                screen-reader or voice-control user is otherwise offered
                identically named controls and cannot tell which one each acts
                on (issue #2285). The instance is APPENDED to the visible label
                as a visually-hidden suffix rather than set as an aria-label,
                which would REPLACE the name: WCAG 2.5.3 (Label in Name) needs
                the accessible name to contain the words on the button, or a
                voice-control user who says "Sign in on host" has no name to
                hit. The space before the suffix is load-bearing: the name is the
                button's children concatenated, so without it the two halves run
                together (see ModelSwitchTrigger). */}
                <Button variant="quiet" onClick={() => props.onHostSignIn?.(instance.name)}>
                  Sign in on host <VisuallyHidden>to {instance.name}</VisuallyHidden>
                </Button>
              </>
            ) : undefined
          }
        />
      </li>
    );
  }
  return (
    <li className={CLASS.row} data-credential-state={state}>
      <div className={CLASS.main}>
        <Switch
          label={instance.name}
          description={meta}
          checked={!instance.disabled}
          pending={props.pending ?? false}
          disabled={props.writesRefused || Boolean(instance.loadError) || !props.onDisabledChange}
          onChange={(enabled) => props.onDisabledChange?.(!enabled)}
        />
      </div>
      {chips && <span className={CLASS.chips}>{chips}</span>}
      <IconButton
        label={`Edit ${instance.name}`}
        icon={<Chevron direction="right" />}
        variant="quiet"
        size="sm"
        onClick={props.onSelect}
      />
    </li>
  );
}
