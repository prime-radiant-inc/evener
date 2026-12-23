<script setup>
import InstallWidget from "./InstallWidget.vue";

const steps = [
  {
    num: "01",
    title: "Inspect & install",
    body: "Download install.sh into a fresh directory, review it, and run with EVENER_INSTALL_VERSION=snapshot (tracks main) or latest (tagged release). The script verifies SHA-256 checksums.",
  },
  {
    num: "02",
    title: "Start evener hub",
    body: "Run evener hub in a terminal. By default it binds 127.0.0.1:9180 and prints a private browser authorization URL. Retrieve it later with evener hub login-url.",
  },
  {
    num: "03",
    title: "Connect a provider",
    body: "Open New session at /new and select Connect provider for an API key, OpenAI Codex, GitHub Copilot, Custom endpoint, or configure local Ollama.",
  },
  {
    num: "04",
    title: "Verify your first task",
    body: "Pick a project directory with a clean Git tree, review Access mode, run a bounded task, and check git diff plus your own test command.",
  },
];
</script>

<template>
  <div class="ev-page">
    <section class="ev-hero-sub">
      <div class="ev-container">
        <p class="ev-eyebrow">Install Evener · macOS Apple Silicon &amp; Linux x64</p>
        <h1 class="ev-h1">One binary for the hub, daemons, and CLI.</h1>
        <p class="ev-lead">
          Prebuilt archives ship for <strong>macOS on Apple silicon</strong> (<code>darwin/arm64</code>)
          and <strong>Linux x64</strong> (<code>linux/amd64</code>). The installer verifies
          SHA-256 checksums, places <code>evener</code> in
          <code>~/.local/share/evener/bin</code>, and links it into <code>~/.local/bin</code>.
        </p>
        <div style="max-width: 780px;">
          <InstallWidget />
        </div>
      </div>
    </section>

    <!-- 4-step first run -->
    <section class="ev-section ev-section-alt">
      <div class="ev-container">
        <p class="ev-eyebrow">First-run loop</p>
        <h2 class="ev-h2">From zero to a verified repair in four steps.</h2>
        <div class="ev-steps" style="margin-top: 24px;">
          <div v-for="step in steps" :key="step.num" class="ev-step">
            <span class="ev-step-num">{{ step.num }}</span>
            <h3 class="ev-h3">{{ step.title }}</h3>
            <p class="ev-body">{{ step.body }}</p>
          </div>
        </div>
        <div class="ev-actions" style="margin-top: 24px;">
          <a class="ev-btn ev-btn-primary" href="/docs/getting-started.html">
            Walk through the full tutorial
          </a>
          <a class="ev-btn ev-btn-secondary" href="/docs/evener-hub-endpoints.html">
            Hub endpoints &amp; binding
          </a>
        </div>
      </div>
    </section>

    <!-- iPhone, Source builds, Upgrading -->
    <section class="ev-section">
      <div class="ev-container">
        <div class="ev-grid-3">
          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 4px;">iOS 27.1+ · Native Swift</p>
            <h3 class="ev-h3">Connect your iPhone</h3>
            <p class="ev-body">
              Build the native Swift iPhone app from source with Xcode (or install via TestFlight
              where your organization provides it), make sure your hub is
              reachable over HTTPS or a protected network such as Tailscale (not
              <code>127.0.0.1</code>), and pair from <strong>Settings → Clients</strong> using
              either the default reusable QR/link (valid until token rotation) or a 10-minute
              verified QR/sound invitation.
            </p>
            <div class="ev-card-footer">
              <a class="ev-link" href="/docs/native-app.html">Native app setup →</a>
              &nbsp;·&nbsp;
              <a class="ev-link" href="/docs/device-pairing.html">Pairing reference →</a>
            </div>
          </div>

          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 4px;">Other architectures &amp; contributors</p>
            <h3 class="ev-h3">Build from source</h3>
            <p class="ev-body">
              Need a custom platform build or want to run from a Git checkout? Evener builds with
              Go 1.27 and Node 22 from the main repository.
            </p>
            <pre class="ev-code-block" style="margin-top: 6px;"><code>git clone https://github.com/prime-radiant-inc/evener.git
cd evener
make install</code></pre>
            <div class="ev-card-footer">
              <a
                class="ev-link"
                href="https://github.com/prime-radiant-inc/evener/blob/main/docs/developing-evener/README.md"
                target="_blank"
                rel="noreferrer"
              >
                Developing Evener →
              </a>
            </div>
          </div>

          <div class="ev-card">
            <p class="ev-eyebrow" style="margin-bottom: 4px;">Keeping current</p>
            <h3 class="ev-h3">Upgrading an existing install</h3>
            <p class="ev-body">
              Upgrade from the terminal with <code>evener upgrade</code>, update your hub from
              <strong>Settings → Hub</strong> (with <strong>Update and restart</strong> or
              <strong>Install without restarting</strong>), and review migration notes before
              major upgrades.
            </p>
            <div class="ev-card-footer">
              <a class="ev-link" href="/docs/upgrading.html">Upgrading notes →</a>
              &nbsp;·&nbsp;
              <a class="ev-link" href="/docs/evener-hub.html">Hub runbook →</a>
            </div>
          </div>
        </div>
      </div>
    </section>
  </div>
</template>
