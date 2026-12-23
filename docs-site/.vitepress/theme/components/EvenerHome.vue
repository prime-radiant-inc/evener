<script setup>
import AccessModes from "./AccessModes.vue";
import CopyCommand from "./CopyCommand.vue";
import DemoStage from "./DemoStage.vue";
import { INSTALL } from "./install.mjs";
</script>

<template>
  <main class="ev-page">
    <section class="ev-wrap ev-hero">
      <h1>Run several coding agents. Step in when one needs you.</h1>
      <div class="ev-hero-start">
        <p class="ev-lead">
          Evener runs agents on your own machines and gives you one place to follow them: what each is
          doing, what it changed, and which one is waiting for your answer.
        </p>
        <CopyCommand :command="INSTALL" />
        <p class="ev-fine">
          For macOS on Apple silicon and Linux on x64.
          <a href="/install.html">Setup steps</a>
        </p>
      </div>
    </section>

    <section class="ev-wrap ev-wrap-demo">
      <DemoStage />
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Close the tab. The work keeps going.</h2>
      <div class="ev-prose">
        <p>
          Each session runs on its host, apart from the browser. Close the tab and the agent carries
          on. Open Evener again, there or from another device, and you're back in the same
          conversation.
        </p>
        <p>
          Add another Mac or Linux machine over SSH and its sessions join the same list, so the big
          build can run on the big machine.
        </p>
        <p>
          <a href="/docs/concepts.html">How Evener works</a>
          <a href="/docs/evener-hub-remote-operations.html">Add another machine</a>
        </p>
      </div>
    </section>

    <section class="ev-wrap ev-idea ev-idea-figure">
      <div class="ev-prose">
        <h2>Read what it did before you accept it.</h2>
        <p>
          Every command, exit status and edit stays in the conversation, beside the agent's reason for
          it. Open any step to see the output or the diff.
        </p>
        <p>
          If it heads the wrong way, steer it while it works, queue what comes next, or stop it.
          Stopping keeps the files and the history as they are.
        </p>
        <p><a href="/docs/daily-work.html">A day with Evener</a></p>
      </div>
      <figure class="ev-still">
        <img class="ev-light" src="/stills/evidence-light.png" width="720" height="560" loading="lazy" alt="A finished session: the failing print test, a one-line diff in printing.py, the same tests passing, and the agent's summary." />
        <img class="ev-dark" src="/stills/evidence-dark.png" width="720" height="560" loading="lazy" alt="A finished session: the failing print test, a one-line diff in printing.py, the same tests passing, and the agent's summary." />
      </figure>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Use the model access you already have.</h2>
      <div class="ev-prose">
        <p>
          Bring an API key, sign in with a ChatGPT/Codex or GitHub Copilot subscription, use your
          cloud account, or keep it on your own hardware with Ollama. Evener connects to Anthropic,
          OpenAI, Google, Amazon Bedrock, Azure, OpenRouter, DeepSeek, xAI, Mistral, Groq and any
          server that speaks a compatible API.
        </p>
        <p>
          Settled on Claude Code, Codex, Pi, OpenCode or Antigravity? Evener can run those too, next
          to its own sessions.
        </p>
        <p>
          <a href="/docs/connecting-a-provider.html">Connect a model</a>
          <a href="/docs/external-harnesses.html">Run another agent</a>
        </p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Decide what it can touch.</h2>
      <div class="ev-prose">
        <p>
          Pick the access when you start a session. In every mode except full access, the operating
          system enforces the limits, whatever the agent decides to try.
        </p>
        <AccessModes />
        <p>
          <a href="/security.html">What Evener protects, and what it doesn't</a>
        </p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>And the rest of the toolbox.</h2>
      <ul class="ev-index">
        <li><a href="/docs/worktrees.html">Worktrees</a> give parallel agents a checkout each, so they don't collide.</li>
        <li><a href="/docs/schedules.html">Schedules</a> start a session every morning, or whenever cron can say.</li>
        <li><a href="/docs/extensions.html">Skills, plugins, hooks and MCP servers</a> teach it how your team works.</li>
        <li><a href="/docs/code-mode.html">Code Mode</a> lets an agent script its own tools for bulk work.</li>
        <li><a href="/docs/html-previews.html">HTML previews</a> show the prototype or chart an agent built, inside the conversation.</li>
        <li><a href="/docs/automation.html">The command line</a> runs one task from a script or CI and exits.</li>
        <li><a href="/surfaces.html#iphone-client">The iPhone app</a> answers the question while you're out. For now you build it yourself.</li>
      </ul>
    </section>

    <section class="ev-wrap ev-name">
      <svg viewBox="0 0 360 120" aria-hidden="true">
        <path d="M180 12v26M40 38h280M40 38v22M320 38v22M8 60h64M288 60h64M8 60v48M72 60v48M288 60v48M352 60v48" />
        <circle cx="180" cy="38" r="4" /><circle cx="40" cy="60" r="3" /><circle cx="320" cy="60" r="3" />
      </svg>
      <p>
        An <dfn>evener</dfn> is the crossbar between a team of horses and the load. It evens out the
        pull, so the team works together.
      </p>
    </section>

    <section class="ev-wrap ev-close">
      <h2>Start with one small task.</h2>
      <CopyCommand :command="INSTALL" />
      <p class="ev-fine">
        Then <a href="/docs/getting-started.html">walk through a first task</a>, from an empty machine
        to a fix you checked yourself.
      </p>
    </section>
  </main>
</template>
