import { JSONCodeBlock } from "./JSONCodeBlock";
import styles from "./mcptoolarguments.module.css";
import type { ToolRenderProps } from "./toolRenderers";

export function MCPToolArguments({ item }: ToolRenderProps) {
  const original = item.argumentsJSON;
  if (original === undefined || original.trim() === "") return null;

  return (
    <section className={styles.arguments} aria-label="Tool call arguments">
      <JSONCodeBlock text={original} copyLabel="Copy arguments" fold={false} />
    </section>
  );
}
