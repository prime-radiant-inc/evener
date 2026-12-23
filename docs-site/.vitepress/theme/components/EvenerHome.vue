<script setup>
import { computed, ref } from "vue";
import InstallWidget from "./InstallWidget.vue";

const showcaseItems = [
  {
    id: "launch",
    tab: "Start a task",
    title: "New session — Directory, Access, Model, Effort",
    caption:
      "Choose the working directory on a local or remote host, pick a model and reasoning effort, attach files or @ mentions, and review the effective sandbox mode before clicking Start.",
    img: "/assets/docs/assets/tutorials/receipt/web/entry.png",
    alt: "Evener New session screen showing task prompt, model selector, Directory, Access, Plugins, and Advanced controls.",
    docHref: "/docs/getting-started.html",
    docLabel: "Read Get started",
  },
  {
    id: "evidence",
    tab: "Follow tool evidence",
    title: "Live tool rows — reads, commands, edits, and intents",
    caption:
      "Every file read, shell command, and edit renders as an inspectable row with the agent's stated intent and real exit status. Expand any step or open a referenced file in a document pane beside the conversation.",
    img: "/assets/docs/assets/tutorials/receipt/web/action.png",
    alt: "Evener session transcript showing live Working state, read and shell tool rows, and an edit to receipt.py.",
    docHref: "/docs/daily-work.html",
    docLabel: "Read Daily work",
  },
  {
    id: "control",
    tab: "Steer, queue & stop",
    title: "Active turn controls — Steer at a boundary, Queue next, or Stop",
    caption:
      "Correct an active turn at a tool boundary with Steer, queue follow-up turns inline at the bottom of the transcript, or interrupt active work with Stop without losing completed files or history.",
    img: "/assets/docs/assets/tutorials/daily/web/action.png",
    alt: "Evener conversation showing an active turn being steered and a follow-up prompt queued with Steer and Stop controls.",
    docHref: "/docs/daily-work.html#send-steer-or-stop",
    docLabel: "Learn turn controls",
  },
  {
    id: "extend",
    tab: "Skills, hooks & MCP",
    title: "Extensions — Skills, lifecycle hooks, plugins, and MCP tools",
    caption:
      "Run project skills, slash commands, shell hooks, and MCP servers with automatic OAuth sign-in — all recorded transparently in the same verifiable transcript.",
    img: "/assets/docs/assets/tutorials/extensions/web/verified.png",
    alt: "Evener transcript showing a startup hook notice, activated skill, MCP echo tool result, and plugin slash command.",
    docHref: "/docs/extensions.html",
    docLabel: "Explore extensions",
  },
];

const activeShotId = ref("evidence");
const activeShot = computed(
  () => showcaseItems.find((item) => item.id === activeShotId.value) || showcaseItems[0],
);

const attentionStates = [
  {
    pillClass: "ev-pill-attention",
    dotClass: "ev-dot-attention",
    label: "Needs you",
    summary:
      "Waiting on a question batch, a sandbox or harness approval, or a failed turn. Jump straight to the next session needing attention with Mod+J.",
  },
  {
    pillClass: "ev-pill-alive",
    dotClass: "ev-dot-alive",
    label: "Working",
    summary:
      "Actively streaming, executing tools, or waiting out a provider quota reset. Live pulse status surfaces quiet or stalled sessions automatically.",
  },
  {
    pillClass: "",
    dotClass: "ev-dot-accent",
    label: "Waiting",
    summary:
      "The main turn settled while child delegates, background shell jobs, or armed watches remain live and will wake the session when done.",
  },
  {
    pillClass: "",
    dotClass: "",
    label: "Idle",
    summary:
      "Quiet and ready for your next prompt. Resident daemons retire automatically after an idle timeout and resume seamlessly when you write again.",
  },
];

const surfaces = [
  {
    eyebrow: "Desktop & Mobile Web",
    title: "Browser workspace",
    body: "Multi-pane Dockview workspace served by your hub: 4 Live bands, 6-tab Overview (About, Links, Agents, Jobs, Watches, Tasks), side-by-side Document preview & download, interactive HTML previews, and keyboard-first triage.",
    href: "/surfaces.html#browser-workspace",
    cta: "Explore web workspace",
  },
  {
    eyebrow: "iOS 27.1+ · Swift",
    title: "Native iPhone app",
    body: "Conversation-first Swift client with Needs you rows, Board jump strip, folding headings, full-history Find, inline Mermaid diagrams, Share extension, Background App Refresh notifications, 100 MB offline cache, and hub/host administration.",
    href: "/surfaces.html#iphone-client",
    cta: "Explore iPhone app",
  },
  {
    eyebrow: "Scripting & CI",
    title: "Noninteractive CLI",
    body: "One single binary (evener) for one-shot prompts, --resume, --code-mode, evener hub, evener mcp, evener plugin, evener harness check, and evener doctor diagnostics.",
    href: "/surfaces.html#cli",
    cta: "Explore CLI",
  },
  {
    eyebrow: "Hardware Client",
    title: "Playdate client",
    body: "A standalone C client connecting over Tailscale and AppWire v7 with acoustic or QR device pairing, paged transcripts, and voice drafts.",
    href: "/surfaces.html#playdate-client",
    cta: "See Playdate client",
  },
];

const capabilities = [
  {
    title: "Multi-host hub & provisioning",
    body: "Attach remote Linux and macOS hosts over SSH, deploy hub updates, and provision providers, launch defaults, plugins, and MCP configs cleanly from one hub.",
    href: "/docs/evener-hub-remote-operations.html",
  },
  {
    title: "Managed Git worktrees",
    body: "Give root sessions (manage_worktree) and parallel delegates (isolation: \"worktree\") Git-locked isolated checkouts stored outside your repo tree.",
    href: "/docs/worktrees.html",
  },
  {
    title: "External harnesses (ACP)",
    body: "Host Claude Code, Codex, Pi, OpenCode, Antigravity, or custom ACP v1 harnesses on your workspace host with permission routing and optional Evener MCP tools.",
    href: "/docs/external-harnesses.html",
  },
  {
    title: "Code Mode",
    body: "Persistent sandboxed QuickJS workspace (run_code) for batching tools, filtering huge artifacts via artifacts.*, running structured llm.map calls, and fanning out subagents.",
    href: "/docs/code-mode.html",
  },
  {
    title: "Scheduled jobs",
    body: "Hub-owned cron sessions (/schedules and schedules/*.toml) supporting sticky, fresh, or explicit session targets, grace windows, and Manager control.",
    href: "/docs/schedules.html",
  },
  {
    title: "Skills, plugins, hooks & MCP OAuth",
    body: "9 bundled skills, marketplace plugins with Settings management, 14 shell/prompt lifecycle hooks, and MCP servers with automatic browser or CLI OAuth sign-in.",
    href: "/docs/extensions.html",
  },
  {
    title: "25+ providers & local Ollama",
    body: "Anthropic, OpenAI & Codex subscriptions, Google & Vertex, GitHub Copilot, Bedrock, OpenRouter, Ollama, and custom OpenAI/Anthropic/Google-compatible endpoints.",
    href: "/docs/llm-providers.html",
  },
  {
    title: "Interactive HTML previews",
    body: "Publish immutable single-page HTML apps (display_html) backed by per-project Git snapshots and rendered inside an opaque-origin sandboxed viewer.",
    href: "/docs/html-previews.html",
  },
];
</script>

<template>
  <div class="ev-page">
    <!-- Hero -->
    <section class="ev-hero">
      <div class="ev-container">
        <div class="ev-split">
          <div>
            <p class="ev-eyebrow">
              <span class="ev-dot ev-dot-alive" aria-hidden="true"></span>
              Local-first · Linux &amp; macOS
            </p>
            <h1 class="ev-h1">A coding agent you can steer, verify, and trust.</h1>
            <p class="ev-lead">
              Evener runs on your computer or remote hosts — reading files, running commands,
              editing code in isolated Git worktrees, and recording every step. Follow and steer
              live sessions from your browser or native iPhone app, or run one-shot and resumed
              tasks from the noninteractive CLI.
            </p>
            <div class="ev-actions">
              <a class="ev-btn ev-btn-primary" href="/docs/getting-started.html">
                Get started
              </a>
              <a class="ev-btn ev-btn-secondary" href="/install.html">
                Install Evener
              </a>
              <a class="ev-btn ev-btn-secondary" href="/docs/index.html">
                Read the docs
              </a>
            </div>
          </div>

          <div>
            <InstallWidget />
          </div>
        </div>
      </div>
    </section>

    <!-- Live UI Showcase -->
    <section class="ev-section ev-section-alt">
      <div class="ev-container">
        <p class="ev-eyebrow">Real interface · Scripted-provider captures from main</p>
        <h2 class="ev-h2">Follow the work without trusting a black box.</h2>
        <p class="ev-lead">
          A model's summary is not a test result. Evener keeps prompts, tool calls, diffs,
          command output, and queued steers in one inspectable timeline.
        </p>

        <div style="margin-bottom: 18px;">
          <div class="ev-tabs" role="tablist" aria-label="Interface walkthrough">
            <button
              v-for="item in showcaseItems"
              :key="item.id"
              type="button"
              class="ev-tab"
              role="tab"
              :aria-selected="activeShotId === item.id ? 'true' : 'false'"
              @click="activeShotId = item.id"
            >
              {{ item.tab }}
            </button>
          </div>
        </div>

        <div class="ev-window" data-testid="showcase-window">
          <div class="ev-window-bar">
            <span class="ev-window-dots" aria-hidden="true">
              <span></span><span></span><span></span>
            </span>
            <span class="ev-window-title">{{ activeShot.title }}</span>
            <a class="ev-link" :href="activeShot.docHref">{{ activeShot.docLabel }} →</a>
          </div>
          <img
            class="ev-window-img"
            :src="activeShot.img"
            :alt="activeShot.alt"
            loading="eager"
          />
        </div>
        <p class="ev-meta-note" style="max-width: 76ch;">
          {{ activeShot.caption }}
        </p>
      </div>
    </section>

    <!-- Four-state Attention Model -->
    <section class="ev-section">
      <div class="ev-container">
        <p class="ev-eyebrow">Attention &amp; Session State</p>
        <h2 class="ev-h2">Know which session needs you — and which ones are quietly working.</h2>
        <p class="ev-lead">
          Closing a tab does not stop an agent, and a quiet screen does not mean a job passed.
          Evener groups every local and remote session into four explicit states.
        </p>
        <div class="ev-grid-4">
          <div v-for="state in attentionStates" :key="state.label" class="ev-card">
            <span class="ev-pill" :class="state.pillClass">
              <span class="ev-dot" :class="state.dotClass" aria-hidden="true"></span>
              {{ state.label }}
            </span>
            <p class="ev-body">{{ state.summary }}</p>
          </div>
        </div>
      </div>
    </section>

    <!-- One Hub, Four Surfaces -->
    <section class="ev-section ev-section-alt">
      <div class="ev-container">
        <p class="ev-eyebrow">One hub · AppWire v7</p>
        <h2 class="ev-h2">Start at your desk, steer from your phone, script in CI.</h2>
        <p class="ev-lead">
          The hub separates where sessions execute from where you observe them. Sessions,
          transcripts, and files stay on your hosts; every client syncs over AppWire.
        </p>
        <div class="ev-grid-4">
          <a
            v-for="surface in surfaces"
            :key="surface.title"
            class="ev-card ev-card-interactive"
            :href="surface.href"
          >
            <p class="ev-eyebrow" style="margin-bottom: 4px;">{{ surface.eyebrow }}</p>
            <h3 class="ev-h3">{{ surface.title }}</h3>
            <p class="ev-body">{{ surface.body }}</p>
            <div class="ev-card-footer">
              <span class="ev-link">{{ surface.cta }} →</span>
            </div>
          </a>
        </div>
      </div>
    </section>

    <!-- Capabilities Matrix -->
    <section class="ev-section">
      <div class="ev-container">
        <div style="display: flex; flex-wrap: wrap; justify-content: space-between; align-items: flex-end; gap: 16px; margin-bottom: 24px;">
          <div>
            <p class="ev-eyebrow">Capabilities</p>
            <h2 class="ev-h2" style="margin-bottom: 8px;">Built for sustained engineering work.</h2>
            <p class="ev-body" style="max-width: 62ch;">
              Every subsystem has one clear source of truth, durable crash recovery, and an
              evergreen user guide.
            </p>
          </div>
          <a class="ev-btn ev-btn-secondary" href="/capabilities.html">
            All capabilities &amp; architecture →
          </a>
        </div>

        <div class="ev-grid-4">
          <a
            v-for="cap in capabilities"
            :key="cap.title"
            class="ev-card ev-card-interactive"
            :href="cap.href"
          >
            <h3 class="ev-h3">{{ cap.title }}</h3>
            <p class="ev-body">{{ cap.body }}</p>
            <div class="ev-card-footer">
              <span class="ev-link">Read guide →</span>
            </div>
          </a>
        </div>
      </div>
    </section>

    <!-- Trust & Evidence Strip -->
    <section class="ev-section ev-section-alt">
      <div class="ev-container">
        <div class="ev-split">
          <div>
            <p class="ev-eyebrow">Work with evidence</p>
            <h2 class="ev-h2">Honest boundaries, OS sandboxes, and host-owned data.</h2>
            <p class="ev-lead">
              Prompt instructions guide a model; OS sandboxes restrict its tools. Evener
              enforces Linux <code>bwrap</code> and macOS Seatbelt policies, masks hub and
              OAuth state inside sandboxed runs, and keeps every transcript, memory page, and
              credential on machines you control.
            </p>
            <div class="ev-actions">
              <a class="ev-btn ev-btn-secondary" href="/security.html">Security &amp; trust model</a>
              <a class="ev-btn ev-btn-secondary" href="/docs/sandboxing.html">Sandboxing guide</a>
            </div>
          </div>

          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 4px;">Agent-readable docs</p>
            <h3 class="ev-h3">Complete Markdown &amp; <code>llms.txt</code> built in</h3>
            <p class="ev-body">
              Every chapter in the documentation ships alongside a complete, component-free
              Markdown export and a machine-readable index so coding agents can read Evener's
              exact docs directly without scraping HTML.
            </p>
            <ul class="ev-list" style="margin-top: 4px;">
              <li><a class="ev-link" href="/llms.txt">/llms.txt</a> — index of all 37 published guides</li>
              <li><a class="ev-link" href="/docs/reference/appwire.html">AppWire v7 protocol reference</a></li>
              <li><a class="ev-link" href="/docs/cli.html">CLI &amp; <code>evener doctor</code> reference</a></li>
            </ul>
          </div>
        </div>
      </div>
    </section>

    <!-- Final CTA -->
    <section class="ev-section">
      <div class="ev-container">
        <div class="ev-cta-panel">
          <div>
            <p class="ev-eyebrow" style="margin-bottom: 6px;">Ready to run a real task?</p>
            <h2 class="ev-h2" style="margin-bottom: 8px;">Install Evener and finish a verified repair in minutes.</h2>
            <p class="ev-body">
              Connect Anthropic, OpenAI/Codex, Google, GitHub Copilot, Ollama, or any compatible
              endpoint right from New session.
            </p>
          </div>
          <div class="ev-actions">
            <a class="ev-btn ev-btn-primary" href="/docs/getting-started.html">Start the tutorial</a>
            <a
              class="ev-btn ev-btn-secondary"
              href="https://github.com/prime-radiant-inc/evener"
              target="_blank"
              rel="noreferrer"
            >
              View on GitHub
            </a>
          </div>
        </div>
      </div>
    </section>
  </div>
</template>
