<script setup>
const webShot = "/assets/docs/assets/tutorials/daily/web/verified.png";
const cliShot = "/assets/docs/assets/tutorials/receipt/cli/verified.png";
</script>

<template>
  <div class="ev-page">
    <section class="ev-hero-sub">
      <div class="ev-container">
        <p class="ev-eyebrow">Surfaces · One hub over AppWire v7</p>
        <h1 class="ev-h1">Every client speaks to the same live sessions.</h1>
        <p class="ev-lead">
          Your hub and session daemons run on your development machines. Follow and steer live
          sessions from the browser workspace at your desk, the native Swift iPhone client away
          from your keyboard, or a Playdate over Tailscale — and script one-shot or resumed
          tasks from the noninteractive CLI.
        </p>
        <div class="ev-actions">
          <a class="ev-btn ev-btn-primary" href="/install.html">Install Evener</a>
          <a class="ev-btn ev-btn-secondary" href="/docs/concepts.html">How Evener works</a>
        </div>
      </div>
    </section>

    <!-- Browser workspace -->
    <section id="browser-workspace" class="ev-section ev-section-alt">
      <div class="ev-container">
        <div class="ev-split">
          <div>
            <p class="ev-eyebrow">Desktop &amp; Mobile Web</p>
            <h2 class="ev-h2">Browser workspace</h2>
            <p class="ev-lead" style="margin-bottom: 18px;">
              Served directly by <code>evener hub</code> on loopback or your tailnet. Designed
              as a calm multi-pane workbench for steering parallel sessions without losing your
              reading place.
            </p>
            <ul class="ev-list">
              <li><strong>4 Live bands &amp; triage:</strong> Sessions organize under <strong>Needs you</strong>, <strong>Working</strong>, <strong>Waiting</strong>, and <strong>Idle</strong> with live pulse indicators, <code>Mod+J</code> / floating <strong>Next needs you</strong>, date-folded Archives, and full-text past search.</li>
              <li><strong>6-tab Overview:</strong> Inspect <strong>About</strong> (editable goal, progress, context ring, workspace, active tools), <strong>Links</strong>, <strong>Agents</strong> (automatic nested cascade), <strong>Jobs</strong>, <strong>Watches</strong>, and <strong>Tasks</strong>.</li>
              <li><strong>Rich composer &amp; pending stack:</strong> Attach files and images, insert atomic <code>@file</code> mention pills and <code>/skill</code> commands, steer active turns, or edit/promote/cancel queued messages inline.</li>
              <li><strong>Side-by-side documents &amp; HTML previews:</strong> Open any referenced file in a Rendered/Raw Document pane with whole-file download, or inspect sandboxed <code>display_html</code> snapshots inline or in their own tab.</li>
              <li><strong>Full Settings workbench:</strong> Manage providers &amp; OAuth, marketplace plugins, MCP servers &amp; OAuth, external ACP harnesses, remote host provisioning, hub updates, and resident daemons.</li>
            </ul>
            <div class="ev-actions" style="margin-top: 22px;">
              <a class="ev-btn ev-btn-secondary" href="/docs/daily-work.html">Daily work guide</a>
              <a class="ev-btn ev-btn-secondary" href="/docs/evener-hub.html">Hub runbook</a>
            </div>
          </div>

          <div class="ev-window">
            <div class="ev-window-bar">
              <span class="ev-window-dots" aria-hidden="true"><span></span><span></span><span></span></span>
              <span class="ev-window-title">Browser workspace · Steer, queue &amp; continuation</span>
            </div>
            <img
              class="ev-window-img"
              :src="webShot"
              alt="Evener browser workspace showing steered turn, queued follow-up, interrupted marker, and continued session."
              loading="lazy"
            />
          </div>
        </div>
      </div>
    </section>

    <!-- Native iPhone client -->
    <section id="iphone-client" class="ev-section">
      <div class="ev-container">
        <p class="ev-eyebrow">iOS 27.1+ · Native Swift · TestFlight</p>
        <h2 class="ev-h2">Evener for iPhone</h2>
        <p class="ev-lead">
          A conversation-first Swift client built directly on AppWire v7 — no embedded web
          wrapper. Answer agent questions, approve escalations, review diffs, and manage hubs
          from your pocket.
        </p>

        <div class="ev-grid-3">
          <div class="ev-card">
            <h3 class="ev-h3">Board &amp; Needs you</h3>
            <p class="ev-body">
              Compact Needs you rows for questions, approvals, warnings, and restarts; failed
              turns with inline <strong>Retry</strong>; a section count jump strip; Board search;
              and a floating Needs you triage button inside conversations.
            </p>
          </div>
          <div class="ev-card">
            <h3 class="ev-h3">Reading, Find &amp; Mermaid</h3>
            <p class="ev-body">
              Folding conversation headings, pull-left timestamps, persistent action groups,
              <code>⌘F</code> Find across full history (thoughts, tool output, notifications),
              syntax-colored diffs and shell commands, and offline pinch-zoom Mermaid diagrams.
            </p>
          </div>
          <div class="ev-card">
            <h3 class="ev-h3">Compose, Share &amp; Files</h3>
            <p class="ev-body">
              Photos, Camera, Files, Paste, context ring, inline model and reasoning effort
              pickers, <code>@file</code> mentions, iOS Share extension (with <strong>Shared items</strong>
              inbox), and a full workspace file browser.
            </p>
          </div>
          <div class="ev-card">
            <h3 class="ev-h3">Local notifications &amp; offline cache</h3>
            <p class="ev-body">
              iOS Background App Refresh delivers local notifications for Needs you, Failed, and
              unread replies (no push server required). A 100 MB on-device cache keeps recent
              conversations readable offline while preserving drafts and queued sends.
            </p>
          </div>
          <div class="ev-card">
            <h3 class="ev-h3">Manage hubs &amp; pair clients</h3>
            <p class="ev-body">
              Run hub updates, inspect resident daemons, deploy and provision remote hosts, edit
              providers, plugins, MCP servers, and <code>AGENTS.md</code>, or issue QR and sound
              invitations for another client directly from Settings.
            </p>
          </div>
          <div class="ev-card">
            <h3 class="ev-h3">Explore without a hub</h3>
            <p class="ev-body">
              First-run pairing includes an in-app demo hub speaking real AppWire so you can
              explore the Board, transcripts, and navigation before pairing your own machine.
            </p>
          </div>
        </div>

        <div class="ev-actions" style="margin-top: 22px;">
          <a class="ev-btn ev-btn-secondary" href="/docs/native-app.html">Native app guide</a>
          <a class="ev-btn ev-btn-secondary" href="/docs/device-pairing.html">Device pairing protocol</a>
        </div>
      </div>
    </section>

    <!-- CLI -->
    <section id="cli" class="ev-section ev-section-alt">
      <div class="ev-container">
        <div class="ev-split">
          <div>
            <p class="ev-eyebrow">One binary · Scripts, CI &amp; Operations</p>
            <h2 class="ev-h2">Noninteractive CLI</h2>
            <p class="ev-lead" style="margin-bottom: 18px;">
              One <code>evener</code> executable runs one-shot tasks, persistent session daemons,
              the hub service, provider and MCP logins, plugin management, and read-only
              diagnostics.
            </p>
            <ul class="ev-list">
              <li><strong>One-shot &amp; continuation:</strong> <code>evener --model …</code> writes the final answer to stdout and progress/errors to stderr; continue saved runs with <code>--resume</code> or <code>--resume-last</code>.</li>
              <li><strong>Code Mode &amp; Sandboxing:</strong> Toggle <code>--code-mode</code>, <code>--tool-mode</code>, <code>--sandbox</code>, <code>--timeout</code>, <code>--max-rounds</code>, and <code>--disable-memory</code> per run.</li>
              <li><strong>Auth &amp; extensions:</strong> <code>evener openai</code>, <code>evener github-copilot</code>, <code>evener mcp login|status|logout</code>, <code>evener plugin</code>, and <code>evener harness check</code>.</li>
              <li><strong>Read-only diagnostics:</strong> <code>evener doctor</code> inspects sessions, transcripts, plugins, API logs, schedules, lifecycles, and ACP harnesses.</li>
            </ul>
            <div class="ev-actions" style="margin-top: 22px;">
              <a class="ev-btn ev-btn-secondary" href="/docs/cli.html">CLI reference</a>
              <a class="ev-btn ev-btn-secondary" href="/docs/automation.html">Automation &amp; Managers</a>
            </div>
          </div>

          <div class="ev-window">
            <div class="ev-window-bar">
              <span class="ev-window-dots" aria-hidden="true"><span></span><span></span><span></span></span>
              <span class="ev-window-title">CLI transcript · Verified receipt repair</span>
            </div>
            <img
              class="ev-window-img"
              :src="cliShot"
              alt="Rendered CLI command transcript showing evener repairing receipt.py and python3 check.py passing."
              loading="lazy"
            />
          </div>
        </div>
      </div>
    </section>

    <!-- Playdate & Custom Integrations -->
    <section id="playdate-client" class="ev-section">
      <div class="ev-container">
        <div class="ev-grid-2">
          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 4px;">Hardware client · Separate repository</p>
            <h2 class="ev-h2" style="font-size: 1.55rem;">Playdate C client</h2>
            <p class="ev-body">
              A standalone native C client for Panic's Playdate connects directly over Tailscale
              and AppWire v7 with zero Playdate-specific endpoints on the hub. Pair it from your
              browser or iPhone using Evener's acoustic modem (<code>Pair using sound</code>) or
              QR invitation, browse paged session transcripts, and dictate follow-ups.
            </p>
            <div class="ev-actions" style="margin-top: 10px;">
              <a
                class="ev-btn ev-btn-secondary"
                href="https://github.com/prime-radiant-inc/evener-client-playdate"
                target="_blank"
                rel="noreferrer"
              >
                evener-client-playdate on GitHub
              </a>
              <a class="ev-link" href="/docs/device-pairing.html">Acoustic pairing spec →</a>
            </div>
          </div>

          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 4px;">Build your own client</p>
            <h2 class="ev-h2" style="font-size: 1.55rem;">AppWire v7 &amp; TypeScript SDK</h2>
            <p class="ev-body">
              Every live surface speaks the same documented JSON-RPC protocol
              (<code>evener-appwire-v7</code>) over WebSocket, and custom terminal or editor
              clients can connect over stdio with <code>evener hub attach --stdio</code>. Build
              custom dashboards or automation bots using the reference protocol and shared
              TypeScript client.
            </p>
            <div class="ev-actions" style="margin-top: 10px;">
              <a class="ev-btn ev-btn-secondary" href="/docs/integrations.html">Build an integration</a>
              <a class="ev-link" href="/docs/reference/appwire.html">AppWire protocol →</a>
            </div>
          </div>
        </div>
      </div>
    </section>
  </div>
</template>
