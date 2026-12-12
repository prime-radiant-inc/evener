// Draws one diagram into #out. The app calls renderDiagram with the diagram's
// source and the theme, and takes a picture of the page. Nothing here loads
// anything: the page's content security policy allows no requests.

// The tags the web client forbids too (appwire-client/typescript/mermaidSecurity.ts):
// the ones that fetch a resource or navigate.
const FORBIDDEN_TAGS = [
  "a", "img", "image", "video", "audio", "iframe", "object", "embed", "source", "track", "form", "input",
];

let drawn = 0;

window.renderDiagram = async function renderDiagram(source, theme) {
  const { background, ...themeVariables } = theme;
  mermaid.initialize({
    startOnLoad: false,
    securityLevel: "strict",
    suppressErrorRendering: true,
    // Only the base theme takes themeVariables.
    theme: "base",
    themeVariables,
    dompurifyConfig: { FORBID_TAGS: FORBIDDEN_TAGS },
  });
  document.body.style.background = background;
  const out = document.getElementById("out");
  out.replaceChildren();
  try {
    drawn += 1;
    const { svg } = await mermaid.render("diagram-" + drawn, source);
    out.innerHTML = svg;
  } catch (error) {
    // Mermaid rejecting the diagram is an answer, not a fault of the page.
    return { rejected: true };
  } finally {
    // A render that throws leaves its scratch element in the body.
    for (const node of [...document.body.children]) {
      if (node !== out) node.remove();
    }
  }
  const rect = out.firstElementChild.getBoundingClientRect();
  return { width: rect.width, height: rect.height };
};
