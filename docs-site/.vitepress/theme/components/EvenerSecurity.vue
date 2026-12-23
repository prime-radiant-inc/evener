<script setup>
import AccessModes from "./AccessModes.vue";
</script>

<template>
  <main class="ev-page">
    <header class="ev-wrap ev-top">
      <h1>What Evener protects, and what it doesn't</h1>
      <p class="ev-lead">
        A coding agent runs commands with your files and your credentials nearby. Here is where the limits
        are, including the ones we can't give you.
      </p>
    </header>

    <section class="ev-wrap ev-idea">
      <h2 id="access">Four levels of access</h2>
      <div class="ev-prose">
        <AccessModes />
        <p>
          On Linux the sandbox uses bubblewrap. On macOS it uses Seatbelt. You choose the level for each session with Evener's own agent, and a machine can set a minimum for sessions started
          through its hub.
        </p>
        <p>
          In the three limited levels, network access is a separate switch and starts on. Turning it off
          cuts off the agent's commands and web tools. It doesn't cut off MCP servers you configured.
        </p>
        <p><a href="/docs/sandboxing.html">Sandboxing in detail</a></p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="leaves">What leaves your machine</h2>
      <div class="ev-prose">
        <p>
          With a hosted model, your messages and whatever the agent reads go to that provider. To keep
          inference local, use Ollama. Commands and web tools can reach the network too, unless you limit
          the session and turn its network off. MCP servers you configured stay connected either way.
        </p>
        <p>
          Sessions, history and settings are stored on your own machines. There is no Evener cloud account.
        </p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="credentials">Keys and sign-ins</h2>
      <div class="ev-prose">
        <p>
          Provider keys are saved in a file only your account can read. In a sandboxed session, Evener hides
          its own tokens and sign-in records from the agent's commands.
        </p>
        <p>Keep secrets out of messages and project files. Anything the agent can read can reach the model.</p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="hub">Who can reach your hub</h2>
      <div class="ev-prose">
        <p>
          By default, only the computer it runs on. A sign-in link gives full control of the hub, so treat it
          like a password. To use Evener from a phone or another computer, put the hub behind HTTPS or on a
          private network such as Tailscale.
        </p>
        <p><a href="/docs/evener-hub.html#trust-boundary">The hub's trust boundary</a> <a href="/docs/device-pairing.html">Pairing a device</a></p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="limits">What we can't promise</h2>
      <div class="ev-prose">
        <ul>
          <li>Claude Code, Codex and other outside agents run their own tools, outside Evener's sandbox.</li>
          <li>Stopping a session doesn't undo what it already did.</li>
          <li>An agent's report can be wrong. Read the diff and run your own check.</li>
          <li>A sandbox limits damage. It doesn't make hostile code safe to run.</li>
        </ul>
        <p><a href="/docs/security.html">The full security guide</a></p>
      </div>
    </section>
  </main>
</template>
