// Access-mode chip options and their sandbox mapping (floor §1.8). The four
// rows are fixed and static (never fetched); each maps 1:1 to a launch-config
// `sandbox` value, mirroring the hub launch mapping exactly - including the
// "the advanced schema's explicit sandbox wins" precedence.
import type { LaunchConfigLayer } from "@evener/appwire-client";

export interface AccessModeOption {
  value: string;
  label: string;
}

// Fixed order full → read-only → workspace-write → restricted (floor §1.8).
// Labels are sentence case per the design system.
export const ACCESS_MODE_OPTIONS: readonly AccessModeOption[] = [
  { value: "full", label: "Full access" },
  { value: "read-only", label: "Read-only" },
  { value: "workspace-write", label: "Workspace write" },
  { value: "restricted", label: "Restricted" },
];

// Mirrors the hub launch access mapping. Note "full" maps to the sandbox being
// OFF; every other named mode maps to its own literal; anything else (including
// the empty "no explicit access mode") maps to no sandbox at all.
export function sandboxForAccessMode(mode: string): string {
  switch (mode.trim()) {
    case "full":
      return "off";
    case "read-only":
    case "workspace-write":
    case "restricted":
      return mode.trim();
    default:
      return "";
  }
}

// Inverse of sandboxForAccessMode, for labelling: the access-mode row a
// resolved launch-config `sandbox` value corresponds to. "off" maps back to
// "full" (Full access); an unknown or empty sandbox has no row.
export function accessModeForSandbox(sandbox: string): AccessModeOption | undefined {
  const value = sandbox.trim() === "off" ? "full" : sandbox.trim();
  return ACCESS_MODE_OPTIONS.find((option) => option.value === value);
}

/** A concise consequence for the four sandbox values the access selector owns.
 * Unknown values deliberately have no invented meaning. */
export function accessModeDescription(sandbox: string): string | undefined {
  switch (sandbox.trim()) {
    case "off":
      return "The session can read and change files and run commands without sandbox restrictions.";
    case "read-only":
      return "The session can inspect files and run read-only commands, but cannot change the workspace.";
    case "workspace-write":
      return "The session can read files and change files inside the workspace.";
    case "restricted":
      return "The session runs with the most restrictive filesystem and command access.";
    default:
      return undefined;
  }
}

// The empty option's label for the access-mode control: names the sandbox a
// session started now would inherit, in the control's own friendly wording -
// "Workspace write (default)". Plain "(default)" until a resolve lands with
// one; a sandbox value outside the four fixed rows is named raw rather than
// dropped (same rule the effort ladder's preserved values follow).
export function accessModeDefaultLabel(resolvedSandbox: string): string {
  const sandbox = resolvedSandbox.trim();
  if (sandbox === "") return "(default)";
  const option = accessModeForSandbox(sandbox);
  return `${option?.label ?? sandbox} (default)`;
}

// Merges the access-mode sandbox into launch overrides ONLY when the
// advanced-options schema hasn't already set `sandbox` explicitly (floor §1.8)
// - the schema value wins. Never mutates the caller's object.
export function mergeAccessModeSandbox(
  overrides: LaunchConfigLayer | undefined,
  accessMode: string,
): LaunchConfigLayer | undefined {
  const sandbox = sandboxForAccessMode(accessMode);
  if (sandbox === "") return overrides;
  if (!overrides) return { sandbox };
  if (overrides.sandbox && overrides.sandbox.trim() !== "") return overrides;
  return { ...overrides, sandbox };
}

// A confinement a draft remembers that an installed (ACP) harness cannot
// honor: a real sandbox choice, not the no-sandbox "off" and not a blank
// value. The same rule the phone's heldConfinement applies.
export function heldConfinement(sandbox: string | undefined): boolean {
  if (typeof sandbox !== "string") return false;
  const value = sandbox.trim().toLowerCase();
  return value !== "" && value !== "off";
}
