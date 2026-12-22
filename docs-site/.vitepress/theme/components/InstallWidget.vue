<script setup>
import { computed, ref } from "vue";

const modes = [
  {
    id: "snapshot",
    label: "Snapshot",
    note: "Tracks main (latest successful build) — closest match to the docs. Verifies SHA-256 and links into ~/.local/bin.",
    command: `mkdir evener-install-review && cd evener-install-review
curl -fsSL https://raw.githubusercontent.com/prime-radiant-inc/evener/main/install.sh -o evener-install.sh
less evener-install.sh
EVENER_INSTALL_VERSION=snapshot sh evener-install.sh`,
  },
  {
    id: "release",
    label: "Release",
    note: "Latest tagged release archive for macOS Apple Silicon or Linux x64. Tagged releases can trail main docs.",
    command: `mkdir evener-install-review && cd evener-install-review
curl -fsSL https://raw.githubusercontent.com/prime-radiant-inc/evener/main/install.sh -o evener-install.sh
less evener-install.sh
EVENER_INSTALL_VERSION=latest sh evener-install.sh`,
  },
  {
    id: "start",
    label: "Start hub",
    note: "Binds 127.0.0.1:9180 by default and prints a private sign-in link on interactive terminals. Use evener hub login-url from another terminal.",
    command: `export PATH="$HOME/.local/bin:$PATH"
evener --version
evener hub`,
  },
];

const selected = ref("snapshot");
const copied = ref(false);
const active = computed(() => modes.find((m) => m.id === selected.value) || modes[0]);

async function copyCommand() {
  try {
    await navigator.clipboard.writeText(active.value.command);
    copied.value = true;
    setTimeout(() => {
      copied.value = false;
    }, 1800);
  } catch {
    copied.value = false;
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
      <button type="button" class="ev-copy-btn" @click="copyCommand">
        {{ copied ? "Copied" : "Copy" }}
      </button>
    </div>
    <pre class="ev-code-block"><code>{{ active.command }}</code></pre>
    <p class="ev-meta-note">
      {{ active.note }}
      <a class="ev-link" href="/docs/getting-started.html">Full first-run guide →</a>
    </p>
  </div>
</template>
