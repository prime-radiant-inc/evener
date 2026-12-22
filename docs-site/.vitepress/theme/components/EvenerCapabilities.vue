<script setup>
const providers = [
  "Anthropic",
  "OpenAI",
  "OpenAI Codex",
  "Google",
  "Google Vertex",
  "GitHub Copilot",
  "Amazon Bedrock",
  "Ollama",
  "OpenRouter",
  "DeepSeek",
  "xAI",
  "Mistral",
  "Groq",
  "Together",
  "Fireworks",
  "Cerebras",
  "Moonshot / Kimi",
  "MiniMax",
  "OpenAI-compatible",
  "Anthropic-compatible",
  "Google-compatible",
];

const harnesses = [
  { id: "claude", agent: "Claude Code (claude)", connector: "Evener claude-agent-acp (native binary)" },
  { id: "codex", agent: "OpenAI Codex (codex)", connector: "Evener codex-acp (Node)" },
  { id: "pi", agent: "Pi (pi)", connector: "Atrium pi-acp (Node 22.19+)" },
  { id: "opencode", agent: "OpenCode (opencode acp)", connector: "Native ACP (no connector)" },
  { id: "antigravity", agent: "Google Antigravity (agy acp)", connector: "Native ACP (no connector)" },
  { id: "custom", agent: "Any ACP v1 program", connector: "Configured in acp-harnesses.toml" },
];
</script>

<template>
  <div class="ev-page">
    <section class="ev-hero-sub">
      <div class="ev-container">
        <p class="ev-eyebrow">Capabilities &amp; Architecture</p>
        <h1 class="ev-h1">Designed for multi-host, multi-agent engineering.</h1>
        <p class="ev-lead">
          Evener pairs an evidence-first session engine with hub-level routing, isolated Git
          worktrees, external ACP harnesses, programmatic Code Mode, cron schedules, and an
          open extension ecosystem.
        </p>
      </div>
    </section>

    <!-- Multi-host & Worktrees -->
    <section class="ev-section ev-section-alt">
      <div class="ev-container">
        <div class="ev-grid-2">
          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 4px;">Multi-host Hub</p>
            <h2 class="ev-h2" style="font-size: 1.55rem;">Work seamlessly across machines over SSH</h2>
            <p class="ev-body">
              Attach remote Linux or macOS hosts to your hub in <strong>Settings → Hosts</strong>
              using ordinary SSH destinations (<code>user@host</code>). Each host owns its own
              workspace files, credentials, and session daemons while appearing in one unified
              browser and iPhone sidebar.
            </p>
            <ul class="ev-list">
              <li><strong>Host provisioning:</strong> Plan and apply providers, launch defaults, plugins, MCP configs, and <code>AGENTS.md</code> to remote hosts with durable operation reports.</li>
              <li><strong>Daemon idle retirement:</strong> Idle daemons retire automatically (and archived sessions shorten to 1 minute) and resume cleanly on your next message.</li>
              <li><strong>Version-skew tolerance:</strong> Hubs tolerate older daemons and older remote hubs without wedging active work.</li>
            </ul>
            <div class="ev-card-footer">
              <a class="ev-link" href="/docs/evener-hub-remote-operations.html">Remote operations →</a>
              &nbsp;·&nbsp;
              <a class="ev-link" href="/docs/daemon-idle-retirement.html">Idle retirement →</a>
            </div>
          </div>

          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 4px;">Isolation &amp; Parallelism</p>
            <h2 class="ev-h2" style="font-size: 1.55rem;">Managed Git worktrees &amp; Manager sessions</h2>
            <p class="ev-body">
              Stop two agents from colliding in the same checkout. Both root sessions
              (<code>manage_worktree</code>) and parallel delegates
              (<code>isolation: "worktree"</code>) work in Git-locked checkouts kept cleanly
              outside your repository tree.
            </p>
            <ul class="ev-list">
              <li><strong>Safe lifecycle:</strong> Unchanged and ancestry-merged lanes clean up automatically at close; dirty, unmerged, and squash-merged lanes stay preserved for explicit review.</li>
              <li><strong>Manager sessions:</strong> Opt any session in as a Manager to discover, observe, watch, steer, approve, and spawn worker sessions across local and remote hosts.</li>
              <li><strong>Watches &amp; job control:</strong> Bounded timers, output-match watches, and process-group-reaped background jobs with clear restart semantics.</li>
            </ul>
            <div class="ev-card-footer">
              <a class="ev-link" href="/docs/worktrees.html">Worktrees guide →</a>
              &nbsp;·&nbsp;
              <a class="ev-link" href="/docs/automation.html">Manager sessions →</a>
              &nbsp;·&nbsp;
              <a class="ev-link" href="/docs/job-control.html">Job control →</a>
            </div>
          </div>
        </div>
      </div>
    </section>

    <!-- External ACP Harnesses -->
    <section class="ev-section">
      <div class="ev-container">
        <p class="ev-eyebrow">Agent Client Protocol (ACP v1)</p>
        <h2 class="ev-h2">Run external coding-agent harnesses inside Evener.</h2>
        <p class="ev-lead">
          Keep one unified browser and iPhone workspace even when a task calls for another
          vendor's harness. Install and check connectors from <strong>Settings → Agent setup →
          External harnesses</strong>, optionally bridge Evener's notes, links, tasks, memory,
          and child delegation over MCP, and diagnose launch issues with
          <code>evener doctor harnesses</code>.
        </p>

        <div class="ev-table-wrap">
          <table class="ev-table">
            <thead>
              <tr>
                <th>Harness ID</th>
                <th>Vendor agent (yours)</th>
                <th>Connector (Evener-managed or native)</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="h in harnesses" :key="h.id">
                <td><code>{{ h.id }}</code></td>
                <td>{{ h.agent }}</td>
                <td>{{ h.connector }}</td>
              </tr>
            </tbody>
          </table>
        </div>

        <div class="ev-actions" style="margin-top: 20px;">
          <a class="ev-btn ev-btn-secondary" href="/docs/external-harnesses.html">External harnesses guide</a>
        </div>
      </div>
    </section>

    <!-- Code Mode, Schedules & HTML Previews -->
    <section class="ev-section ev-section-alt">
      <div class="ev-container">
        <p class="ev-eyebrow">Specialized Execution</p>
        <h2 class="ev-h2">Programmatic workflows, recurring schedules, and live previews.</h2>
        <div class="ev-grid-3" style="margin-top: 24px;">
          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 4px;">Sandboxed QuickJS</p>
            <h3 class="ev-h3">Code Mode (<code>run_code</code>)</h3>
            <p class="ev-body">
              Enable <code>--code-mode</code> or <code>--tool-mode code_mode_only</code> to give
              an agent a persistent ES2020 JavaScript workspace. Batch tool calls, search large
              retained outputs via <code>artifacts.*</code>, run schema-validated
              <code>llm.map</code> passes, and orchestrate <code>pipeline()</code> or
              <code>scheduleDAG()</code> workflows — all inspectable inside collapsible
              <code>CODE_CALLS</code> drawers.
            </p>
            <div class="ev-card-footer">
              <a class="ev-link" href="/docs/code-mode.html">Code Mode guide →</a>
            </div>
          </div>

          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 4px;">Hub-owned cron</p>
            <h3 class="ev-h3">Scheduled jobs (<code>/schedules</code>)</h3>
            <p class="ev-body">
              Define recurring cron sessions in <code>&lt;state&gt;/schedules/&lt;id&gt;.toml</code>
              or via a Manager's <code>schedule</code> tool. Supports explicit IANA timezones,
              DST-safe evaluation, <code>sticky</code> / <code>fresh</code> / explicit-ref
              targets, grace windows, <code>max_run</code> bounds, fail-streak pauses, and
              <code>evener doctor schedules</code>.
            </p>
            <div class="ev-card-footer">
              <a class="ev-link" href="/docs/schedules.html">Scheduled jobs guide →</a>
            </div>
          </div>

          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 4px;">Git-pinned artifacts</p>
            <h3 class="ev-h3">Interactive HTML previews</h3>
            <p class="ev-body">
              Interactive sessions can author single-page visualizers, diagrams, and prototypes
              with <code>display_html</code> and the bundled <code>building-html-apps</code>
              skill. Every snapshot is pinned immutably in <code>html-apps.git</code> and
              rendered inside an opaque-origin sandboxed viewer.
            </p>
            <div class="ev-card-footer">
              <a class="ev-link" href="/docs/html-previews.html">HTML previews guide →</a>
            </div>
          </div>
        </div>
      </div>
    </section>

    <!-- Extensions & Memory -->
    <section class="ev-section">
      <div class="ev-container">
        <p class="ev-eyebrow">Extend &amp; Remember</p>
        <h2 class="ev-h2">Skills, plugins, lifecycle hooks, MCP OAuth, and host memory.</h2>
        <div class="ev-grid-4" style="margin-top: 24px;">
          <a class="ev-card ev-card-interactive" href="/docs/skills.html">
            <h3 class="ev-h3">Skills &amp; commands</h3>
            <p class="ev-body">
              9 embedded bundled skills, project and personal skill directories, slash commands,
              and atomic pill insertion in the composer.
            </p>
            <div class="ev-card-footer"><span class="ev-link">Skills →</span></div>
          </a>

          <a class="ev-card ev-card-interactive" href="/docs/plugins.html">
            <h3 class="ev-h3">Plugins &amp; marketplaces</h3>
            <p class="ev-body">
              Install, upgrade, enable, and inspect marketplace plugins and custom delegate roles
              from <strong>Settings → Extensions → Plugins</strong> or <code>evener plugin</code>.
            </p>
            <div class="ev-card-footer"><span class="ev-link">Plugins →</span></div>
          </a>

          <a class="ev-card ev-card-interactive" href="/docs/hooks.html">
            <h3 class="ev-h3">14 lifecycle hooks</h3>
            <p class="ev-body">
              Run secret-scrubbed, process-group-reaped shell or prompt hooks on tool calls,
              compaction, subagent stops, and session events.
            </p>
            <div class="ev-card-footer"><span class="ev-link">Hooks →</span></div>
          </a>

          <a class="ev-card ev-card-interactive" href="/docs/mcp.html">
            <h3 class="ev-h3">MCP servers &amp; OAuth</h3>
            <p class="ev-body">
              Stdio and HTTP/SSE MCP servers with automatic browser or CLI OAuth sign-in
              (<code>evener mcp login</code>), scope grants, and sandbox-masked token storage.
            </p>
            <div class="ev-card-footer"><span class="ev-link">MCP servers →</span></div>
          </a>
        </div>
      </div>
    </section>

    <!-- Model Providers -->
    <section class="ev-section ev-section-alt">
      <div class="ev-container">
        <div class="ev-split">
          <div>
            <p class="ev-eyebrow">Model Freedom</p>
            <h2 class="ev-h2">Bring your own keys, subscriptions, or local Ollama models.</h2>
            <p class="ev-lead">
              Switch models or reasoning effort mid-conversation, route vision side-channels
              separately, recover cleanly from unsupported attachments, and let long-lived
              sessions wait out temporary usage-limit resets automatically.
            </p>
            <div class="ev-actions">
              <a class="ev-btn ev-btn-secondary" href="/docs/connecting-a-provider.html">Connect a provider</a>
              <a class="ev-btn ev-btn-secondary" href="/docs/llm-providers.html">Provider reference</a>
              <a class="ev-btn ev-btn-secondary" href="/docs/ollama.html">Local Ollama</a>
            </div>
          </div>

          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 6px;">Supported providers &amp; protocols</p>
            <div class="ev-chip-row">
              <span v-for="provider in providers" :key="provider" class="ev-chip">{{ provider }}</span>
            </div>
            <p class="ev-meta-note" style="margin-top: 14px;">
              Configure connections directly from <strong>New session → Connect provider</strong>,
              <strong>Settings → Providers &amp; credentials</strong>, <code>providers.toml</code>,
              or environment variables.
            </p>
          </div>
        </div>
      </div>
    </section>
  </div>
</template>
