<script setup>
const sandboxModes = [
  {
    mode: "Full access (off)",
    writes: "Unrestricted host filesystem",
    network: "Host network",
    when: "Trusted repositories where you explicitly want full host access.",
  },
  {
    mode: "Workspace write",
    writes: "Allowed inside workspace & scratch; system/home protected",
    network: "Enabled by default; disable with --sandbox-net off or browser setting",
    when: "Everyday coding tasks — lets the agent edit and test inside the repo while blocking edits elsewhere.",
  },
  {
    mode: "Read-only",
    writes: "Workspace edits blocked",
    network: "Enabled by default; disable with --sandbox-net off or browser setting",
    when: "Code review, audits, and architecture exploration.",
  },
  {
    mode: "Restricted",
    writes: "Tightest filesystem and command boundary",
    network: "Enabled by default; disable with --sandbox-net off or browser setting",
    when: "Unfamiliar codebases or defense-in-depth automation (pair with tool egress disabled).",
  },
];
</script>

<template>
  <div class="ev-page">
    <section class="ev-hero-sub">
      <div class="ev-container">
        <p class="ev-eyebrow">Security &amp; Trust Model</p>
        <h1 class="ev-h1">Prompt wording is guidance. OS boundaries are enforcement.</h1>
        <p class="ev-lead">
          Evener is engineered around explicit, verifiable security boundaries: OS-level
          sandboxes on Linux and macOS, host-wide sandbox floors, credential and state-root
          masking, opaque-origin preview isolation, and encrypted credential delivery for
          invitation pairing.
        </p>
        <div class="ev-actions">
          <a class="ev-btn ev-btn-primary" href="/docs/sandboxing.html">Sandboxing reference</a>
          <a class="ev-btn ev-btn-secondary" href="/docs/security.html">Security guide</a>
        </div>
      </div>
    </section>

    <!-- Sandbox modes -->
    <section class="ev-section ev-section-alt">
      <div class="ev-container">
        <p class="ev-eyebrow">Execution Boundaries · Linux bwrap &amp; macOS Seatbelt</p>
        <h2 class="ev-h2">Four access modes, plus a host-wide sandbox floor.</h2>
        <p class="ev-lead">
          Select the least access a task needs in <strong>New session → Access</strong> or
          <code>--sandbox</code>, and turn off tool network egress separately with the browser
          network setting or <code>--sandbox-net off</code> (egress is enabled by default).
          Setting <code>sandbox</code> in the host's global <code>launch.toml</code> enforces a
          host floor that explicit native <code>thread/start</code> <code>launchOverrides.sandbox</code>
          requests cannot weaken; see <a class="ev-link" href="/docs/configuration.html">Configuration</a>
          for how launch layers merge.
        </p>

        <div class="ev-table-wrap">
          <table class="ev-table">
            <thead>
              <tr>
                <th>Access mode</th>
                <th>Filesystem boundary</th>
                <th>Network</th>
                <th>Recommended use</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="row in sandboxModes" :key="row.mode">
                <td><strong>{{ row.mode }}</strong></td>
                <td>{{ row.writes }}</td>
                <td>{{ row.network }}</td>
                <td>{{ row.when }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </section>

    <!-- Defense-in-depth layers -->
    <section class="ev-section">
      <div class="ev-container">
        <p class="ev-eyebrow">Defense in Depth</p>
        <h2 class="ev-h2">Protection across credentials, code execution, previews, and pairing.</h2>
        <div class="ev-grid-2" style="margin-top: 24px;">
          <div class="ev-card">
            <h3 class="ev-h3">State-root &amp; secret masking</h3>
            <p class="ev-body">
              Sandboxed sessions mask Evener's sensitive state paths — <code>auth-token</code>,
              <code>auth/</code>, <code>run/</code>, and <code>mcp-oauth/</code> (plus
              <code>EVENER_MCP_OAUTH_STORE_ROOT</code>) — and pre-create owner-only Linux
              <code>bwrap</code> mount targets before launch. Command hooks scrub secret
              environment variables (<code>*KEY*</code>, <code>*SECRET*</code>,
              <code>*TOKEN*</code>, <code>*PASSWORD*</code>, <code>*CREDENTIAL*</code>) even
              when the sandbox is off.
            </p>
          </div>

          <div class="ev-card">
            <h3 class="ev-h3">Code Mode worker OS sandbox</h3>
            <p class="ev-body">
              In Code Mode, the QuickJS <code>_code-worker</code> subprocess runs inside its own
              zero-filesystem, zero-network OS sandbox (<code>bwrap</code> /
              <code>sandbox-exec</code>) whenever available. Every tool and confined
              <code>fs</code> call relays back to the session host under your selected sandbox
              policy.
            </p>
          </div>

          <div class="ev-card">
            <h3 class="ev-h3">Opaque-origin HTML preview proof</h3>
            <p class="ev-body">
              Interactive <code>display_html</code> previews load inside an opaque
              <code>sandbox="allow-scripts"</code> child frame with a strict CSP and
              <code>Connection-Allowlist</code>. Before mounting author markup, the viewer runs
              a live enforcement proof and falls back to literal plain-text source if the browser
              cannot enforce the boundary.
            </p>
          </div>

          <div class="ev-card">
            <h3 class="ev-h3">Self-hosted device pairing</h3>
            <p class="ev-body">
              <strong>Settings → Clients</strong> offers two self-hosted paths with no cloud
              relay: a default direct QR/link carrying a reusable hub sign-in credential (valid
              until you rotate the hub token), and an optional short-lived (10-minute) invitation
              flow with an 8-group operator comparison code (<code>SHA-512</code>) and
              <code>X25519</code> / <code>XSalsa20-Poly1305</code> encrypted
              <code>EVP1</code> credential delivery. Subsequent AppWire traffic relies on HTTPS
              or a protected network such as Tailscale.
            </p>
            <div class="ev-card-footer">
              <a class="ev-link" href="/docs/device-pairing.html">Device pairing spec →</a>
            </div>
          </div>
        </div>
      </div>
    </section>

    <!-- Honest boundaries -->
    <section class="ev-section ev-section-alt">
      <div class="ev-container">
        <div class="ev-card">
          <p class="ev-eyebrow" style="margin-bottom: 6px;">Honest boundaries</p>
          <h2 class="ev-h2" style="font-size: 1.55rem;">What Evener does not hide from you</h2>
          <ul class="ev-list">
            <li><strong>Hosted model providers receive prompt and tool context:</strong> Content sent for inference leaves your host when using a hosted provider. Use <a class="ev-link" href="/docs/ollama.html">Ollama</a> when inference must stay local.</li>
            <li><strong>External ACP harnesses run outside Evener's sandbox:</strong> Vendor harnesses execute their own tool trees. When a host or project requires Evener's sandbox, the hub refuses ACP launches (<code>sandbox_refused</code>).</li>
            <li><strong>Keep credentials out of prompts and repos:</strong> Store provider keys in owner-only <code>credentials.toml</code> or host environment variables — never inside project files or session messages.</li>
            <li><strong>Verify changes before accepting:</strong> Stopping a session does not undo edits already written to disk. Inspect <code>git diff</code> and run your own acceptance checks.</li>
          </ul>
          <div class="ev-actions" style="margin-top: 18px;">
            <a class="ev-btn ev-btn-secondary" href="/docs/security.html">Read full Security guide</a>
            <a class="ev-btn ev-btn-secondary" href="/docs/configuration.html">Configuration &amp; scope</a>
          </div>
        </div>
      </div>
    </section>
  </div>
</template>
