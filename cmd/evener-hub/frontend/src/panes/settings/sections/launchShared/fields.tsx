// fields.tsx renders the non-collection LaunchOption kinds (Appendix B):
// text/multilineText/integer/select/radio/boolean/modelPicker/path, plus the
// 2 prompt-composite radios (systemPromptMode/systemPromptAppendMode) that
// fold 4 leaf wire fields into one control each. Collection kinds (pathList/
// modelList/envMap/mcpServerList) live in collectionFields.tsx instead.
//
// modelPicker renders the rich searchable ModelCatalog widget (restoring the
// legacy settings-pickers.js Appendix A popup): the model/list catalog with
// display names, capability badges, cost, and a Recent section. Its
// value/onChange contract matches the plain free-text input wave 7 shipped
// with, so the schema/collect path is untouched.
//
// A browsable path kind (pathKind dir/file/outputFile) renders the PathField
// picker, which lists a directory's real contents over evener/paths/complete.
// A "command" pathKind is not a browsable path (it names an executable
// resolved off PATH, not a filesystem location the user points at), so it
// stays a plain input.
//
// One documented scope simplification from the legacy engine is not ported:
// the legacy engine's Constraint
// Validation API integration (validatePathInput/validateMCPCommandInput's
// setCustomValidity() + reportValidity() calls), which additionally pops
// the browser's own native validation-bubble UI alongside the custom
// inline error. This port's scalar path-kind fields (via
// LaunchConfigForm's own submit-time validate step) and collectionFields.
// tsx's add-time validation both surface ONLY the custom inline error -
// no native browser validation bubble.

import {
  emptyChoiceLabel,
  type LaunchConfigLayer,
  type LaunchConfigLayerName,
  type LaunchOption,
  PROMPT_COMPOSITE_SPECS,
  resolvedDefaultLabel,
  resolvedEmptyChoice,
  resolvedValue,
} from "@evener/appwire-client";
import {
  browsablePathKind,
  controllerLaunchFormPaths,
  type LaunchFormPaths,
  launchFormPaths,
  PathFieldWithPaths,
} from "../../../../launchconfig/paths";
import {
  FormRow,
  Input,
  type PathFieldKind,
  RadioGroup,
  type RadioGroupOption,
  Select,
  type SelectOption,
  Textarea,
} from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import styles from "./fields.module.css";
import { SettingsModelCatalog } from "./SettingsModelCatalog";

// The path machinery (browsablePathKind, LaunchFormPaths and its bindings,
// PathFieldWithPaths) lives in the cross-pane launchconfig home; re-exported
// so this section's consumers keep their import paths.
export { browsablePathKind, controllerLaunchFormPaths, type LaunchFormPaths, launchFormPaths, PathFieldWithPaths };

const CLASS = {
  defaultHint: requireClass(styles.defaultHint, "fields.module.css", "defaultHint"),
  radioBlock: requireClass(styles.radioBlock, "fields.module.css", "radioBlock"),
  compositeControls: requireClass(styles.compositeControls, "fields.module.css", "compositeControls"),
};

function markerLabel(label: string): string {
  if (label === "(default)" || label === "default (default)") return "Default";
  if (label === "(inherit)") return "Inherited";
  return label;
}

function nonEmptyChoices(option: LaunchOption): RadioGroupOption[] {
  return (option.choices ?? [])
    .filter((c) => (c.value ?? "") !== "")
    .map((c) => ({ value: c.value, label: c.label || c.value, disabled: c.disabled }));
}

function DefaultHint({ text }: { text?: string }) {
  if (!text) return null;
  return <span className={CLASS.defaultHint}>{text}</span>;
}

/** Both launch-config panes narrow on this; project adds its read-only globalDefaults. */
export type LoadState =
  | { phase: "loading" }
  | { phase: "error"; message: string }
  | { phase: "ready"; options: LaunchOption[]; current: LaunchConfigLayer; globalDefaults?: LaunchConfigLayer };

/** A path field: PathField in a FormRow, so the row's label, help, error, and
 * default hint all behave exactly as the plain-Input rows around it do. The
 * trigger is a `<button id>`, which a `<label htmlFor>` labels like any other
 * form control - unlike ModelCatalog, whose own inner combobox carries its
 * name and which therefore needs the label-as-span treatment. */
function PathFieldRow({
  fieldId,
  label,
  kind,
  value,
  onChange,
  help,
  error,
  placeholder,
  globalDefaultHint,
  paths,
}: {
  fieldId: string;
  label: string;
  kind: PathFieldKind;
  value: string;
  onChange: (value: string) => void;
  help?: string;
  error?: string;
  placeholder: string;
  globalDefaultHint?: string;
  paths: LaunchFormPaths;
}) {
  return (
    <FormRow label={label} htmlFor={fieldId} help={help} error={error}>
      <PathFieldWithPaths
        ariaLabel={label}
        id={fieldId}
        value={value}
        onChange={onChange}
        kind={kind}
        paths={paths}
        placeholder={placeholder}
      />
      <DefaultHint text={globalDefaultHint} />
    </FormRow>
  );
}

export interface ScalarFieldProps {
  option: LaunchOption;
  layer: LaunchConfigLayerName;
  value: string;
  onChange: (value: string) => void;
  /** Precomputed "default: {value}" text (project layer only, truncated by
   * the caller) - undefined everywhere else. */
  globalDefaultHint?: string;
  /** Submit-time evener/path/validate failure message for a `path`-kind
   * field (LaunchConfigForm's own validate step) - shown in place of
   * `option.description`, matching FormRow's own error-takes-over-help
   * contract. Never set for any other kind. */
  error?: string;
  /** The effective layer of the caller's launch/resolve for this cwd
   * (undefined until it lands or after it fails): a field whose unset marker
   * is the generic "(default)"/"(use global default)" prepends its entry
   * here - "true (default)", "high (use global default)" - so the marker
   * names what a session started now would inherit. */
  resolvedDefaults?: LaunchConfigLayer;
  /** The path picker's helpers for the host whose layer is being edited
   * (component 07b). Omitted = controllerLaunchFormPaths (today's behavior). */
  paths?: LaunchFormPaths;
  /** The host whose own model catalog the modelPicker offers (component 07b).
   * Omitted = the local hub, so a direct render is today's local picker. */
  host?: string;
}

/** Renders one non-collection LaunchOption per its `kind`. Deliberately NOT
 * unified with the spawn pane's Control switch: this side's empty-value
 * options with resolved markers, its true/false boolean labels, and its
 * radios' resolved empty choices are surface conventions the spawn side
 * differs on - the machinery both surfaces genuinely share (the path-kind
 * map, the picker's helper pair, the string-list add ceremony) lives in the
 * launchconfig home and renders through this component's imports. */
export function ScalarField({
  option,
  layer,
  value,
  onChange,
  globalDefaultHint,
  error,
  resolvedDefaults,
  paths,
  host,
}: ScalarFieldProps) {
  const fieldId = `launch-field-${option.field}`;
  const formPaths = paths ?? controllerLaunchFormPaths;
  // The resolved-default label for this field's empty marker, or undefined
  // when there is nothing to name (resolvedDefaultLabel owns the rules; the
  // custom-wording markers stay exactly as they were).
  const defaultLabel = resolvedDefaultLabel(option, layer, resolvedDefaults);
  const resolvedLabel = defaultLabel && markerLabel(defaultLabel);

  if (option.kind === "radio") {
    const empty = resolvedEmptyChoice(option, layer);
    const options: RadioGroupOption[] = [
      { value: "", label: resolvedLabel ?? markerLabel(empty.label) },
      ...nonEmptyChoices(option),
    ];
    return (
      <div className={CLASS.radioBlock}>
        <RadioGroup
          label={option.label}
          value={value}
          onChange={onChange}
          options={options}
          description={option.description || undefined}
        />
        <DefaultHint text={globalDefaultHint} />
      </div>
    );
  }

  if (option.kind === "select" || option.kind === "boolean") {
    const empty = resolvedEmptyChoice(option, layer);
    const effective = option.kind === "boolean" ? resolvedValue(option, resolvedDefaults) : undefined;
    const options: SelectOption[] =
      option.kind === "boolean"
        ? [
            {
              value: "",
              label:
                resolvedLabel && typeof effective === "boolean"
                  ? `${effective ? "On" : "Off"} ${emptyChoiceLabel(layer)}`
                  : (resolvedLabel ?? markerLabel(empty.label)),
            },
            { value: "true", label: "On" },
            { value: "false", label: "Off" },
          ]
        : [{ value: "", label: resolvedLabel ?? markerLabel(empty.label) }, ...nonEmptyChoices(option)];
    return (
      <FormRow label={option.label} htmlFor={fieldId} help={option.description}>
        <Select id={fieldId} value={value} onChange={(e) => onChange(e.target.value)} options={options} />
        <DefaultHint text={globalDefaultHint} />
      </FormRow>
    );
  }

  if (option.kind === "multilineText") {
    return (
      <FormRow label={option.label} htmlFor={fieldId} help={option.description}>
        <Textarea id={fieldId} value={value} onChange={(e) => onChange(e.target.value)} autoGrow />
      </FormRow>
    );
  }

  if (option.kind === "modelPicker") {
    // A composite widget, not a single labelable control, so the row is a
    // FormRow group rather than a <label htmlFor> - the ModelCatalog's inner
    // combobox carries its own accessible name. loadCatalog is the host-scoped model/list call:
    // the local hub's plain call (launch defaults aren't harness/cwd-scoped
    // the way a live spawn is), or the selected remote host's through
    // evener/host/request.
    return (
      <FormRow label={option.label} help={option.description || undefined}>
        <SettingsModelCatalog host={host} value={value} onChange={onChange} emptyLabel={resolvedLabel ?? "Default"} />
        <DefaultHint text={globalDefaultHint} />
      </FormRow>
    );
  }

  if (option.kind === "path") {
    const pathKind = browsablePathKind(option.pathKind);
    if (pathKind) {
      return (
        <PathFieldRow
          fieldId={fieldId}
          label={option.label}
          kind={pathKind}
          value={value}
          onChange={onChange}
          help={option.description}
          error={error}
          placeholder={markerLabel(emptyChoiceLabel(layer))}
          globalDefaultHint={globalDefaultHint}
          paths={formPaths}
        />
      );
    }
  }

  // text, integer, and a non-browsable path (a command, or an unkinded one) -
  // all a plain (possibly numeric) input. The placeholder names the resolved
  // default once it lands (same rule as the select/radio empty options);
  // plain layer marker otherwise.
  return (
    <FormRow label={option.label} htmlFor={fieldId} help={option.description} error={error}>
      <Input
        id={fieldId}
        type={option.kind === "integer" ? "number" : "text"}
        value={value}
        onChange={(e) => onChange(e.target.value)}
        placeholder={resolvedLabel ?? markerLabel(emptyChoiceLabel(layer))}
      />
      <DefaultHint text={globalDefaultHint} />
    </FormRow>
  );
}

export interface PromptCompositeFieldProps {
  /** The systemPromptMode or systemPromptAppendMode option itself. */
  option: LaunchOption;
  layer: LaunchConfigLayerName;
  modeValue: string;
  fileValue: string;
  textValue: string;
  onModeChange: (value: string) => void;
  onFileChange: (value: string) => void;
  onTextChange: (value: string) => void;
  fileGlobalDefaultHint?: string;
  textGlobalDefaultHint?: string;
  /** Submit-time evener/path/validate failure for the file sub-field, same
   * contract as ScalarField's own `error` prop. */
  fileError?: string;
  /** The path picker's helpers for the host whose layer is being edited
   * (component 07b). Omitted = controllerLaunchFormPaths (today's behavior). */
  paths?: LaunchFormPaths;
}

/**
 * Renders systemPromptMode/systemPromptAppendMode as a mode radio group plus
 * its 2 leaf sub-fields (file path input, inline textarea), always both
 * visible and always both editable regardless of which mode is selected -
 * matching the legacy's own "type into the inactive one, it's silently never
 * validated/collected" behavior (inactivePromptDependent + collectConfig
 * are what actually gate save-time inclusion, not this
 * component). Deliberately simpler than the legacy's nested-control-inside-
 * the-radio-option layout: the 2 sub-fields render as their own rows below
 * the radio group instead of nested inside it - same information, same
 * always-editable behavior, less bespoke composite-widget code to
 * hand-roll outside the tested RadioGroup/FormRow primitives.
 */
export function PromptCompositeField({
  option,
  layer,
  modeValue,
  fileValue,
  textValue,
  onModeChange,
  onFileChange,
  onTextChange,
  fileGlobalDefaultHint,
  textGlobalDefaultHint,
  fileError,
  paths,
}: PromptCompositeFieldProps) {
  const spec = PROMPT_COMPOSITE_SPECS[option.wireField];
  const formPaths = paths ?? controllerLaunchFormPaths;
  if (!spec) throw new Error(`PromptCompositeField: "${option.wireField}" is not a known prompt-composite wire field`);
  const empty = resolvedEmptyChoice(option, layer);
  const modeOptions: RadioGroupOption[] = [{ ...empty, label: markerLabel(empty.label) }, ...nonEmptyChoices(option)];
  const fileFieldId = `launch-field-${option.field}-file`;
  const textFieldId = `launch-field-${option.field}-text`;

  return (
    <div className={CLASS.radioBlock}>
      <RadioGroup
        label={option.label}
        value={modeValue}
        onChange={onModeChange}
        options={modeOptions}
        description={option.description || undefined}
      />
      <div className={CLASS.compositeControls}>
        {/* The same picker the scalar path kind renders: this sub-field's wire
            field IS systemPromptFile/systemPromptAppendFile, a file-kind path
            in the schema, so it must not be a text box in one place and a
            picker in another. */}
        <PathFieldRow
          fieldId={fileFieldId}
          label={spec.fileLabel}
          kind="file"
          value={fileValue}
          onChange={onFileChange}
          error={fileError}
          placeholder={markerLabel(emptyChoiceLabel(layer))}
          globalDefaultHint={fileGlobalDefaultHint}
          paths={formPaths}
        />
        <FormRow label={spec.textLabel} htmlFor={textFieldId}>
          <Textarea id={textFieldId} value={textValue} onChange={(e) => onTextChange(e.target.value)} autoGrow />
          <DefaultHint text={textGlobalDefaultHint} />
        </FormRow>
      </div>
    </div>
  );
}
