---
name: building-js-workbenches
description: Use when designing or building a programmatic JavaScript API, domain DSL, or eval-only agent workbench for an application, tool catalog, or generative domain instead of exposing dozens of flat JSON tools.
---
# Building Composable JS APIs and `eval()` Agent Workbenches

When giving an LLM agent programmatic control over a rich domain (diagrams, audio/video, CAD, data pipelines, browser/UI automation, infrastructure, or a 15+ endpoint service), design a **composable fluent JS API + single `eval()` workbench** instead of dozens of brittle JSON-schema tools or a custom parser.

## Two-step workflow

### Step 1: Validate the grammar with progressive examples ONLY (before writing implementation)
Design and present the JS API first using runnable examples ordered from **simple to complex**, so the human can verify the domain grammar before implementation starts:
1. **Fluent builder core grammar:** composable components chained with `.method(...)` calls.
2. **Build-time and runtime lambdas:** let callers customize components with arrow functions (evaluated at build time for layout/generation or at runtime for reactive/environment steps).
3. **IR / DAG or direct mutations:** emit an inspectable, serializable **IR / DAG** (nodes, edges, attributes) when the artifact needs layout, diffing, dry-run, or multi-target export; use **direct mutations** when an agent interacts directly with a live environment.
4. **First-class parameters:** let the JS declare typed knobs/parameters (`param("cutoff", { default: 1200, min: 100, max: 8000 })` / sliders) that tools or UIs can sweep without rewriting structure.
5. **Extensible "fragments":** allow extending individual components' methods or attributes via `.use(fragment)` / `defineFragment(target, methods)` without modifying core classes.
6. **Proxy-based diagnostics:** wrap builders and registries in JS `Proxy` objects so misspelled methods, unknown attributes, or invalid option shapes throw actionable errors listing valid methods/keys and exact signatures.

### Step 2: Build the single-`eval()` agent workbench
Expose the validated JS API inside a workbench that gives the agent **only one tool: `eval(code)`**, returning compact structured output, rendered previews/IR digests, and `Proxy` diagnostics on misuse.

## Compact example shape (simple -> complex)

```js
// 1. Minimal fluent grammar + parameters + IR export (audio synth patch domain)
const patch = synth("Warm Pad")
  .param("cutoff", { default: 1200, min: 100, max: 8000 })
  .osc("vco1", "sawtooth", { detune: -6 })
  .filter("vcf", "lowpass", (p) => ({ freq: p.cutoff }))
  .connect("vco1", "vcf");
const ir = patch.toIR(); // plain-data DAG separate from WebAudio renderer

// 2. Build/runtime lambdas + fragments + Proxy-guarded composition
const stereoChorus = (node) => node.extend({
  withChorus(depth) { return this.attr("fx", { type: "chorus", depth }); },
});
const full = synth("Evolving Lead")
  .use(stereoChorus)
  .bus("fx", (b) => b
    .osc("vco2", "square").withChorus(0.4)
    .env("adsr", (note) => ({ attack: note.velocity > 0.8 ? 0.01 : 0.08 }))
    .connect("vco2", "adsr"));
```
