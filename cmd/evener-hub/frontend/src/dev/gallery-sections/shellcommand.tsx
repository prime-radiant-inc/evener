import { excerptShellCommand, ShellCommandBlock } from "../../widgets/shellcommand";
import { GallerySection } from "../GallerySection";

const CHAINED_COMMAND =
  "cd /srv/evener && npm test -- --run src/widgets/shellcommand/shellCommand.test.ts && git status --short";

const AUTHORED_MULTILINE_COMMAND = `printf '%s\\n' "$HOME" \\
  | tee /tmp/evener-paths # preserve the authored continuation`;

const LONG_COMMAND = [
  "go build ./...",
  "go vet ./...",
  "gofmt -l .",
  "npm run typecheck",
  "biome check src",
  "go test ./agent/ -count=1",
  "go test ./server/ -count=1",
  "go test ./appwire/ -count=1",
  "make docs-check",
  "make secret-scan",
].join("\n");

export default function ShellCommandGallerySection() {
  return (
    <GallerySection
      title="ShellCommandBlock"
      flips={[
        <>
          <p>Chained commands wrap at shell control operators while preserving the command copied from the block.</p>
          <ShellCommandBlock command={CHAINED_COMMAND} />
        </>,
        <>
          <p>
            Authored newlines, continuations, quoting, and comments remain source text rather than display
            normalization.
          </p>
          <ShellCommandBlock command={AUTHORED_MULTILINE_COMMAND} />
        </>,
        <>
          <p>
            Chromeless renders the same pretty-printed lines without the copy control, for non-interactive hosts like a
            hover-card bubble; the caller bounds a long command through excerptShellCommand.
          </p>
          <ShellCommandBlock command={excerptShellCommand(LONG_COMMAND, 8)} chromeless />
        </>,
      ]}
    />
  );
}
