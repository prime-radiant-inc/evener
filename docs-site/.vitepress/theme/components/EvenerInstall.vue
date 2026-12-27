<script setup>
import CopyCommand from "./CopyCommand.vue";
import { INSTALL } from "./install.mjs";

const FIRST_TASK =
  "Read this repository and explain how its tests are organized and how to run them. Don't change anything.";
</script>

<template>
  <main class="ev-page">
    <header class="ev-wrap ev-top">
      <h1>Install Evener</h1>
      <p class="ev-lead">For Apple silicon Macs and x64 Linux.</p>
    </header>

    <ol class="ev-wrap ev-steps">
      <li>
        <h2 id="install">Install it</h2>
        <p>
          This runs the installer for the latest tagged release. The guide follows <code>main</code>.
          You can <a href="/docs/getting-started.html#install-evener">inspect the script or choose a snapshot</a>.
        </p>
        <CopyCommand :command="INSTALL" />
        <p>Run <code>evener --version</code> to check the installation.</p>
        <p class="ev-fine">
          If you see <samp>command not found</samp>, add <code>~/.local/bin</code> to your
          <code>PATH</code> and open a new terminal.
        </p>
      </li>

      <li>
        <h2 id="start">Start it</h2>
        <CopyCommand command="evener hub" />
        <p>Leave the terminal running. Open the private link and select <b>Sign in</b>.
          If you need a fresh link, run <code>evener hub login-url</code> in a second terminal.</p>
      </li>

      <li>
        <h2 id="connect">Connect a model</h2>
        <p>
          Select <b>New session</b>, then <b>Connect provider</b>. Paste an API key and select
          <b>Save and test</b>, or sign in with your
          ChatGPT/Codex or GitHub Copilot subscription. If a provider is already available, you can use it or
          add another in <b>Settings → Providers &amp; credentials</b>.
        </p>
        <p>
          For direct access to Anthropic or Gemini, use an API key. You can also
          <a href="/docs/ollama.html">use Ollama</a> or
          <a href="/docs/connecting-a-provider.html">connect another way</a>.
        </p>
      </li>

      <li>
        <h2 id="first-task">Give it a task</h2>
        <p>
          In <b>New session</b>, choose a project you trust and a model.
          The default gives the agent full access to your account. For this question,
          choose <b>Read-only</b> under <a href="/docs/sandboxing.html">Access</a>.
          On Linux, <a href="/docs/sandboxing.html#set-up-bubblewrap-on-linux">check bubblewrap</a>
          first. Hosted models can receive project content and incur charges.
        </p>
        <p>Paste this prompt and select <b>Start</b>.</p>
        <CopyCommand :command="FIRST_TASK" :prompt="false" />
        <p>
          Check the suggested test command against the project’s build files.
          Next, <a href="/docs/getting-started.html">have the agent fix a small bug</a> in a practice project.
        </p>
      </li>
    </ol>

    <section class="ev-wrap ev-after">
      <h2>More setup and help</h2>
      <ul class="ev-index">
        <li><a href="/docs/sandboxing.html">Limit what the agent can touch</a>. It has full access to your account until you do.</li>
        <li><a href="/docs/external-harnesses.html">Run Claude Code or Codex in Evener</a></li>
        <li><a href="/docs/evener-hub.html">Keep Evener running in the background</a></li>
        <li><a href="/docs/troubleshooting.html">Fix a problem</a></li>
      </ul>
    </section>
  </main>
</template>
