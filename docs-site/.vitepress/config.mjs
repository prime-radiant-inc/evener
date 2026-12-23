import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { defineConfig } from "vitepress";
import { slug } from "github-slugger";

const manifest = JSON.parse(
  readFileSync(new URL("../publication.json", import.meta.url), "utf8"),
);
const groups = [...new Set(manifest.pages.map((p) => p.group))];
const hasSitePages = Array.isArray(manifest.sitePages) && manifest.sitePages.length > 0;
const sidebarGroups = groups.map((group) => ({
  text: group,
  items: manifest.pages
    .filter((p) => p.group === group)
    .map((p) => ({
      text: p.title,
      link: "/" + p.path.replace(/\.md$/, ".html"),
    })),
}));

export default defineConfig({
  title: "Evener",
  titleTemplate: ":title · Evener",
  description:
    "A coding agent you can steer, verify, and trust. Browser workspace, native iPhone client, CLI, and multi-host hub.",
  base: "/",
  srcDir: ".generated",
  outDir: ".vitepress/dist",
  srcExclude: ["public/**"],
  head: hasSitePages
    ? [
        ["link", { rel: "icon", type: "image/svg+xml", href: "/favicon.svg" }],
        ["meta", { name: "theme-color", content: "#4F5BF5" }],
        ["meta", { property: "og:type", content: "website" }],
        ["meta", { property: "og:site_name", content: "Evener" }],
        [
          "meta",
          {
            property: "og:title",
            content: "Evener — A coding agent you can steer, verify, and trust",
          },
        ],
        [
          "meta",
          {
            property: "og:description",
            content:
              "Local-first coding agent with a browser workspace, native iPhone client, CLI, multi-host hub, Git worktrees, OS sandboxing, external ACP harnesses, Code Mode, and scheduled jobs.",
          },
        ],
        ["meta", { property: "og:image", content: "https://evener.org/og-card.png" }],
        ["meta", { property: "og:image:width", content: "1200" }],
        ["meta", { property: "og:image:height", content: "630" }],
        ["meta", { name: "twitter:card", content: "summary_large_image" }],
      ]
    : [],
  vite: {
    publicDir: fileURLToPath(new URL("../.generated/public", import.meta.url)),
    resolve: {
      alias: {
        // docs-site imports only the shared mermaid security constants, so
        // resolve the checked-in package without pulling the rest of the client.
        "@evener/appwire-client": fileURLToPath(
          new URL("../../appwire-client/typescript/mermaidSecurity.ts", import.meta.url),
        ),
      },
    },
  },
  transformPageData(page) {
    page.frontmatter.source = manifest.pages.find(
      (p) => p.path === page.relativePath,
    )?.source;
  },
  markdown: { anchor: { slugify: slug } },
  themeConfig: {
    ...(hasSitePages ? { logo: "/evener-mark.svg", siteTitle: "evener" } : {}),
    search: { provider: "local" },
    nav: hasSitePages
      ? [
          { text: "Surfaces", link: "/surfaces.html" },
          { text: "Capabilities", link: "/capabilities.html" },
          { text: "Install", link: "/install.html" },
          { text: "Security", link: "/security.html" },
          {
            text: "Docs",
            link: "/docs/index.html",
            activeMatch: "^/docs/",
          },
          { text: "llms.txt", link: "/llms.txt", target: "_self" },
        ]
      : [
          { text: "Documentation", link: "/" },
          { text: "Markdown", link: "/llms.txt" },
        ],
    sidebar: hasSitePages ? { "/docs/": sidebarGroups } : sidebarGroups,
    socialLinks: [
      { icon: "github", link: "https://github.com/prime-radiant-inc/evener" },
    ],
    editLink: {
      pattern: ({ frontmatter }) =>
        frontmatter.source
          ? `https://github.com/prime-radiant-inc/evener/edit/main/${frontmatter.source}`
          : "",
    },
    footer: {
      message: "Coding agent by Prime Radiant. Documentation tracks main.",
      copyright: "evener.org · Markdown exports and llms.txt included",
    },
  },
});
