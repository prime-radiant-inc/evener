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
        <CopyCommand :command="INSTALL" />
      </li>

      <li>
        <h2 id="start">Start it</h2>
        <CopyCommand command="evener hub" />
        <p>Open the sign-in link that command prints, and leave the terminal running.</p>
        <p class="ev-fine">
          If you see <samp>command not found</samp>, add <code>~/.local/bin</code> to your
          <code>PATH</code> and open a new terminal.
        </p>
      </li>

      <li>
        <h2 id="connect">Connect a model</h2>
        <p>
          Select <b>New session</b>, then <b>Connect provider</b>. Paste an API key, or sign in with your
          ChatGPT/Codex or GitHub Copilot subscription. If there's no <b>Connect provider</b> button, Evener
          has already found a provider.
        </p>
        <p>
          Claude and Gemini need an API key. You can also
          <a href="/docs/ollama.html">use Ollama</a> or
          <a href="/docs/connecting-a-provider.html">connect another way</a>.
        </p>
      </li>

      <li>
        <h2 id="first-task">Give it a task</h2>
        <p>In <b>New session</b>, choose your project's directory and a model. Paste this and select <b>Start</b>:</p>
        <CopyCommand :command="FIRST_TASK" :prompt="false" />
        <p>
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
        <li><a href="/docs/getting-started.html#install-evener">Read the install script before you run it, or install another build</a></li>
        <li><a href="/docs/troubleshooting.html">Fix a problem</a></li>
      </ul>
    </section>
  </main>
</template>
