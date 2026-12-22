<script setup>
import { computed, ref } from "vue";

const modes = [
  {
    id: "snapshot",
    label: "Snapshot",
    note: "Tracks main (latest successful build) — closest match to the docs. Verifies SHA-256 and links into ~/.local/bin.",
    prepareCommand: `mkdir evener-install-review &&
cd evener-install-review &&
curl -fsSL https://raw.githubusercontent.com/prime-radiant-inc/evener/main/install.sh -o evener-install.sh &&
less evener-install.sh`,
    runLabel: "After reviewing the script, run",
    runCommand: `EVENER_INSTALL_VERSION=snapshot sh evener-install.sh`,
  },
  {
    id: "release",
    label: "Release",
    note: "Latest tagged release archive for macOS Apple Silicon or Linux x64. Tagged releases can trail main docs.",
    prepareCommand: `mkdir evener-install-review &&
cd evener-install-review &&
curl -fsSL https://raw.githubusercontent.com/prime-radiant-inc/evener/main/install.sh -o evener-install.sh &&
less evener-install.sh`,
    runLabel: "After reviewing the script, run",
    runCommand: `EVENER_INSTALL_VERSION=latest sh evener-install.sh`,
  },
  {
    id: "start",
    label: "Start hub",
    note: "Binds 127.0.0.1:9180 by default and prints a private sign-in link on interactive terminals. Use evener hub login-url from another terminal.",
    prepareCommand: `export PATH="$HOME/.local/bin:$PATH"
evener --version
evener hub`,
    runLabel: "",
    runCommand: "",
  },
];

const selected = ref("snapshot");
const copiedKey = ref("");
const active = computed(() => modes.find((m) => m.id === selected.value) || modes[0]);

async function copyText(key, text) {
  try {
    await navigator.clipboard.writeText(text);
    copiedKey.value = key;
    setTimeout(() => {
      if (copiedKey.value === key) copiedKey.value = "";
    }, 1800);
  } catch {
    copiedKey.value = "";
  }
}
</script>

<template>
  <div class="ev-install-box" data-testid="install-widget">
    <div class="ev-install-top">
      <div class="ev-tabs" role="tablist" aria-label="Install commands">
        <button
          v-for="mode in modes"
          :key="mode.id"
          type="button"
          class="ev-tab"
          role="tab"
          :aria-selected="selected === mode.id ? 'true' : 'false'"
          @click="selected = mode.id"
        >
          {{ mode.label }}
        </button>
      </div>
      <button
        type="button"
        class="ev-copy-btn"
        @click="copyText('prepare', active.prepareCommand)"
      >
        {{ copiedKey === "prepare" ? "Copied" : active.runCommand ? "Copy step 1" : "Copy" }}
      </button>
    </div>

    <pre class="ev-code-block" data-testid="install-prepare"><code>{{ active.prepareCommand }}</code></pre>

    <template v-if="active.runCommand">
      <div class="ev-install-top" style="margin-top: 10px; margin-bottom: 6px;">
        <span class="ev-meta-note" style="margin: 0;">{{ active.runLabel }}</span>
        <button
          type="button"
          class="ev-copy-btn"
          @click="copyText('run', active.runCommand)"
        >
          {{ copiedKey === "run" ? "Copied" : "Copy step 2" }}
        </button>
      </div>
      <pre class="ev-code-block" data-testid="install-run"><code>{{ active.runCommand }}</code></pre>
    </template>

    <p class="ev-meta-note">
      {{ active.note }}
      <a class="ev-link" href="/docs/getting-started.html">Full first-run guide →</a>
    </p>
  </div>
</template>
