# Inspect and download a written file

A write in the transcript is a historical event. Expanding it shows the literal source submitted to that successful call, including whitespace, even if the file has since changed. The byte receipt remains useful when no source was recorded. Mark empty files and bounded previews honestly; a failed write must not claim to have saved its input.

**Open beside** is the existing document action. It opens the current file in the session's document pane. Bind the reference to the session's working directory, advertised scratch directory, or retained artifacts directory. Use the same binding for showing the control and opening the pane; never reinterpret a scratch path as a workspace-relative file.

In the pane, keep the file actions together above the content at desktop and phone widths. Markdown starts rendered. **Rendered | Raw** switches between the existing safe Markdown renderer and the literal text of the same read, without another fetch. Text and code are already raw. Binary/image panes offer Download without pretending that binary has a text source. Keep image zoom, reload/retry, and the iPhone share action working.

**Download** saves the original file under its filename. Local and remote files may exceed the 512 KiB preview cap. The browser downloads through the existing session-scoped attachment URL. A download from a remote session streams bounded chunks from the owning host, on demand; viewing a file never transfers it in full just to make the button available. Preserve filename, full length, and download failure semantics. Do not save the rendered DOM, re-encode decoded text, return a clipped preview, or fall back to reading the controller's filesystem.

## Approaches

The transcript uses the recorded write, and the document pane reads the live file. Reading the live file for both would rewrite history; using the recorded text for both would make later edits invisible and would not help any other document. For transfer, using only complete previews would leave larger remote files stranded. Jesse chose full remote downloads, with a bounded preview and a separate explicit whole-file action.

## Acceptance

A scratch write like `commit-sdk-ui.txt` has a readable, literal body and opens beside the originating transcript. A Markdown file switches both ways without changing its download. A real download through the controller from an owning host matches a file larger than two preview windows byte for byte. Incomplete transfers must not look successful; an unserved path never acquires new access.
