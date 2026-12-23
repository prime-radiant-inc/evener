import { MERMAID_FORBID_TAGS, MERMAID_SANITIZE_CONFIG } from "@evener/appwire-client";
import DOMPurify from "dompurify";
import DefaultTheme from "vitepress/theme-without-fonts";
import { useData, useRoute } from "vitepress";
import { defineComponent, h, nextTick, onMounted, watch } from "vue";
import EvenerHome from "./components/EvenerHome.vue";
import EvenerSurfaces from "./components/EvenerSurfaces.vue";
import EvenerCapabilities from "./components/EvenerCapabilities.vue";
import EvenerInstall from "./components/EvenerInstall.vue";
import EvenerSecurity from "./components/EvenerSecurity.vue";
import EvenerTry from "./components/EvenerTry.vue";
import SiteFooter from "./components/SiteFooter.vue";
import "./style.css";

let renderer;
let diagramID = 0;
async function renderDiagrams() {
  await nextTick();
  const blocks = [...document.querySelectorAll(".vp-doc .language-mermaid")];
  if (!blocks.length) return;
  renderer ||= import("mermaid").then(({ default: mermaid }) => {
    // Without this a failed render leaks mermaid's own error diagram into the
    // page body instead of throwing cleanly.
    mermaid.initialize({
      startOnLoad: false,
      securityLevel: "strict",
      suppressErrorRendering: true,
      dompurifyConfig: { FORBID_TAGS: [...MERMAID_FORBID_TAGS] },
    });
    return mermaid;
  });
  const mermaid = await renderer;
  for (const block of blocks) {
    if (!block.isConnected) continue;
    const source = block.querySelector("code").textContent;
    try {
      const { svg } = await mermaid.render(
        `evener-diagram-${diagramID++}`,
        source,
      );
      if (!block.isConnected) continue;
      const diagram = document.createElement("div");
      diagram.className = "mermaid-diagram";
      diagram.innerHTML = DOMPurify.sanitize(svg, MERMAID_SANITIZE_CONFIG);
      block.replaceWith(diagram);
    } catch (error) {
      // A fence mermaid cannot parse stays as its raw code block - the visible
      // signal for its author - and the rest of the page still renders.
      console.warn("mermaid fence failed to render", error);
    }
  }
}

export default {
  extends: DefaultTheme,
  enhanceApp({ app }) {
    app.component("EvenerHome", EvenerHome);
    app.component("EvenerSurfaces", EvenerSurfaces);
    app.component("EvenerCapabilities", EvenerCapabilities);
    app.component("EvenerInstall", EvenerInstall);
    app.component("EvenerSecurity", EvenerSecurity);
    app.component("EvenerTry", EvenerTry);
  },
  Layout: defineComponent({
    setup() {
      const route = useRoute();
      onMounted(renderDiagrams);
      watch(() => route.path, renderDiagrams, { flush: "post" });
      const { frontmatter, page } = useData();
      return () =>
        h(DefaultTheme.Layout, null, {
          "doc-footer-before": () =>
            h("p", { class: "doc-source-note" }, [
              "These docs follow the main branch, so a released version can be a little behind them. ",
              h("a", { href: `/markdown/${page.value.relativePath}`, target: "_self" }, "View this page as Markdown"),
            ]),
          "layout-bottom": () => (frontmatter.value.layout === "page" ? h(SiteFooter) : null),
        });
    },
  }),
};
