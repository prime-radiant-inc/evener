import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { defineConfig } from "vitepress";
import { slug } from "github-slugger";

const manifest = JSON.parse(
  readFileSync(new URL("../publication.json", import.meta.url), "utf8"),
);
const groups = [...new Set(manifest.pages.map((p) => p.group))];
const hasSitePages = Array.isArray(manifest.sitePages) && manifest.sitePages.length > 0;
const collapsedGroups = manifest.collapsedGroups || [];
const origin = "https://evener.org";
// primeradiant.com/evener redirects here with its subpath, so `go get` resolves
// every package under that import path from this tag.
const goImport = [
  "meta",
  {
    name: "go-import",
    content: "primeradiant.com/evener git https://github.com/prime-radiant-inc/evener",
  },
];
const sidebarGroups = groups.map((group) => ({
  text: group,
  ...(collapsedGroups.includes(group) ? { collapsed: true } : {}),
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
    "A free, open-source coding agent with helper agents, background jobs, schedules, memory and a browser workspace built in, for all your machines.",
  base: "/",
  srcDir: ".generated",
  outDir: ".vitepress/dist",
  srcExclude: ["public/**"],
  head: [
    goImport,
    ...(hasSitePages
      ? [
          ["link", { rel: "icon", type: "image/svg+xml", href: "/favicon.svg" }],
          ["meta", { name: "theme-color", content: "#375FAD" }],
          ["meta", { property: "og:type", content: "website" }],
          ["meta", { property: "og:site_name", content: "Evener" }],
          ["meta", { property: "og:image", content: "https://evener.org/og-card.png" }],
          ["meta", { property: "og:image:alt", content: "Evener session list and a conversation awaiting a decision" }],
          ["meta", { property: "og:image:width", content: "1200" }],
          ["meta", { property: "og:image:height", content: "630" }],
          ["meta", { name: "twitter:card", content: "summary_large_image" }],
        ]
      : []),
  ],
  ...(hasSitePages ? { sitemap: { hostname: origin } } : {}),
  transformHead({ pageData, title, description }) {
    if (!hasSitePages || pageData.isNotFound) return [];
    const url = new URL(
      pageData.relativePath.replace(/(^|\/)index\.md$/, "$1").replace(/\.md$/, ".html"),
      `${origin}/`,
    ).href;
    return [
      ["link", { rel: "canonical", href: url }],
      ["meta", { property: "og:url", content: url }],
      ["meta", { property: "og:title", content: title }],
      ["meta", { property: "og:description", content: description }],
    ];
  },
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
    outline: { level: [2, 3], label: "On this page" },
    nav: hasSitePages
      ? [
          { text: "Docs", link: "/docs/index.html", activeMatch: "^/docs/" },
          { text: "Features", link: "/capabilities.html" },
          { text: "Clients", link: "/surfaces.html" },
          { text: "Security", link: "/security.html" },
          { text: "Install", link: "/install.html" },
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
    notFound: {
      title: "That page isn't here",
      quote: "It may have moved. Try the search above, or start from the docs.",
      linkText: "Open the docs",
      linkLabel: "Open the documentation",
      ...(hasSitePages ? { link: "/docs/index.html" } : {}),
    },
  },
});
