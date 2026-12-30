import type { CommandDescriptor } from "./types.gen";

// Build the exact key for a command chip or a qualified palette match.
// A bare name can resolve to a project or user command, a unique plugin
// suffix, or an ambiguity error. The palette hands off the raw query.
export function slashCommandInvocation(command: Pick<CommandDescriptor, "name" | "source" | "pluginName">): string {
  return command.source === "plugin" && command.pluginName
    ? `/${command.pluginName}:${command.name}`
    : `/${command.name}`;
}

// The command catalog is global, but plugin commands are only valid in a
// session that loaded their plugin. Keep this filter at the palette boundary:
// the store remains the complete catalog for other consumers, and the
// no-session state deliberately keeps its global view.
export function visibleCatalogCommands(
  commands: CommandDescriptor[],
  activePluginNames: ReadonlySet<string> | null | undefined,
): CommandDescriptor[] {
  if (activePluginNames === undefined) return commands;
  return commands.filter(
    (command) =>
      command.source !== "plugin" ||
      (activePluginNames !== null && command.pluginName !== undefined && activePluginNames.has(command.pluginName)),
  );
}
