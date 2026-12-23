<script setup>
import { computed, ref } from "vue";
import CopyCommand from "./CopyCommand.vue";
import { INSTALL, INSTALL_URL } from "./install.mjs";

const READ_FIRST = `curl -fsSL ${INSTALL_URL} -o evener-install.sh\nless evener-install.sh\nsh evener-install.sh`;
const BUBBLEWRAP = "sudo apt install bubblewrap";
const SNAPSHOT = `curl -fsSL ${INSTALL_URL} | EVENER_INSTALL_VERSION=snapshot sh`;
const SOURCE = "git clone https://github.com/prime-radiant-inc/evener.git\ncd evener\nmake install";
const FIRST_TASK =
  "Read this repository and explain how its tests are organized and how to run them. Don't change anything.";

const routes = [
  { id: "anthropic", label: "Anthropic API key", provider: "Anthropic" },
  { id: "openai", label: "OpenAI API key", provider: "OpenAI" },
  { id: "codex", label: "ChatGPT or Codex subscription" },
  { id: "copilot", label: "GitHub Copilot subscription" },
  { id: "ollama", label: "Ollama, on my own hardware" },
  { id: "agent", label: "Claude Code, Codex or another agent I already use" },
  { id: "other", label: "Something else" },
];
const chosen = ref("anthropic");
const route = computed(() => routes.find(({ id }) => id === chosen.value));
</script>

<template>
  <main class="ev-page">
    <header class="ev-wrap ev-top">
      <h1>Set up Evener</h1>
      <p class="ev-lead">
        You need a terminal, a browser and a way to reach a model. The prebuilt download runs on macOS
        with Apple silicon and Linux on x64.
      </p>
    </header>

    <ol class="ev-wrap ev-steps">
      <li>
        <h2 id="install">Install it</h2>
        <CopyCommand :command="INSTALL" />
        <p>
          This checks the download against its published SHA-256, puts <code>evener</code> in
          <code>~/.local/share/evener/bin</code> and links it from <code>~/.local/bin</code>. Check that
          your shell finds it:
        </p>
        <CopyCommand command="evener --version" />
        <p>
          If you see <samp>command not found</samp>, add <code>~/.local/bin</code> to your
          <code>PATH</code> and open a new terminal.
        </p>
        <p>
          On Linux, also install bubblewrap. Evener uses it to limit what an agent can touch, and the
          first task below needs it. On Debian or Ubuntu:
        </p>
        <CopyCommand :command="BUBBLEWRAP" />
        <p>
          Evener needs version 0.9.0 or later. The packages in Ubuntu 22.04 and Debian 12 are too
          old, and Ubuntu 24.04 needs one more step. <a href="/docs/sandboxing.html#set-up-bubblewrap-on-linux">Check your setup</a>
        </p>
        <details>
          <summary>Read the script before running it</summary>
          <CopyCommand :command="READ_FIRST" />
        </details>
        <details>
          <summary>Get the newest build from main</summary>
          <p>Snapshots are newer than releases and match these docs most closely.</p>
          <CopyCommand :command="SNAPSHOT" />
        </details>
        <details>
          <summary>Build from source</summary>
          <p>
            You need Go 1.27 and Node 22. See
            <a href="https://github.com/prime-radiant-inc/evener/blob/main/docs/developing-evener/building.md">the build guide</a>.
          </p>
          <CopyCommand :command="SOURCE" />
        </details>
      </li>

      <li>
        <h2 id="start">Start the hub</h2>
        <CopyCommand command="evener hub" />
        <p>
          The hub serves the browser workspace. It listens only on this computer, and prints a sign-in
          link:
        </p>
        <pre class="ev-output"><samp>Private sign-in link (treat as a password): http://127.0.0.1:9180/auth/&lt;token&gt;</samp></pre>
        <p>
          Open that link, and leave the terminal running. If you lose it, run
          <code>evener hub login-url</code> in another terminal.
        </p>
      </li>

      <li>
        <h2 id="connect">Connect a model</h2>
        <p>
          On a new setup, <b>New session</b> has a <b>Connect provider</b> button. If Evener already found
          a provider, such as a key in your environment, the button isn't there. To add another, use
          <b>Settings</b>, then <b>Providers &amp; credentials</b>.
        </p>
        <fieldset class="ev-choice">
          <legend>How will you reach a model?</legend>
          <label v-for="option in routes" :key="option.id">
            <input v-model="chosen" type="radio" name="model-access" :value="option.id" />
            <span>{{ option.label }}</span>
          </label>
        </fieldset>
        <div class="ev-route" data-testid="model-route" aria-live="polite">
          <template v-if="route.provider">
            <p>
              Open <b>New session</b>, select <b>Connect provider</b> and choose
              <b>{{ route.provider }}</b>. Paste your key and select <b>Save and test</b>.
            </p>
            <p>
              The key is saved in a file only your account can read. The test fetches the list of
              models. It doesn't check your quota or billing.
            </p>
          </template>
          <template v-else-if="chosen === 'codex'">
            <p>
              Open <b>New session</b>, select <b>Connect provider</b>, choose <b>OpenAI Codex</b> and sign
              in. No key is needed.
            </p>
            <p>On a machine without a browser, sign in from its terminal:</p>
            <CopyCommand command="evener openai login" />
          </template>
          <template v-else-if="chosen === 'copilot'">
            <p>
              Open <b>New session</b>, select <b>Connect provider</b>, choose <b>GitHub Copilot</b> and
              follow the device sign-in. You can do the same from a terminal:
            </p>
            <CopyCommand command="evener github-copilot login" />
          </template>
          <template v-else-if="chosen === 'ollama'">
            <p>With Ollama running on the same machine as the hub, pull a model that supports tool calls:</p>
            <CopyCommand command="ollama pull llama3.1:8b" />
            <p>
              Then choose it under the model control in <b>New session</b>. Small local models struggle with
              long tasks, so read <a href="/docs/ollama.html">choosing a model and its context length</a>
              first.
            </p>
          </template>
          <template v-else-if="chosen === 'agent'">
            <p>
              Install and sign in to that agent as you normally would. In Evener, open
              <b>Settings</b>, then <b>External harnesses</b>. Select <b>Install connector</b> if the row offers
              it, then <b>Enable</b>. The agent then appears under
              <b>Advanced</b> in <b>New session</b>.
            </p>
            <p>
              These agents use their own tools and rules, outside Evener's sandbox.
              <a href="/docs/external-harnesses.html">Set up another agent</a>
            </p>
          </template>
          <template v-else>
            <p>
              Google, Amazon Bedrock, Azure, OpenRouter and others are under <b>Show all providers</b> in
              <b>Connect provider</b>. For your own server, choose <b>Custom endpoint</b>.
              <a href="/docs/connecting-a-provider.html">Every way to connect</a>
            </p>
          </template>
        </div>
      </li>

      <li>
        <h2 id="first-task">Ask for something small</h2>
        <p v-if="chosen === 'agent'">
          In <b>New session</b>, choose a project you know and pick the agent under <b>Advanced</b>. Evener's
          access limits don't apply to it, so use a project you'd trust it with. Then paste this and select
          <b>Start</b>:
        </p>
        <p v-else>
          In <b>New session</b>, choose a project you know and set <b>Access</b> to <b>Read-only</b>. Then
          paste this and select <b>Start</b>:
        </p>
        <CopyCommand :command="FIRST_TASK" :prompt="false" />
        <p>
          You'll see each file it reads and each command it runs. When you're ready to let it change
          something, <a href="/docs/getting-started.html">the first-task guide</a> takes you through a
          small fix and how to check it.
        </p>
      </li>
    </ol>

    <section class="ev-wrap ev-after">
      <h2>Later on</h2>
      <ul class="ev-index">
        <li><a href="/docs/upgrading.html">Upgrade</a> with <code>evener upgrade</code>, or from <b>Settings</b> in the browser.</li>
        <li><a href="/docs/evener-hub.html">Keep the hub running</a> as a service, or change its address.</li>
        <li><a href="/docs/native-app.html">Connect an iPhone</a>. The app is a source build for now.</li>
        <li><a href="/docs/troubleshooting.html">Fix a problem</a> with the hub, a sign-in or a stuck session.</li>
      </ul>
    </section>
  </main>
</template>
