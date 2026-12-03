// filesFromClipboard pulls every File off a paste event's clipboardData
// (parity-m5-composer.md §G): pasted screenshots and copied documents alike
// are staged. A text item alongside them is deliberately left untouched for
// the browser's own default paste insertion (the composer's paste handler
// must never call preventDefault, so accompanying prose still lands in the
// textarea next to its attachments).
export function filesFromClipboard(clipboardData: DataTransfer | null): File[] {
  const files: File[] = [];
  if (!clipboardData) return files;
  for (const item of clipboardData.items) {
    if (item.kind !== "file") continue;
    const file = item.getAsFile();
    if (file) files.push(file);
  }
  return files;
}

// A paste carrying files is an attachment paste: its text flavors describe
// those files, not content to insert beside them. Both lists are consulted
// because hosts disagree about which one carries a pasted file.
export function hasClipboardFiles(clipboardData: DataTransfer | null): boolean {
  if ((clipboardData?.files?.length ?? 0) > 0) return true;
  for (const item of clipboardData?.items ?? []) {
    if (item.kind === "file") return true;
  }
  return false;
}
