// filesFromClipboard pulls every File off a paste event's clipboardData
// (parity-m5-composer.md §G): pasted screenshots and copied documents alike
// are staged. A text item alongside them is deliberately left untouched for
// the browser's own default paste insertion (the composer's paste handler
// must never call preventDefault, so accompanying prose still lands in the
// textarea next to its attachments).
export function filesFromClipboard(clipboardData: DataTransfer | null): File[] {
  const files: File[] = [];
  if (!clipboardData) return files;
  for (const item of clipboardData.items ?? []) {
    if (item.kind !== "file") continue;
    const file = item.getAsFile();
    if (file) files.push(file);
  }
  // `files` and `items` are two views of one pasteboard, so the fallback only
  // runs when the item view yielded nothing; reading both would duplicate a
  // file the host lists twice.
  return files.length > 0 ? files : Array.from(clipboardData.files ?? []);
}

// A paste carrying files is an attachment paste: its text flavors describe
// those files, not content to insert beside them. The extractor is the one
// classifier, so the editor's text fallback and the capture handlers' staging
// always agree on which pastes carry a file.
export function hasClipboardFiles(clipboardData: DataTransfer | null): boolean {
  return filesFromClipboard(clipboardData).length > 0;
}
