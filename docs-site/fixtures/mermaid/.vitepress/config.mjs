import { fileURLToPath } from "node:url";
export default {
  base: "/evener/",
  outDir: fileURLToPath(
    new URL("../../../.vitepress/mermaid-test-dist", import.meta.url),
  ),
  vite: {
    resolve: {
      alias: {
        // docs-site imports only the shared mermaid security constants, so
        // resolve the checked-in package without pulling the rest of the client.
        "@evener/appwire-client": fileURLToPath(
          new URL("../../../../appwire-client/typescript/mermaidSecurity.ts", import.meta.url),
        ),
      },
    },
  },
};
