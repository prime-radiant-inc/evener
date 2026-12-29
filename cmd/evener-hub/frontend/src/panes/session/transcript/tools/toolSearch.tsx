import { MCPToolArguments } from "../MCPToolArguments";
import { RawToolOutput } from "../RawToolOutput";
import { registerToolRenderer } from "../toolRenderers";
import styles from "./toolsearch.module.css";

function returnedNames(output?: string): string[] | undefined {
  if (!output) return;
  try {
    const tools: unknown = JSON.parse(output);
    if (
      Array.isArray(tools) &&
      tools.length &&
      tools.every((t) => typeof t?.name === "string" && t.name.trim() && typeof t.description === "string")
    ) {
      return tools.map((t) => t.name);
    }
  } catch {
    // A partial response still has useful raw output.
  }
}

registerToolRenderer({
  match: "tool_search",
  icon: "search",
  body(props) {
    const names = returnedNames(props.item.output);
    const original = (
      <>
        <MCPToolArguments {...props} />
        <RawToolOutput {...props} />
      </>
    );
    if (!names) return original;
    return (
      <>
        <ul className={styles.names}>
          {names.map((name, i) => (
            <li key={`${i}-${name}`}>{name}</li>
          ))}
        </ul>
        <details className={styles.details}>
          <summary>Arguments and definitions</summary>
          {original}
        </details>
      </>
    );
  },
});
